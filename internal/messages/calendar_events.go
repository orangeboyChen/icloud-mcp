package messages

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/orangeboyChen/icloud-mcp/internal/calendar"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const calendarPagesPerRound = 4

type calendarCheckpoint struct {
	Scope           string `gorm:"primaryKey"`
	CalendarID      string `gorm:"primaryKey"`
	Version         int64
	Token           string
	Resources       map[string]calendar.Resource `gorm:"serializer:json"`
	StagedToken     string
	StagedResources map[string]calendar.Resource `gorm:"serializer:json"`
}

type calendarSource interface {
	SyncScope() string
	SyncCalendars(context.Context) ([]calendar.Calendar, error)
	SyncPage(context.Context, calendar.Calendar, calendar.SyncState) (calendar.SyncState, bool, error)
}

func (e events) pollCalendars(ctx context.Context, source calendarSource, lease *calendarPollSchedule) error {
	discovery, done := context.WithTimeout(ctx, 40*time.Second)
	calendars, err := source.SyncCalendars(discovery)
	done()
	if err != nil {
		return err
	}
	if lease != nil {
		calendars = calendarsAfter(calendars, lease.Cursor)
	}
	// A replica with a different MCP key needs its own delivery checkpoint.
	scope := digest([]byte(e.binding + ":" + source.SyncScope()))
	var failed error
	for range calendarPagesPerRound {
		if len(calendars) == 0 {
			break
		}
		var remaining []calendar.Calendar
		for _, cal := range calendars {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			item, cancel := context.WithTimeout(ctx, 2*time.Minute)
			more, err := e.pollCalendarPage(item, source, scope, cal)
			cancel()
			var busy *calendar.BusyError
			if errors.As(err, &busy) && ctx.Err() != nil {
				return err
			}
			// Save the last finished attempt. If the round interrupted this page,
			// the next replica starts here with a fresh page deadline.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if lease != nil {
				update := e.db.WithContext(ctx).Model(lease).Where("owner = ?", lease.Owner).Update("cursor", cal.ID)
				if update.Error != nil {
					return errors.Join(err, update.Error)
				}
				if update.RowsAffected == 0 {
					return errors.Join(err, errors.New("calendar polling lease lost"))
				}
			}
			if busy != nil {
				return err
			}
			if err != nil {
				failed = err
			} else if more {
				remaining = append(remaining, cal)
			}
		}
		calendars = remaining
	}
	return failed
}

func calendarsAfter(items []calendar.Calendar, cursor string) []calendar.Calendar {
	items = slices.Clone(items)
	slices.SortFunc(items, func(a, b calendar.Calendar) int { return strings.Compare(a.ID, b.ID) })
	for i, cal := range items {
		if cal.ID > cursor {
			return slices.Concat(items[i:], items[:i])
		}
	}
	return items
}

func (e events) pollCalendarPage(ctx context.Context, source calendarSource, scope string, cal calendar.Calendar) (bool, error) {
	var state calendarCheckpoint
	err := e.db.WithContext(ctx).Take(&state, "scope = ? AND calendar_id = ?", scope, cal.ID).Error
	missing := errors.Is(err, gorm.ErrRecordNotFound)
	if err != nil && !missing {
		return false, err
	}
	committed := calendar.SyncState{Token: state.Token, Resources: state.Resources}
	start := committed
	if state.StagedToken != "" {
		start = calendar.SyncState{Token: state.StagedToken, Resources: state.StagedResources}
	}
	next, more, err := source.SyncPage(ctx, cal, start)
	if err != nil {
		return false, err
	}
	if !more && state.StagedToken == "" && committed.Token == next.Token {
		return false, nil
	}

	updated := calendarCheckpoint{
		Scope: scope, CalendarID: cal.ID, Version: state.Version + 1,
		Token: next.Token, Resources: next.Resources,
	}
	if more {
		updated.Token, updated.Resources = committed.Token, committed.Resources
		updated.StagedToken, updated.StagedResources = next.Token, next.Resources
	}
	saved := false
	now := time.Now().UTC()
	err = e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var write *gorm.DB
		if missing {
			write = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&updated)
		} else {
			write = tx.Model(&state).Where("version = ?", state.Version).
				Select("version", "token", "resources", "staged_token", "staged_resources").Updates(updated)
		}
		if write.Error != nil || write.RowsAffected == 0 {
			return write.Error
		}
		saved = true
		// Staging cannot publish changes. Finishing a first baseline is silent;
		// finishing a subsequent delta publishes with the checkpoint in one commit.
		if more || committed.Token == "" {
			return nil
		}
		return e.enqueueCalendar(tx, cal.ID, committed.Changes(next), now)
	})
	return saved && more, err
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
