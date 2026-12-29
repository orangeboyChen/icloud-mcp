package messages

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	mathrand "math/rand/v2"
	"time"

	"github.com/orangeboyChen/icloud-mcp/internal/calendar"
	"gorm.io/gorm/clause"
)

const (
	defaultCalendarSyncInterval = 5 * time.Minute
	calendarRoundTimeout        = 5 * time.Minute
	calendarLeaseDuration       = 6 * time.Minute
	calendarLeaseCheck          = 30 * time.Second
)

// The account's next-attempt time also acts as its lease expiration while a
// poll is running. A failed pod leaves a recoverable, time-limited claim.
type calendarPollSchedule struct {
	Scope       string `gorm:"primaryKey"`
	Owner       string
	Cursor      string
	NextAttempt time.Time
	Failures    int
}

func calendarSyncInterval(value string) (time.Duration, error) {
	if value == "" {
		return defaultCalendarSyncInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Minute {
		return 0, errors.New("ICLOUD_CALDAV_SYNC_INTERVAL must be a duration of at least 1m")
	}
	return interval, nil
}

func (e events) runCalendarSync(ctx context.Context, source calendarSource, interval time.Duration) {
	for ctx.Err() == nil {
		delay, err := e.pollCalendarOnSchedule(ctx, source, interval)
		if err != nil && ctx.Err() == nil {
			var busy *calendar.BusyError
			if errors.As(err, &busy) {
				slog.Warn("iCloud Calendar is temporarily busy", "retry_in", delay)
			} else {
				slog.Warn("iCloud Calendar synchronization will retry", "retry_in", delay)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (e events) pollCalendarOnSchedule(ctx context.Context, source calendarSource, interval time.Duration) (time.Duration, error) {
	state, acquired, err := e.claimCalendarPoll(ctx, source.SyncScope(), time.Now())
	if err != nil || !acquired {
		return calendarLeaseCheck, err
	}
	round, cancel := context.WithTimeout(ctx, calendarRoundTimeout)
	pollErr := e.pollCalendars(round, source, &state)
	cancel()
	now := time.Now()
	delay, failures := calendarPollDelay(interval, state.Failures, now, pollErr)
	// Publish the cooldown even if shutdown canceled the poll. A lost process
	// leaves the lease in place until its expiry.
	finish, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	err = e.db.WithContext(finish).Model(&calendarPollSchedule{}).
		Where("scope = ? AND owner = ?", state.Scope, state.Owner).
		Updates(map[string]any{"owner": "", "next_attempt": now.Add(delay), "failures": failures}).Error
	if err != nil {
		return calendarLeaseCheck, err
	}
	return delay, pollErr
}

func (e events) claimCalendarPoll(ctx context.Context, scope string, now time.Time) (calendarPollSchedule, bool, error) {
	state := calendarPollSchedule{Scope: scope, Owner: rand.Text(), NextAttempt: now.Add(calendarLeaseDuration)}
	result := e.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "scope"}},
		DoUpdates: clause.AssignmentColumns([]string{"owner", "next_attempt"}),
		Where:     clause.Where{Exprs: []clause.Expression{clause.Lte{Column: clause.Column{Table: clause.CurrentTable, Name: "next_attempt"}, Value: now}}},
	}, clause.Returning{}).Create(&state)
	return state, result.RowsAffected != 0, result.Error
}

func calendarPollDelay(interval time.Duration, failures int, now time.Time, err error) (time.Duration, int) {
	if err == nil {
		return interval, 0
	}
	failures = min(failures+1, 16)
	// Double the retry window after consecutive failures, up to an hour.
	// Jitter stays within the upper half and never retries faster than normal.
	window := min(interval, time.Hour)
	for i := 0; i < failures && window < time.Hour; i++ {
		window = min(2*window, time.Hour)
	}
	delay := max(interval, window/2+mathrand.N(window/2))
	var busy *calendar.BusyError
	if errors.As(err, &busy) {
		delay = max(delay, busy.RetryAt.Sub(now))
	}
	return delay, failures
}
