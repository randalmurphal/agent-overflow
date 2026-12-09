package acp

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"time"

	"agent-overflow/internal/provider"
)

const (
	maxTrackedACPScheduledJobs = 64
	maxTrackedACPScheduleInput = 256
)

type acpScheduledJob struct {
	id         string
	toolCallID string
	cron       string
	label      string
	schedule   provider.CronSchedule
	recurring  bool
	match      time.Time
	fireBy     time.Time
}

var acpTaskIDPattern = regexp.MustCompile(`(?i)\btask[_ ]?id\s*[:=]\s*["']?([A-Za-z0-9_.:/-]+)["']?`)

// recordScheduleToolInputLocked remembers the raw input of a top-level
// `schedule` or `manage_task` tool call before flavor normalization reshapes
// it. Caller holds s.mu.
func (s *Session) recordScheduleToolInputLocked(toolCallID, name string, raw json.RawMessage) {
	if toolCallID == "" || len(raw) == 0 {
		return
	}
	if name != "schedule" && name != "manage_task" {
		return
	}
	if s.scheduleToolInputs == nil || len(s.scheduleToolInputs) >= maxTrackedACPScheduleInput {
		s.scheduleToolInputs = make(map[string]json.RawMessage)
	}
	s.scheduleToolInputs[toolCallID] = append(json.RawMessage(nil), raw...)
}

// takeScheduleToolInputLocked removes and returns the saved raw input for
// toolCallID, if any. Caller holds s.mu.
func (s *Session) takeScheduleToolInputLocked(toolCallID string) json.RawMessage {
	if toolCallID == "" || s.scheduleToolInputs == nil {
		return nil
	}
	raw := s.scheduleToolInputs[toolCallID]
	delete(s.scheduleToolInputs, toolCallID)
	return raw
}

// observeScheduleToolComplete updates the session's armed native timers when a
// top-level `schedule` or `manage_task` call completes synchronously (not
// promoted to a live background command).
func (s *Session) observeScheduleToolComplete(tc *ToolCallUpdate, started NormalizedToolStart, norm NormalizedToolComplete, rawInput json.RawMessage, now time.Time) {
	if tc == nil || tc.Status != "completed" || norm.IsError {
		return
	}
	toolName := strings.TrimSpace(started.ToolName)
	if toolName == "" {
		toolName = strings.TrimSpace(tc.Name)
	}
	if toolName != "schedule" && toolName != "manage_task" {
		return
	}
	if len(rawInput) == 0 {
		rawInput = tc.EffectiveInput()
	}
	if len(rawInput) == 0 {
		return
	}

	var snapshot []provider.ScheduledJob
	var changed bool
	s.mu.Lock()
	switch toolName {
	case "schedule":
		changed = s.armScheduleToolLocked(tc.ToolCallID, rawInput, norm.Content, now)
	case "manage_task":
		changed = s.applyManageTaskLocked(rawInput)
	}
	if changed {
		snapshot = s.scheduledJobsSnapshotLocked()
	}
	s.mu.Unlock()
	if changed {
		s.emitScheduledJobsSnapshot(snapshot, now)
	}
}

func (s *Session) armScheduleToolLocked(toolCallID string, rawInput json.RawMessage, resultText string, now time.Time) bool {
	var params struct {
		DurationSeconds int    `json:"DurationSeconds"`
		CronExpression  string `json:"CronExpression"`
		Prompt          string `json:"Prompt"`
	}
	if json.Unmarshal(rawInput, &params) != nil {
		return false
	}
	id := extractACPScheduledTaskID(resultText)
	if id == "" {
		id = strings.TrimSpace(toolCallID)
	}
	if id == "" {
		return false
	}
	label := firstScheduleLine(params.Prompt)
	cronExpr := strings.TrimSpace(params.CronExpression)

	var job acpScheduledJob
	if cronExpr != "" {
		sched, ok := provider.ParseCronSchedule(cronExpr)
		if !ok {
			return false
		}
		match, ok := sched.Next(now)
		if !ok {
			return false
		}
		fireBy, ok := sched.FireBy(now, true)
		if !ok {
			return false
		}
		if label == "" {
			label = cronExpr
		}
		job = acpScheduledJob{
			id:         id,
			toolCallID: toolCallID,
			cron:       cronExpr,
			label:      label,
			schedule:   sched,
			recurring:  true,
			match:      match,
			fireBy:     fireBy,
		}
	} else if params.DurationSeconds > 0 {
		if label == "" {
			label = fmt.Sprintf("%ds timer", params.DurationSeconds)
		}
		fireAt := now.Add(time.Duration(params.DurationSeconds) * time.Second)
		job = acpScheduledJob{
			id:         id,
			toolCallID: toolCallID,
			label:      label,
			recurring:  false,
			match:      fireAt,
			fireBy:     fireAt,
		}
	} else {
		return false
	}

	if _, known := s.scheduledJobs[id]; !known && len(s.scheduledJobs) >= maxTrackedACPScheduledJobs {
		log.Printf("acp: scheduled job table full (%d); job %s is not tracked", maxTrackedACPScheduledJobs, id)
		return false
	}
	if s.scheduledJobs == nil {
		s.scheduledJobs = make(map[string]acpScheduledJob)
	}
	s.scheduledJobs[id] = job
	return true
}

