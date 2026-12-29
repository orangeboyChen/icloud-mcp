package messages

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/orangeboyChen/icloud-mcp/internal/calendar"
)

type calendarFixture struct {
	sync           func(calendar.SyncState) (calendar.SyncState, error)
	discoveryError error
	calendars      []calendar.Calendar
}

func (f calendarFixture) SyncScope() string { return "synthetic" }
func (f calendarFixture) SyncCalendars(context.Context) ([]calendar.Calendar, error) {
	if f.calendars != nil {
		return f.calendars, f.discoveryError
	}
	return []calendar.Calendar{{ID: "synthetic-calendar"}}, f.discoveryError
}
func (f calendarFixture) Sync(_ context.Context, _ calendar.Calendar, before calendar.SyncState) (calendar.SyncState, error) {
	return f.sync(before)
}

var _ = It("delivers signed external calendar changes with a durable checkpoint and a silent initial import", func(ctx SpecContext) {
	db, dsn, prefix := database(ctx)
	secret := []byte(strings.Repeat("c", 32))
	status := 204
	var notices []struct {
		Type, Challenge, EventID, Name string
		Data                           map[string]string
	}
	client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		Expect(err).NotTo(HaveOccurred())
		var notice struct {
			Type, Challenge, EventID, Name string
			Data                           map[string]string
		}
		Expect(json.Unmarshal(body, &notice)).To(Succeed())
		id := r.Header.Get("webhook-id")
		mac := hmac.New(sha256.New, secret)
		io.WriteString(mac, id+"."+r.Header.Get("webhook-timestamp")+".")
		mac.Write(body)
		Expect(r.Header.Get("webhook-signature")).To(Equal("v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))))
		if notice.Type == "verification" {
			return response(200, encode(map[string]string{"challenge": notice.Challenge})), nil
		}
		Expect(notice.EventID).To(Equal(id))
		notices = append(notices, notice)
		return response(status, ""), nil
	})}
	e := events{db: db, binding: digest([]byte(readKey)), client: client, calendarEnabled: true}
	h := (&store{db: db, key: ingestKey, events: &e}).handler(readKey)
	Expect(string(rpc(h, "events/list", "{}").Result)).To(ContainSubstring(calendarChanged))
	params := func(name string) string {
		return encode(map[string]any{"name": name, "delivery": map[string]string{
			"mode": "webhook", "url": "https://receiver.example.invalid/event", "secret": "whsec_" + base64.StdEncoding.EncodeToString(secret),
		}})
	}
	Expect(rpc(h, "events/subscribe", params(calendarChanged)).Error).To(BeNil())
	Expect(rpc(h, "events/subscribe", params(messageReceived)).Error).To(BeNil())
	var count int64
	Expect(db.Model(&subscription{}).Count(&count).Error).To(Succeed())
	Expect(count).To(Equal(int64(2)))

	base := calendar.SyncState{Token: "baseline", Resources: map[string]calendar.Resource{
		"to-update": {ETag: `"before"`, Event: true},
		"to-delete": {ETag: `"delete"`, Event: true},
	}}
	before := ""
	fixture := calendarFixture{sync: func(state calendar.SyncState) (calendar.SyncState, error) {
		Expect(state.Token).To(Equal(before))
		return base, nil
	}}
	Expect(e.pollCalendars(ctx, fixture)).To(Succeed())
	Expect(e.deliver(ctx)).To(BeFalse())
	peer := e
	peer.db = openSyntheticDB(dsn, prefix)
	fixture.discoveryError = errors.New("synthetic unavailable")
	Expect(peer.pollCalendars(ctx, fixture)).To(MatchError(fixture.discoveryError))
	fixture.discoveryError = nil
	fixture.sync = func(state calendar.SyncState) (calendar.SyncState, error) {
		Expect(state).To(Equal(base))
		return calendar.SyncState{}, errors.New("synthetic sync failure")
	}
	Expect(peer.pollCalendars(ctx, fixture)).To(MatchError("synthetic sync failure"))
	delta := calendar.SyncState{Token: "caught-up", Resources: map[string]calendar.Resource{
		"to-update": {ETag: `"after"`, Event: true},
		"created":   {ETag: `"created"`, Event: true},
	}}
	// Force both replicas to observe the same old checkpoint before one commits.
	fixture.sync = func(state calendar.SyncState) (calendar.SyncState, error) {
		Expect(state).To(Equal(base))
		Expect(e.pollCalendars(ctx, calendarFixture{sync: func(other calendar.SyncState) (calendar.SyncState, error) {
			Expect(other).To(Equal(base))
			return delta, nil
		}})).To(Succeed())
		return delta, nil
	}
	Expect(peer.pollCalendars(ctx, fixture)).To(Succeed())
	fixture.sync = func(state calendar.SyncState) (calendar.SyncState, error) {
		Expect(state).To(Equal(delta))
		return delta, nil
	}
	Expect(peer.pollCalendars(ctx, fixture)).To(Succeed())
	Expect(db.Model(&delivery{}).Count(&count).Error).To(Succeed())
	Expect(count).To(Equal(int64(3)))
	status = 503
	Expect(peer.deliver(ctx)).To(BeTrue())
	Expect(notices).To(HaveLen(1))
	Expect(db.Model(&delivery{}).Where("event_id = ?", notices[0].EventID).Update("next_attempt", time.Now()).Error).To(Succeed())
	status = 204
	for range 3 {
		Expect(peer.deliver(ctx)).To(BeTrue())
	}
	Expect(peer.deliver(ctx)).To(BeFalse())
	Expect(notices).To(HaveLen(4))
	var payloads []map[string]string
	for _, notice := range notices {
		Expect(notice.Name).To(Equal(calendarChanged))
		Expect(notice.Data).To(HaveLen(3))
		payloads = append(payloads, notice.Data)
	}
	Expect(payloads).To(ContainElements(
		map[string]string{"calendar_id": "synthetic-calendar", "event_id": "created", "operation": "created"},
		map[string]string{"calendar_id": "synthetic-calendar", "event_id": "to-update", "operation": "updated"},
		map[string]string{"calendar_id": "synthetic-calendar", "event_id": "to-delete", "operation": "deleted"},
	))
	var retries int
	for _, notice := range notices {
		if notice.EventID == notices[0].EventID {
			retries++
		}
	}
	Expect(retries).To(Equal(2))
	Expect(rpc(h, "events/unsubscribe", params(calendarChanged)).Error).To(BeNil())
	Expect(db.Model(&subscription{}).Count(&count).Error).To(Succeed())
	Expect(count).To(Equal(int64(1)))
})

