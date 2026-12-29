package messages

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"time"

	"github.com/orangeboyChen/icloud-mcp/internal/calendar"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const calendarSyncInterval = time.Minute

type calendarCheckpoint struct {
	Scope      string `gorm:"primaryKey"`
	CalendarID string `gorm:"primaryKey"`
	Version    int64
	Token      string
	Resources  map[string]calendar.Resource `gorm:"serializer:json"`
}

type calendarSource interface {
	SyncScope() string
	SyncCalendars(context.Context) ([]calendar.Calendar, error)
	Sync(context.Context, calendar.Calendar, calendar.SyncState) (calendar.SyncState, error)
}

func (e events) runCalendarSync(ctx context.Context, source calendarSource) {
	ticker := time.NewTicker(calendarSyncInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := e.pollCalendars(ctx, source); err != nil && ctx.Err() == nil {
			slog.Warn("iCloud Calendar synchronization will retry")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e events) pollCalendars(ctx context.Context, source calendarSource) error {
	discovery, done := context.WithTimeout(ctx, 40*time.Second)
	calendars, err := source.SyncCalendars(discovery)
	done()
	if err != nil {
		return err
	}
	// A replica with a different MCP key needs its own delivery checkpoint.
	scope := digest([]byte(e.binding + ":" + source.SyncScope()))
	var failed error
	for _, cal := range calendars {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		item, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := e.pollCalendar(item, source, scope, cal)
		cancel()
		if err != nil {
			failed = err
		}
	}
	return failed
}

func (e events) pollCalendar(ctx context.Context, source calendarSource, scope string, cal calendar.Calendar) error {
	var state calendarCheckpoint
	err := e.db.WithContext(ctx).Take(&state, "scope = ? AND calendar_id = ?", scope, cal.ID).Error
	baseline := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !baseline {
		return err
	}

	before := calendar.SyncState{Token: state.Token, Resources: state.Resources}
	next, err := source.Sync(ctx, cal, before)
	if err != nil {
		return err
	}
	if !baseline && next.Token == before.Token {
		return nil
	}
	now := time.Now().UTC()
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if baseline {
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&calendarCheckpoint{
				Scope: scope, CalendarID: cal.ID, Version: 1, Token: next.Token, Resources: next.Resources,
			}).Error
		}
		// Only the replica holding the observed revision may advance it. Outbox
		// insertion and advancement commit or roll back together.
		update := tx.Model(&state).Where("version = ?", state.Version).Select("version", "token", "resources").
			Updates(calendarCheckpoint{Version: state.Version + 1, Token: next.Token, Resources: next.Resources})
		if update.Error != nil || update.RowsAffected == 0 {
			return update.Error
		}
		return e.enqueueCalendar(tx, cal.ID, before.Changes(next), now)
	})
}

func (e events) enqueueCalendar(tx *gorm.DB, calendarID string, changes []calendar.Change, now time.Time) error {
	if len(changes) == 0 {
		return nil
	}
	var subscriptions []subscription
	if err := e.active(tx, now).Where("name = ? AND started <= ?", calendarChanged, now).Find(&subscriptions).Error; err != nil {
		return err
	}
	var jobs []delivery
	for _, change := range changes {
		eventID := "evt_" + rand.Text()
		for _, sub := range subscriptions {
			jobs = append(jobs, delivery{
				SubscriptionID: sub.ID, MessageID: eventID, EventID: eventID, CalendarID: calendarID, CalendarEventID: change.EventID,
				Operation: change.Operation, Occurred: now, NextAttempt: now,
			})
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	return tx.CreateInBatches(&jobs, 500).Error
}
