package claude

import (
	"time"

	"agent-overflow/internal/provider"
)

// cronSchedule aliases the shared 5-field cron schedule in internal/provider
// so Claude's parser and tests share one implementation with ACP/AGY.
type cronSchedule struct {
	provider.CronSchedule
}

func parseCronSchedule(expr string) (cronSchedule, bool) {
	s, ok := provider.ParseCronSchedule(expr)
	if !ok {
		return cronSchedule{}, false
	}
	return cronSchedule{CronSchedule: s}, true
}

func (s cronSchedule) next(after time.Time) (time.Time, bool) {
	return s.CronSchedule.Next(after)
}

func (s cronSchedule) fireBy(anchor time.Time, recurring bool) (time.Time, bool) {
	return s.CronSchedule.FireBy(anchor, recurring)
}