func (s *Session) applyManageTaskLocked(rawInput json.RawMessage) bool {
	var params struct {
		Action string `json:"Action"`
		TaskID string `json:"TaskId"`
	}
	if json.Unmarshal(rawInput, &params) != nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(params.Action), "kill") {
		return false
	}
	taskID := strings.TrimSpace(params.TaskID)
	if taskID == "" || len(s.scheduledJobs) == 0 {
		return false
	}
	if _, ok := s.scheduledJobs[taskID]; ok {
		delete(s.scheduledJobs, taskID)
		return true
	}
	for id, job := range s.scheduledJobs {
		if job.toolCallID == taskID {
			delete(s.scheduledJobs, id)
			return true
		}
	}
	return false
}

// noteScheduledJobFire advances or retires armed session timers when a
// spontaneous wake turn opens at now.
func (s *Session) noteScheduledJobFire(now time.Time) {
	var snapshot []provider.ScheduledJob
	var changed bool
	s.mu.Lock()
	for id, job := range s.scheduledJobs {
		if job.match.After(now) {
			continue
		}
		changed = true
		if !job.recurring {
			delete(s.scheduledJobs, id)
			continue
		}
		match, ok := job.schedule.Next(now)
		if !ok {
			delete(s.scheduledJobs, id)
			continue
		}
		fireBy, ok := job.schedule.FireBy(now, true)
		if !ok {
			delete(s.scheduledJobs, id)
			continue
		}
		job.match, job.fireBy = match, fireBy
		s.scheduledJobs[id] = job
	}
	if changed {
		snapshot = s.scheduledJobsSnapshotLocked()
	}
	s.mu.Unlock()
	if changed {
		s.emitScheduledJobsSnapshot(snapshot, now)
	}
}

func (s *Session) scheduledJobsSnapshotLocked() []provider.ScheduledJob {
	jobs := make([]provider.ScheduledJob, 0, len(s.scheduledJobs))
	for _, job := range s.scheduledJobs {
		jobs = append(jobs, provider.ScheduledJob{
			ID:           job.id,
			Cron:         job.cron,
			Recurring:    job.recurring,
			FireByUnixMs: job.fireBy.UnixMilli(),
			Label:        job.label,
		})
	}
	slices.SortFunc(jobs, func(a, b provider.ScheduledJob) int { return strings.Compare(a.ID, b.ID) })
	return jobs
}

func (s *Session) emitScheduledJobsSnapshot(jobs []provider.ScheduledJob, now time.Time) {
	meta, err := json.Marshal(provider.ScheduledJobsMeta{Jobs: jobs})
	if err != nil {
		log.Printf("acp: marshal scheduled jobs for %s: %v", s.threadID, err)
		return
	}
	s.emitEvent(provider.ProviderEvent{
		Kind:      provider.EventScheduledJobs,
		ThreadID:  s.threadID,
		Meta:      meta,
		Timestamp: now,
	})
}

func extractACPScheduledTaskID(resultText string) string {
	trimmed := strings.TrimSpace(resultText)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			for _, key := range []string{"task_id", "TaskId", "taskId", "id"} {
				if val, ok := obj[key].(string); ok && strings.TrimSpace(val) != "" {
					return strings.TrimSpace(val)
				}
			}
		}
	}
	if m := acpTaskIDPattern.FindStringSubmatch(trimmed); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func firstScheduleLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	line = strings.TrimSpace(line)
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}
