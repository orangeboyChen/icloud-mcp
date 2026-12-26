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
	"gorm.io/gorm"
)

var _ = Describe("durable message callbacks", func() {
	var s *store
	var h http.Handler
	var db *gorm.DB
	var dsn, prefix, params, unsubscribe string
	var calls, checks int
	var status int
	var ids []string
	var reject bool
	var secret []byte
	BeforeEach(func(ctx SpecContext) {
		db, dsn, prefix = database(ctx)
		s = &store{db: db, key: ingestKey, events: &events{db: db, binding: digest([]byte(readKey))}}
		calls, checks, status = 0, 0, 204
		ids = nil
		reject = false
		secret = []byte(strings.Repeat("x", 32))
		unsubscribe = `{"name":"message.received","arguments":{},"delivery":{"url":"https://events.example.org/callback"}}`
		params = encode(map[string]any{"name": messageReceived, "_meta": map[string]string{"synthetic": "test"}, "ttlMs": 3600000, "arguments": struct{}{}, "delivery": map[string]string{"mode": "webhook", "url": "https://events.example.org/callback", "secret": "whsec_" + base64.StdEncoding.EncodeToString(secret)}})
		s.events.client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred())
			id := r.Header.Get("webhook-id")
			stamp := r.Header.Get("webhook-timestamp")
			Expect(stamp).NotTo(BeEmpty())
			Expect(r.Header.Get("X-MCP-Subscription-Id")).To(HavePrefix("sub_"))
			mac := hmac.New(sha256.New, secret)
			io.WriteString(mac, id+"."+stamp+".")
			mac.Write(body)
			Expect(r.Header.Get("webhook-signature")).To(Equal("v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))))
			var notice struct {
				Type, Challenge, Name, EventID string
				Data                           map[string]any
			}
			Expect(json.Unmarshal(body, &notice)).To(Succeed())
			if notice.Type == "verification" {
				checks++
				if reject {
					return response(200, "{}"), nil
				}
				Expect(notice.Challenge).NotTo(BeEmpty())
				return response(200, encode(map[string]string{"challenge": notice.Challenge})), nil
			}
			calls++
			Expect(notice.EventID).To(Equal(id))
			Expect(notice.Name).To(Equal(messageReceived))
			Expect(notice.Data).To(HaveLen(2))
			Expect(notice.Data["message_id"]).To(HavePrefix("msg_"))
			Expect(notice.Data["message_time"]).NotTo(BeEmpty())
			Expect(string(body)).NotTo(ContainSubstring("private"))
			ids = append(ids, id)
			return response(status, ""), nil
		})}
		h = s.handler(readKey)
	})
	count := func(model any) int64 {
		var n int64
		Expect(db.Model(model).Count(&n).Error).To(Succeed())
		return n
	}
	seed := func(ctx context.Context) {
		Expect(rpc(h, "events/subscribe", params).Error).To(BeNil())
		Expect(checks).To(Equal(1))
		first, err := s.window(ctx, time.Now().Add(-time.Minute))
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Model(&subscription{}).Where("1=1").Update("started", first.Until.Add(-time.Hour)).Error).To(Succeed())
		bootstrap := batch{Window: first.Token, Messages: []Fields{{Date: &first.Until, Body: "private bootstrap"}}}
		Expect(send(h, "POST", ingestPath, ingestKey, encode(bootstrap)).Code).To(Equal(200))
		Expect(send(h, "POST", ingestPath, ingestKey, `{"messages":[{"source_id":"archive","body":"private backfill"}]}`).Code).To(Equal(200))
		Expect(count(&delivery{})).To(BeZero())
	}
	upload := func(ctx context.Context, id string) string {
		delta, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		date := delta.Until.Add(-time.Millisecond)
		return encode(batch{Window: delta.Token, Messages: []Fields{
			{SourceID: id, Date: &date, Body: "private fixture", Sender: "private sender", Direction: "incoming"},
			{SourceID: id, Date: &date, Body: "private fixture", Sender: "private sender", Direction: "incoming"},
			{SourceID: "out-" + id, Date: &date, Body: "private", Direction: "outgoing"},
		}})
	}
	It("keeps one published fallback and delivery when upgrading a signed overlap", func(ctx SpecContext) {
		seed(ctx)
		second := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Second)
		legacy := Fields{Date: &second, Body: "synthetic repeated text", Sender: "fixture"}
		submit := func(bounds window, key string, rows ...Fields) receipt {
			ack, err := s.save(ctx, []byte(encode(batch{Window: bounds.Token, Messages: rows})), key)
			Expect(err).NotTo(HaveOccurred())
			return ack
		}
		scan := func() window {
			bounds, err := s.window(ctx, time.Now())
			Expect(err).NotTo(HaveOccurred())
			return bounds
		}
		Expect(submit(scan(), "legacy", legacy).Inserted).To(Equal(1))
		original, err := normalize(legacy)
		Expect(err).NotTo(HaveOccurred())
		Expect(count(&delivery{})).To(Equal(int64(1)))
		overlap := scan()
		Expect(overlap.From).To(BeTemporally("==", second))
		precise := func(ms int) Fields {
			f := legacy
			f.Date = new(second.Add(time.Duration(ms) * time.Millisecond))
			f.Properties = map[string]any{"datePrecision": "microseconds"}
			return f
		}
		first := precise(250)
		Expect(submit(overlap, "upgrade", first, first).Inserted).To(BeZero())
		Expect(submit(overlap, "new-request", first).Inserted).To(BeZero())
		Expect(count(&delivery{})).To(Equal(int64(1)))
		saved, err := s.Get(ctx, original.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(saved.ID).To(Equal(original.ID))
		other := precise(750)
		different := precise(250)
		different.Body = "different synthetic text"
		Expect(submit(overlap, "another", first, other, different).Inserted).To(Equal(2))
		Expect(submit(overlap, "retry", other, first, different).Inserted).To(BeZero())
		Expect(count(&delivery{})).To(Equal(int64(3)))
		Expect(send(h, "POST", ingestPath, ingestKey, encode(batch{Window: scan().Token, Messages: []Fields{first}})).Code).To(Equal(400))
	})

	It("reserves the old ID for an exact match and keeps a different fractional peer across pages", func(ctx SpecContext) {
		seed(ctx)
		t := time.Now().UTC().Truncate(time.Second).Add(-8 * time.Second)
		old := Fields{Date: &t, Sender: "fixture", Body: "synthetic"}
		legacy, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{old}})), "previous")
		Expect(err).NotTo(HaveOccurred())
		Expect(legacy.Inserted).To(Equal(1))
		w, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		exact := old
		exact.Properties = map[string]any{"datePrecision": "microseconds"}
		peer := exact
		peer.Date = new(t.Add(250 * time.Millisecond))
		part := encode(batch{Window: w.Token, Messages: []Fields{peer, exact}, End: "2", Total: "3"})
		pending, err := s.save(ctx, []byte(part), "head")
		Expect(err).NotTo(HaveOccurred())
		Expect(pending.Pending).To(BeTrue())
		Expect(count(&delivery{})).To(BeZero())
		last := encode(batch{Window: w.Token, Messages: []Fields{peer}, End: "3", Total: "3"})
		committed, err := s.save(ctx, []byte(last), "tail")
		Expect(err).NotTo(HaveOccurred())
		Expect(committed.Inserted).To(Equal(1))
		Expect(count(&delivery{})).To(Equal(int64(1)))
		Expect(count(&Message{})).To(Equal(int64(4)))
	})

	It("keeps precise whole seconds distinct from identical subsecond messages", func(ctx SpecContext) {
		seed(ctx)
		t := time.Now().UTC().Truncate(time.Second).Add(-time.Second * 10)
		a := Fields{Date: &t, Sender: "fixture", Body: "same", Properties: map[string]any{"datePrecision": "microseconds"}}
		w, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		first, err := s.save(ctx, []byte(encode(batch{Window: w.Token, Messages: []Fields{a}})), "exact")
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Inserted).To(Equal(1))
		next, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		a.Date = new(t.Add(250 * time.Millisecond))
		later, err := s.save(ctx, []byte(encode(batch{Window: next.Token, Messages: []Fields{a}})), "distinct")
		Expect(err).NotTo(HaveOccurred())
		Expect(later.Inserted).To(Equal(1))
		Expect(count(&delivery{})).To(Equal(int64(2)))
	})

	It("keeps the challenge, renewals and revocations bound to one credential", func(ctx SpecContext) {
		reject = true
		Expect(rpc(h, "events/subscribe", params).Error.Code).To(Equal(-32015))
		Expect(count(&subscription{})).To(BeZero())
		reject = false
		one := rpc(h, "events/subscribe", params)
		Expect(one.Error).To(BeNil())
		Expect(string(one.Result)).To(ContainSubstring("refreshBefore"))
		Expect(rpc(h, "events/subscribe", params).Error).To(BeNil())
		Expect(count(&subscription{})).To(Equal(int64(1)))
		Expect(checks).To(Equal(2))
		secret = []byte(strings.Repeat("z", 32))
		var cfg map[string]any
		Expect(json.Unmarshal([]byte(params), &cfg)).To(Succeed())
		cfg["delivery"].(map[string]any)["secret"] = "whsec_" + base64.StdEncoding.EncodeToString(secret)
		Expect(rpc(h, "events/subscribe", encode(cfg)).Error).To(BeNil())
		Expect(checks).To(Equal(3))
		Expect(rpc(h, "events/unsubscribe", unsubscribe).Error).To(BeNil())
		Expect(count(&subscription{})).To(BeZero())
		Expect(rpc(h, "events/unsubscribe", unsubscribe).Error).To(BeNil())
		Expect(checks).To(Equal(3))
	})
	It("rolls back a failed outbox write and recovers with the same window", func(ctx SpecContext) {
		seed(ctx)
		data := upload(ctx, "rollback")
		creates := 0
		Expect(db.Callback().Create().Before("gorm:create").Register("synthetic:reject-outbox", func(tx *gorm.DB) {
			creates++
			if creates == 3 { // Two messages are inserted before the outbox job.
				tx.AddError(errors.New("synthetic outbox insertion failure"))
			}
		})).To(Succeed())
		Expect(send(h, "POST", ingestPath, ingestKey, data).Code).To(Equal(503))
		Expect(creates).To(Equal(3))
		Expect(count(&Message{})).To(Equal(int64(2)))
		Expect(count(&delivery{})).To(BeZero())
		Expect(db.Callback().Create().Remove("synthetic:reject-outbox")).To(Succeed())
		for _, body := range []string{data, data, data + " "} {
			Expect(send(h, "POST", ingestPath, ingestKey, body).Code).To(Equal(200))
		}
		Expect(count(&delivery{})).To(Equal(int64(1)))
		Expect(calls).To(BeZero())
		status = 503
		Expect(s.events.deliver(ctx)).To(BeTrue())
		var job delivery
		Expect(db.Take(&job).Error).To(Succeed())
		Expect(job.Attempts).To(Equal(1))
		Expect(job.NextAttempt).To(BeTemporally(">", time.Now()))
		Expect(s.events.deliver(ctx)).To(BeFalse())
		Expect(db.Model(&job).Update("next_attempt", time.Now().Add(-time.Minute)).Error).To(Succeed())
		db2 := openSyntheticDB(dsn, prefix)
		pool, err := db2.DB()
		Expect(err).NotTo(HaveOccurred())
		defer pool.Close()
		replica := *s.events
		replica.db = db2
		replica.binding = "different"
		Expect(replica.deliver(ctx)).To(BeFalse())
		replica.binding = s.events.binding
		status = 200
		Expect(replica.deliver(ctx)).To(BeTrue())
		Expect(ids).To(Equal([]string{job.EventID, job.EventID}))
		Expect(count(&delivery{})).To(BeZero())
		Expect(toolCall(h, "get_message", Lookup{job.MessageID}, false)).To(ContainSubstring("private fixture"))
	})
	It("allows one of two independent workers to deliver a locked job", func(ctx SpecContext) {
		seed(ctx)
		_, err := s.save(ctx, []byte(upload(ctx, "worker")), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(count(&delivery{})).To(Equal(int64(1)))

		entered := make(chan struct{})
		release := make(chan struct{})
		original := s.events.client
		s.events.client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			select {
			case entered <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return response(204, ""), nil
		})}
		worker := make(chan error, 1)
		go func() {
			_, err := s.events.deliver(ctx)
			worker <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			Expect(<-worker).NotTo(HaveOccurred())
			Fail("delivery worker did not reach the callback")
		}

		peer := openSyntheticDB(dsn, prefix)
		pool, err := peer.DB()
		Expect(err).NotTo(HaveOccurred())
		defer pool.Close()
		other := *s.events
		other.db = peer
		other.client = original
		Expect(other.deliver(ctx)).To(BeFalse())

		close(release)
		Expect(<-worker).To(Succeed())
		Expect(calls).To(BeZero())
		Expect(count(&delivery{})).To(BeZero())
	})
	It("removes expired, rotated and gone subscriptions without replaying stale rows", func(ctx SpecContext) {
		seed(ctx)
		for i, reason := range []string{"rotated", "expired", "gone"} {
			if i == 2 {
				Expect(db.Model(&subscription{}).Where("1=1").Update("started", time.Now().Add(-time.Hour)).Error).To(Succeed())
			}
			_, err := s.save(ctx, []byte(upload(ctx, reason)), "")
			Expect(err).NotTo(HaveOccurred())
			switch i {
			case 0:
				Expect(db.Model(&delivery{}).Where("1=1").Update("occurred", time.Now().Add(-25*time.Hour)).Error).To(Succeed())
			case 1:
				Expect(db.Model(&subscription{}).Where("1=1").Update("started", time.Now().Add(time.Second)).Error).To(Succeed())
			case 2:
				status = 410
			}
			Expect(s.events.deliver(ctx)).To(BeTrue())
			Expect(count(&delivery{})).To(BeZero())
		}
		Expect(calls).To(Equal(1))
		Expect(count(&subscription{})).To(BeZero())
		Expect(db.Create(&subscription{ID: "expired", Expires: time.Now().Add(-time.Hour)}).Error).To(Succeed())
		Expect(s.events.pruneSubscriptions(ctx, time.Now())).To(Succeed())
		Expect(count(&subscription{})).To(BeZero())
	})
	It("bounds challenge bodies and treats transport failure as retryable", func(ctx SpecContext) {
		e := s.events
		sub := subscription{URL: "https://events.example.org/x"}
		code, _ := e.post(ctx, subscription{}, "id", nil, false)
		Expect(code).To(Equal(403))
		for _, body := range []string{"bad", strings.Repeat("x", 4097)} {
			e.client.Transport = transport(func(*http.Request) (*http.Response, error) { return response(200, body), nil })
			code, value := e.post(ctx, sub, "id", nil, true)
			Expect(code).To(Equal(200))
			Expect(value).To(BeEmpty())
		}
		e.client.Transport = transport(func(*http.Request) (*http.Response, error) { return nil, errors.New("synthetic") })
		code, _ = e.post(ctx, sub, "id", nil, true)
		Expect(code).To(BeZero())
		Expect(e.enqueue(db, []Message{{}}, time.Now())).To(Succeed())
		Expect(e.enqueue(db, []Message{{Fields: Fields{Date: new(time.Now().Add(-72 * time.Hour))}}}, time.Now())).To(Succeed())
	})
})
