package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/robfig/cron/v3"
)

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type CreateScheduleInput struct {
	SessionID          string
	Title              string
	CronExpr           string
	Goal               string
	Constraints        string
	AcceptanceCriteria string
	Enabled            *bool
	CatchupPolicy      string
}

type UpdateScheduleInput struct {
	Title              *string
	CronExpr           *string
	Goal               *string
	Constraints        *string
	AcceptanceCriteria *string
	Enabled            *bool
	CatchupPolicy      *string
}

func ParseCronExpr(expr string) (cron.Schedule, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: cron_expr is required", store.ErrInvalidInput)
	}
	spec, err := cronParser.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid cron_expr %q: %v", store.ErrInvalidInput, trimmed, err)
	}
	return spec, nil
}

func NormalizeCatchupPolicy(raw string) (domain.CatchupPolicy, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case "", "skip":
		return domain.CatchupSkip, nil
	case "run_once", "run-once":
		return domain.CatchupRunOnce, nil
	default:
		return "", fmt.Errorf("%w: invalid catchup_policy %q (must be 'skip' or 'run_once')", store.ErrInvalidInput, raw)
	}
}

func (r *Runtime) notifyScheduler() {
	select {
	case r.schedNotify <- struct{}{}:
	default:
	}
}

func (r *Runtime) CreateSchedule(ctx context.Context, in CreateScheduleInput) (domain.Schedule, error) {
	goal := strings.TrimSpace(in.Goal)
	if goal == "" {
		return domain.Schedule{}, fmt.Errorf("%w: goal is required", store.ErrInvalidInput)
	}
	spec, err := ParseCronExpr(in.CronExpr)
	if err != nil {
		return domain.Schedule{}, err
	}
	policy, err := NormalizeCatchupPolicy(in.CatchupPolicy)
	if err != nil {
		return domain.Schedule{}, err
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	var nextRun *time.Time
	if enabled {
		t := spec.Next(r.now()).UTC()
		nextRun = &t
	}
	sc, err := r.store.CreateSchedule(ctx, store.CreateScheduleInput{
		SessionID:          strings.TrimSpace(in.SessionID),
		Title:              strings.TrimSpace(in.Title),
		CronExpr:           strings.TrimSpace(in.CronExpr),
		Goal:               goal,
		Constraints:        strings.TrimSpace(in.Constraints),
		AcceptanceCriteria: strings.TrimSpace(in.AcceptanceCriteria),
		Enabled:            enabled,
		CatchupPolicy:      policy,
		NextRunAt:          nextRun,
	})
	if err != nil {
		return domain.Schedule{}, err
	}
	r.notifyScheduler()
	return sc, nil
}

func (r *Runtime) UpdateSchedule(ctx context.Context, id string, in UpdateScheduleInput) (domain.Schedule, error) {
	existing, err := r.store.GetSchedule(ctx, id)
	if err != nil {
		return domain.Schedule{}, err
	}

	effectiveCron := existing.CronExpr
	cronChanged := false
	if in.CronExpr != nil {
		trimmed := strings.TrimSpace(*in.CronExpr)
		if _, err := ParseCronExpr(trimmed); err != nil {
			return domain.Schedule{}, err
		}
		if trimmed != existing.CronExpr {
			cronChanged = true
		}
		effectiveCron = trimmed
	}

	if in.Goal != nil && strings.TrimSpace(*in.Goal) == "" {
		return domain.Schedule{}, fmt.Errorf("%w: goal cannot be empty", store.ErrInvalidInput)
	}

	var policyPtr *domain.CatchupPolicy
	if in.CatchupPolicy != nil {
		p, err := NormalizeCatchupPolicy(*in.CatchupPolicy)
		if err != nil {
			return domain.Schedule{}, err
		}
		policyPtr = &p
	}

	newEnabled := existing.Enabled
	if in.Enabled != nil {
		newEnabled = *in.Enabled
	}

	storeIn := store.UpdateScheduleInput{
		Title:              in.Title,
		CronExpr:           in.CronExpr,
		Goal:               in.Goal,
		Constraints:        in.Constraints,
		AcceptanceCriteria: in.AcceptanceCriteria,
		Enabled:            in.Enabled,
		CatchupPolicy:      policyPtr,
	}

	if !newEnabled {
		storeIn.ClearNextRunAt = true
	} else if !existing.Enabled || cronChanged || existing.NextRunAt == nil {
		spec, err := ParseCronExpr(effectiveCron)
		if err != nil {
			return domain.Schedule{}, err
		}
		next := spec.Next(r.now()).UTC()
		storeIn.NextRunAt = &next
	}

	updated, err := r.store.UpdateSchedule(ctx, id, storeIn)
	if err != nil {
		return domain.Schedule{}, err
	}
	r.notifyScheduler()
	return updated, nil
}

func (r *Runtime) DeleteSchedule(ctx context.Context, id string) error {
	if err := r.store.DeleteSchedule(ctx, id); err != nil {
		return err
	}
	r.notifyScheduler()
	return nil
}

// ReconcileSchedules loads enabled schedules at startup and applies each schedule's
// configured catchup_policy ('skip' or 'run_once') for missed firing windows.
func (r *Runtime) ReconcileSchedules(ctx context.Context) ([]string, error) {
	schedules, err := r.store.ListSchedules(ctx, "", true)
	if err != nil {
		return nil, err
	}
	now := r.now()
	var triggeredTaskIDs []string

	for _, sc := range schedules {
		spec, err := ParseCronExpr(sc.CronExpr)
		if err != nil {
			continue
		}
		if sc.NextRunAt == nil || sc.NextRunAt.IsZero() {
			next := spec.Next(now).UTC()
			_, _, _ = r.store.AdvanceScheduleNextRun(ctx, sc.ID, nil, next, false, "")
			continue
		}
		if sc.NextRunAt.UTC().After(now) {
			continue
		}

		// Missed at least one scheduled slot while offline (or due right at startup).
		next := spec.Next(now).UTC()
		switch sc.CatchupPolicy {
		case domain.CatchupRunOnce:
			_, task, created, terr := r.store.TriggerScheduleRun(ctx, sc.ID, *sc.NextRunAt, now, next, true)
			if terr == nil && created && task.ID != "" {
				triggeredTaskIDs = append(triggeredTaskIDs, task.ID)
			}
		default:
			_, _, _ = r.store.AdvanceScheduleNextRun(ctx, sc.ID, sc.NextRunAt, next, true, "missed_while_offline")
		}
	}
	return triggeredTaskIDs, nil
}

// ProcessDueSchedules evaluates enabled schedules at 'now', atomically triggers any due schedules,
// and returns the list of newly created task IDs plus the wait duration until the earliest next run
// (-1 when no enabled schedules exist).
func (r *Runtime) ProcessDueSchedules(ctx context.Context, now time.Time) ([]string, time.Duration, error) {
	schedules, err := r.store.ListSchedules(ctx, "", true)
	if err != nil {
		return nil, 0, err
	}
	nowUTC := now.UTC()
	var triggeredIDs []string
	var minWait time.Duration = -1

	recordWait := func(d time.Duration) {
		if d < 0 {
			d = 0
		}
		if minWait < 0 || d < minWait {
			minWait = d
		}
	}

	for _, sc := range schedules {
		spec, err := ParseCronExpr(sc.CronExpr)
		if err != nil {
			continue
		}
		if sc.NextRunAt == nil || sc.NextRunAt.IsZero() {
			next := spec.Next(nowUTC).UTC()
			_, _, _ = r.store.AdvanceScheduleNextRun(ctx, sc.ID, nil, next, false, "")
			recordWait(next.Sub(nowUTC))
			continue
		}
		dueAt := sc.NextRunAt.UTC()
		if !dueAt.After(nowUTC) {
			next := spec.Next(nowUTC).UTC()
			_, task, created, terr := r.store.TriggerScheduleRun(ctx, sc.ID, dueAt, nowUTC, next, false)
			if terr == nil && created && task.ID != "" {
				triggeredIDs = append(triggeredIDs, task.ID)
			}
			recordWait(next.Sub(nowUTC))
			continue
		}
		recordWait(dueAt.Sub(nowUTC))
	}
	return triggeredIDs, minWait, nil
}

func (r *Runtime) schedulerLoop() {
	defer r.wg.Done()
	for {
		if r.rootCtx.Err() != nil {
			return
		}
		triggeredIDs, wait, err := r.ProcessDueSchedules(r.rootCtx, r.now())
		for _, tid := range triggeredIDs {
			r.Enqueue(tid)
		}
		if err != nil {
			wait = time.Second
		}

		if wait < 0 {
			// No enabled schedules: park until a schedule changes or runtime stops (zero busy-wait).
			select {
			case <-r.rootCtx.Done():
				return
			case <-r.schedNotify:
				continue
			}
		}
		if wait < 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}

		timer := time.NewTimer(wait)
		select {
		case <-r.rootCtx.Done():
			timer.Stop()
			return
		case <-r.schedNotify:
			timer.Stop()
		case <-timer.C:
		}
	}
}