var _ = It("coordinates polls before contacting Apple and persists provider cooldown across replicas", func(ctx SpecContext) {
	db, dsn, prefix := database(ctx)
	worker := events{db: db}
	peer := events{db: openSyntheticDB(dsn, prefix)}
	interval := 5 * time.Minute
	var calls int
	retryAt := time.Now().Add(45 * time.Minute)
	source := calendarFixture{
		calendars: []calendar.Calendar{{ID: "first"}, {ID: "second"}},
		sync: func(calendar.SyncState) (calendar.SyncState, error) {
			calls++
			_, err := peer.pollCalendarOnSchedule(ctx, calendarFixture{
				discoveryError: errors.New("peer must not contact iCloud"),
			}, interval)
			Expect(err).NotTo(HaveOccurred())
			return calendar.SyncState{}, &calendar.BusyError{RetryAt: retryAt}
		},
	}
	delay, err := worker.pollCalendarOnSchedule(ctx, source, interval)
	Expect(err).To(MatchError("iCloud CalDAV is temporarily busy"))
	Expect(calls).To(Equal(1))
	Expect(delay).To(BeNumerically(">", 44*time.Minute))

	var state calendarPollSchedule
	Expect(db.Take(&state, "scope = ?", source.SyncScope()).Error).To(Succeed())
	Expect(state.NextAttempt).To(BeTemporally("~", retryAt, time.Second))
	Expect(state.Failures).To(Equal(1))
	Expect(state.Owner).To(BeEmpty())
	// A restarted worker reads the same cooldown instead of contacting Apple.
	_, err = peer.pollCalendarOnSchedule(ctx, calendarFixture{
		discoveryError: errors.New("cooldown must survive restart"),
	}, interval)
	Expect(err).NotTo(HaveOccurred())

	owner, acquired, err := peer.claimCalendarPoll(ctx, source.SyncScope(), retryAt.Add(time.Second))
	Expect(err).NotTo(HaveOccurred())
	Expect(acquired).To(BeTrue())
	Expect(owner.Failures).To(Equal(1))
	_, acquired, err = worker.claimCalendarPoll(ctx, source.SyncScope(), owner.NextAttempt.Add(-time.Second))
	Expect(err).NotTo(HaveOccurred())
	Expect(acquired).To(BeFalse())
	replacement, acquired, err := worker.claimCalendarPoll(ctx, source.SyncScope(), owner.NextAttempt.Add(time.Second))
	Expect(err).NotTo(HaveOccurred())
	Expect(acquired).To(BeTrue())
	Expect(replacement.Owner).NotTo(Equal(owner.Owner))
})

var _ = It("releases its lease on shutdown during a sync", func(ctx SpecContext) {
	db, _, _ := database(ctx)
	worker := events{db: db}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	source := calendarFixture{sync: func(calendar.SyncState) (calendar.SyncState, error) {
		cancel()
		return calendar.SyncState{}, run.Err()
	}}
	worker.runCalendarSync(run, source, defaultCalendarSyncInterval)
	var state calendarPollSchedule
	Expect(db.Take(&state, "scope = ?", source.SyncScope()).Error).To(Succeed())
	Expect(state.Owner).To(BeEmpty())
	Expect(state.NextAttempt).To(BeTemporally(">", time.Now()))
})

var _ = It("defaults to five minutes and uses bounded exponential fallback when Retry-After is absent", func() {
	interval, err := calendarSyncInterval("")
	Expect(err).NotTo(HaveOccurred())
	Expect(interval).To(Equal(5 * time.Minute))
	configured, err := calendarSyncInterval("15m")
	Expect(err).NotTo(HaveOccurred())
	Expect(configured).To(Equal(15 * time.Minute))
	for _, input := range []string{"bad", "-1m", "30s"} {
		_, err := calendarSyncInterval(input)
		Expect(err).To(HaveOccurred())
	}
	now := time.Now()
	for failures, bounds := range map[int][2]time.Duration{
		0:  {5 * time.Minute, 10 * time.Minute},
		1:  {10 * time.Minute, 20 * time.Minute},
		12: {30 * time.Minute, time.Hour},
	} {
		delay, count := calendarPollDelay(interval, failures, now, errors.New("synthetic error"))
		Expect(count).To(Equal(failures + 1))
		Expect(delay).To(BeNumerically(">=", bounds[0]))
		Expect(delay).To(BeNumerically("<", bounds[1]))
	}
	delay, count := calendarPollDelay(interval, 12, now, nil)
	Expect(delay).To(Equal(interval))
	Expect(count).To(BeZero())
})
