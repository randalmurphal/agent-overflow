package provider

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CronSchedule is a 5-field cron expression parsed with the standard
// minute/hour/day-of-month/month/day-of-week grammar shared across provider
// session timers (Claude CronCreate and AGY schedule).
//
// Each field is a bitset of the values it allows: minute 0-59, hour 0-23,
// day of month 1-31, month 1-12, day of week 0-6 (with 7 meaning 0). Each
// field is a comma list of `*`, `*/n`, `a-b`, `a-b/n`, or `n`.
type CronSchedule struct {
	minute, hour, dayOfMonth, month, dayOfWeek uint64
	dayOfMonthFull, dayOfWeekFull              bool
}

type cronFieldRange struct{ min, max int }

var cronFieldRanges = [5]cronFieldRange{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}

var (
	cronStarPattern  = regexp.MustCompile(`^\*(?:/(\d+))?$`)
	cronRangePattern = regexp.MustCompile(`^(\d+)-(\d+)(?:/(\d+))?$`)
	cronValuePattern = regexp.MustCompile(`^\d+$`)
)

// cronSearchLimit caps one next-match search at 366 days of minute steps.
const cronSearchLimit = 527040

// ParseCronSchedule parses expr, reporting false for anything invalid.
func ParseCronSchedule(expr string) (CronSchedule, bool) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return CronSchedule{}, false
	}
	var sets [5]uint64
	for i, field := range fields {
		set, ok := parseCronField(field, cronFieldRanges[i])
		if !ok {
			return CronSchedule{}, false
		}
		sets[i] = set
	}
	return CronSchedule{
		minute:         sets[0],
		hour:           sets[1],
		dayOfMonth:     sets[2],
		month:          sets[3],
		dayOfWeek:      sets[4],
		dayOfMonthFull: bitCount(sets[2]) == 31,
		dayOfWeekFull:  bitCount(sets[4]) == 7,
	}, true
}

func parseCronField(field string, bounds cronFieldRange) (uint64, bool) {
	weekday := bounds == cronFieldRanges[4]
	var set uint64
	for _, part := range strings.Split(field, ",") {
		if m := cronStarPattern.FindStringSubmatch(part); m != nil {
			step := 1
			if m[1] != "" {
				var ok bool
				if step, ok = cronNumber(m[1]); !ok || step < 1 {
					return 0, false
				}
			}
			for v := bounds.min; v <= bounds.max; v += step {
				set |= 1 << v
			}
			continue
		}
		if m := cronRangePattern.FindStringSubmatch(part); m != nil {
			lo, okLo := cronNumber(m[1])
			hi, okHi := cronNumber(m[2])
			step := 1
			okStep := true
			if m[3] != "" {
				step, okStep = cronNumber(m[3])
			}
			limit := bounds.max
			if weekday {
				limit = 7
			}
			if !okLo || !okHi || !okStep || lo > hi || step < 1 || lo < bounds.min || hi > limit {
				return 0, false
			}
			for v := lo; v <= hi; v += step {
				bit := v
				if weekday && v == 7 {
					bit = 0
				}
				set |= 1 << bit
			}
			continue
		}
		if cronValuePattern.MatchString(part) {
			v, ok := cronNumber(part)
			if weekday && v == 7 {
				v = 0
			}
			if !ok || v < bounds.min || v > bounds.max {
				return 0, false
			}
			set |= 1 << v
			continue
		}
		return 0, false
	}
	return set, set != 0
}

func cronNumber(s string) (int, bool) {
	v, err := strconv.Atoi(s)
	return v, err == nil
}

func bitCount(set uint64) int {
	n := 0
	for ; set != 0; set &= set - 1 {
		n++
	}
	return n
}

func (s CronSchedule) has(set uint64, v int) bool { return set&(1<<v) != 0 }

// Next returns the first matching minute strictly after after, in after's
// location, handling DST transitions safely.
func (s CronSchedule) Next(after time.Time) (time.Time, bool) {
	t, loc := after, after.Location()
	t = cronStep(t, cronWallTime(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute()+1, loc))
	for range cronSearchLimit {
		if !s.has(s.month, int(t.Month())) {
			t = cronStep(t, cronWallTime(t.Year(), t.Month()+1, 1, 0, 0, loc))
			continue
		}
		if !s.dayMatches(t) {
			t = cronStep(t, cronWallTime(t.Year(), t.Month(), t.Day()+1, 0, 0, loc))
			continue
		}
		if !s.has(s.hour, t.Hour()) {
			t = cronStep(t, cronWallTime(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, loc))
			continue
		}
		if !s.has(s.minute, t.Minute()) {
			t = cronStep(t, cronWallTime(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute()+1, loc))
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

func cronStep(t, wall time.Time) time.Time {
	if wall.After(t) {
		return wall
	}
	return t.Add(time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
}

const cronZoneProbe = 24 * time.Hour

func cronWallTime(year int, month time.Month, day, hour, minute int, loc *time.Location) time.Time {
	wall := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	_, before := wall.Add(-cronZoneProbe).In(loc).Zone()
	early := wall.Add(-time.Duration(before) * time.Second).In(loc)
	if sameWallTime(early, wall) {
		return early
	}
	_, after := early.Zone()
	if late := wall.Add(-time.Duration(after) * time.Second).In(loc); sameWallTime(late, wall) {
		return late
	}
	return early
}

func sameWallTime(t, wall time.Time) bool {
	return t.Year() == wall.Year() && t.Month() == wall.Month() && t.Day() == wall.Day() &&
		t.Hour() == wall.Hour() && t.Minute() == wall.Minute()
}

func (s CronSchedule) dayMatches(t time.Time) bool {
	dom := s.has(s.dayOfMonth, t.Day())
	dow := s.has(s.dayOfWeek, int(t.Weekday()))
	switch {
	case s.dayOfMonthFull && s.dayOfWeekFull:
		return true
	case s.dayOfMonthFull:
		return dow
	case s.dayOfWeekFull:
		return dom
	default:
		return dom || dow
	}
}

const cronRecurringCapLimit = 30 * time.Minute

// FireBy returns the latest moment a job anchored at anchor can next fire,
// accounting for recurring scheduler jitter up to 30 minutes.
func (s CronSchedule) FireBy(anchor time.Time, recurring bool) (time.Time, bool) {
	match, ok := s.Next(anchor)
	if !ok {
		return time.Time{}, false
	}
	if !recurring {
		return match, true
	}
	following, ok := s.Next(match)
	if !ok {
		return match, true
	}
	return match.Add(min(following.Sub(match), cronRecurringCapLimit)), true
}
