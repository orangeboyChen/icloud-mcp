package messages

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMessages(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Messages")
}

const ingestKey = "synthetic-write-key-123456789"
const readKey = "synthetic-read-key-123456789"
const ingestPath = "/v1/messages/ingest"
const windowPath = "/v1/messages/window"

func encode(v any) string {
	b, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func send(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

type reply struct {
	Result json.RawMessage
	Error  *struct{ Code int }
}

func rpc(h http.Handler, method, params string) reply {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":%q,"params":%s}`, method, params)
	w := send(h, "POST", "/mcp", readKey, body)
	Expect(w.Code).To(Equal(200), "%s", w.Body.String())
	var res reply
	Expect(json.Unmarshal(w.Body.Bytes(), &res)).To(Succeed())
	return res
}

func toolCall(h http.Handler, name string, args any, failed bool) string {
	r := rpc(h, "tools/call", encode(map[string]any{"name": name, "arguments": args}))
	if failed && r.Error != nil {
		return ""
	}
	Expect(r.Error).To(BeNil())
	var result struct {
		IsError           bool
		StructuredContent json.RawMessage
	}
	Expect(json.Unmarshal(r.Result, &result)).To(Succeed())
	Expect(result.IsError).To(Equal(failed), "%s", r.Result)
	return string(result.StructuredContent)
}

var _ = Describe("read-only MCP", func() {
	It("limits input, validates lookup IDs and redacts storage errors", func() {
		mock := NewMockreader(gomock.NewController(GinkgoT()))
		h := toolsHandler(mock)
		mock.EXPECT().List(gomock.Any(), Filter{Limit: 25}).Return(Page{Messages: []Message{}}, nil)
		mock.EXPECT().Conversations(gomock.Any(), Filter{Limit: 25}).Return(Chats{Conversations: []Chat{}}, nil)
		toolCall(h, "list_messages", Filter{}, false)
		toolCall(h, "list_conversations", Filter{}, false)
		toolCall(h, "search_messages", Filter{Query: " "}, true)
		toolCall(h, "list_messages", Filter{Limit: 101}, true)
		toolCall(h, "list_conversations", Filter{Offset: -1}, true)
		toolCall(h, "get_message", Lookup{"invalid"}, true)
		id := "msg_" + strings.Repeat("a", 64)
		mock.EXPECT().Get(gomock.Any(), id).Return(Message{}, gorm.ErrRecordNotFound)
		mock.EXPECT().Get(gomock.Any(), id).Return(Message{}, errors.New("private synthetic text"))
		toolCall(h, "get_message", Lookup{id}, true)
		toolCall(h, "get_message", Lookup{id}, true)
		Expect(readError(errors.New("private source")).Error()).NotTo(ContainSubstring("private"))
	})
	It("rejects missing, shared or malformed keys and invalid callback settings", func(ctx SpecContext) {
		c := Config{DSN: "host=127.0.0.1 port=1 connect_timeout=1", ReadKey: readKey, IngestKey: ingestKey}
		for _, conf := range []Config{{}, {DSN: c.DSN, ReadKey: readKey, IngestKey: readKey},
			{DSN: c.DSN, ReadKey: readKey, IngestKey: ingestKey, Host: "*.example.org"}, c} {
			_, _, err := Open(ctx, conf)
			Expect(err).To(HaveOccurred())
		}
		Expect((Filter{From: new(time.Now()), Until: new(time.Time)}).valid()).To(BeFalse())
		w := httptest.NewRecorder()
		respond(w, nil, errors.New("private"))
		Expect(w.Code).To(Equal(503))
	})
	It("validates complete uploads before any writes", func() {
		for _, b := range []string{"null", "{}", "[]", "{} {}", "{", string([]byte{255}), `{"records":"{}","count":"0"}`, `{"messages":[],"records":""}`, `{"records":"{","count":"0"}`, `{"messages":[{}]}`, `{"messages":[],"count":"4"}`, `{"messages":[{"unseen":3}]}`} {
			_, err := parseBatch([]byte(b), window{})
			Expect(err).To(MatchError(errInvalid), "%s", b)
		}
		for _, item := range []Fields{{Body: "test"}, {Service: "invalid"}, {Direction: "invalid"}, {Body: "\x00"}, {SourceID: "a", Date: new(time.Time)}} {
			_, err := normalize(item)
			Expect(err).To(MatchError(errInvalid))
		}
		a, err := normalize(Fields{SourceID: "a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(a.Date).To(BeNil())
		s := &store{key: ingestKey}
		Expect(send(s.handler(readKey), "POST", ingestPath, ingestKey, strings.Repeat(" ", (8<<20)+1)).Code).To(Equal(413))
		w := httptest.NewRecorder()
		s.ingest(w, httptest.NewRequest("POST", ingestPath, nil))
		Expect(w.Code).To(Equal(415))
	})
})

func database(ctx context.Context) (*gorm.DB, string) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		Skip("requires a disposable PostgreSQL TEST_DATABASE_URL")
	}
	u, err := url.Parse(raw)
	Expect(err).NotTo(HaveOccurred())
	open := func(dsn string) *gorm.DB {
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
		Expect(err).NotTo(HaveOccurred())
		pool, err := db.DB()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		return db
	}
	admin := open(raw)
	schema := "messages_" + strings.ToLower(rand.Text())
	Expect(admin.Exec("CREATE SCHEMA " + schema).Error).To(Succeed())
	DeferCleanup(func() { Expect(admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error).To(Succeed()) })
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db := open(u.String())
	Expect(migrate(ctx, db)).To(Succeed())
	return db, u.String()
}

type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }
func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

var _ = Describe("PostgreSQL import", func() {
	var s *store
	var h http.Handler
	var dsn string
	BeforeEach(func(ctx SpecContext) {
		db, url := database(ctx)
		dsn = url
		s = &store{db: db, key: ingestKey, events: &events{db: db, binding: digest([]byte(readKey)), host: "events.example.org"}}
		h = s.handler(readKey)
	})

	It("enforces two independent credentials, no browser origins, and a silent bootstrap", func(ctx SpecContext) {
		Expect(send(h, "GET", "/healthz", "", "").Code).To(Equal(204))
		Expect(send(h, "GET", windowPath, readKey, "").Code).To(Equal(401))
		Expect(send(h, "POST", ingestPath, readKey, "{}").Code).To(Equal(401))
		Expect(send(h, "POST", "/mcp", ingestKey, "{}").Code).To(Equal(401))
		req := httptest.NewRequest("POST", "/mcp", nil)
		req.Header.Set("Origin", "https://app.example.org")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		Expect(w.Code).To(Equal(403))
		Expect(send(h, "POST", ingestPath, ingestKey, "{}").Code).To(Equal(400))
		var bounds window
		w = send(h, "GET", windowPath, ingestKey, "")
		Expect(json.Unmarshal(w.Body.Bytes(), &bounds)).To(Succeed())
		Expect(bounds.Until.Sub(bounds.From)).To(Equal(24 * time.Hour))
		body := encode(batch{Window: bounds.Token, Count: "0", Records: new("")})
		Expect(send(h, "POST", ingestPath, ingestKey, body).Code).To(Equal(200))
		next, err := s.window(ctx, bounds.Until.Add(72*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.From).To(BeTemporally("==", bounds.Until.Add(-2*time.Hour)))
		Expect(next.Until).To(BeTemporally("==", bounds.Until.Add(24*time.Hour)))
		for _, payload := range []string{encode(batch{Window: next.Token + "x", Messages: []Fields{}}), encode(batch{Window: next.Token, Messages: []Fields{{SourceID: "missing-date"}}}), encode(batch{Window: next.Token, Messages: []Fields{{Body: "future", Date: new(next.Until.Add(time.Hour))}}})} {
			Expect(send(h, "POST", ingestPath, ingestKey, payload).Code).To(Equal(400))
		}
		Expect(send(h, "POST", ingestPath, ingestKey, body).Body.String()).NotTo(ContainSubstring("body:"))
		unchanged, err := s.window(ctx, bounds.Until.Add(72*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(unchanged).To(Equal(next))
	})
	It("counts only exported text and advances across attachment-only windows", func(ctx SpecContext) {
		base := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
		scan := func(at time.Time) window {
			w, err := s.window(ctx, at)
			Expect(err).NotTo(HaveOccurred())
			return w
		}
		submit := func(w window, records []Fields, count string) receipt {
			chunks := []string{}
			for _, record := range records {
				chunks = append(chunks, encode(record))
			}
			raw := encode(batch{Window: w.Token, Records: new(strings.Join(chunks, "\n")), Count: count})
			response := send(h, "POST", ingestPath, ingestKey, raw)
			Expect(response.Code).To(Equal(200))
			var ack receipt
			Expect(json.Unmarshal(response.Body.Bytes(), &ack)).To(Succeed())
			return ack
		}
		w := scan(base)
		first := Fields{Date: new(base.Add(-time.Minute)), Body: "synthetic SMS before attachment"}
		media := Fields{Date: new(base.Add(-30 * time.Second)), Sender: "synthetic"}
		second := Fields{Date: &base, Body: "synthetic iMessage after attachment"}
		// A filtered upload containing two dictionaries must report two.
		text := []Fields{first, second}
		wrong := encode(batch{Window: w.Token, Count: "3", Records: new(encode(first) + "\n" + encode(second))})
		Expect(send(h, "POST", ingestPath, ingestKey, wrong).Code).To(Equal(400))
		Expect(scan(base)).To(Equal(w))
		res := submit(w, text, "2")
		Expect(res.Received).To(Equal(2))
		Expect(res.Inserted).To(Equal(2))
		// Legacy clients count every serialized item, including attachments. Validate all dates and
		// ignore only the row with neither a body nor a persistent identifier.
		overlap := scan(base.Add(30 * time.Minute))
		after := Fields{Date: &overlap.Until, Body: "later synthetic text"}
		mixed := []Fields{first, media, second, after}
		for i := 0; i < 2; i++ {
			upload := submit(overlap, mixed, "4")
			Expect(upload.Received).To(Equal(3))
			Expect(upload.Inserted).To(Equal(1))
		}
		next := scan(base.Add(time.Hour))
		Expect(next.From).To(BeTemporally("==", overlap.Until.Add(-2*time.Hour)))
		Expect(submit(next, mixed, "4").Inserted).To(BeZero())
		only := scan(base.Add(90 * time.Minute))
		Expect(submit(only, []Fields{media}, "1").Inserted).To(BeZero())
		empty := scan(base.Add(2 * time.Hour))
		Expect(empty.From).To(BeTemporally("==", only.Until.Add(-2*time.Hour)))
		Expect(submit(empty, nil, "0").Received).To(BeZero())
		gap := scan(base.Add(150 * time.Minute))
		Expect(gap.From).To(BeTemporally("==", empty.Until.Add(-2*time.Hour)))
		for _, item := range []Fields{{}, {Date: new(gap.Until.Add(time.Hour))}} {
			invalid := encode(batch{Window: gap.Token, Messages: []Fields{item}})
			Expect(send(h, "POST", ingestPath, ingestKey, invalid).Code).To(Equal(400))
		}
		Expect(scan(base.Add(150 * time.Minute))).To(Equal(gap))
		Expect(send(h, "POST", ingestPath, ingestKey, encode(batch{Window: gap.Token, Count: "0"})).Code).To(Equal(200))
		Expect(scan(base.Add(180 * time.Minute)).From).To(BeTemporally("==", gap.Until.Add(-2*time.Hour)))
		page, err := s.List(ctx, Filter{Limit: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Messages).To(HaveLen(3))
		Expect(page.Messages[2].Body).To(Equal(first.Body))
		Expect(page.Messages[1].Body).To(Equal(second.Body))
		Expect(page.Messages[0].Body).To(Equal(after.Body))
		// A stable source can identify an attachment even without text.
		archive := encode(batch{Messages: []Fields{{SourceID: "synthetic-attachment"}}})
		ack, err := s.save(ctx, []byte(archive), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.Inserted).To(Equal(1))
	})
	It("handles overlapping imports, Unicode, exact replay and concurrent requests", func(ctx SpecContext) {
		before := time.Now().UTC().Truncate(time.Second)
		a := Fields{Date: &before, ConversationID: "thread-a", Sender: "sender-a", Body: "Synthetic \"%_\\\n🍊", Service: "SMS", Direction: "incoming"}
		b := Fields{Date: &before, ConversationID: "thread-b", Body: "other"}
		raw := []byte(encode(batch{Messages: []Fields{a, b, a}}))
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Go(func() {
				defer GinkgoRecover()
				res, err := s.save(ctx, raw, "once")
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Inserted).To(Equal(2))
			})
		}
		wg.Wait()
		req := httptest.NewRequest("POST", ingestPath, strings.NewReader(`{"messages":[]}`))
		req.Header.Set("Idempotency-Key", "once")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ingest(w, req)
		Expect(w.Code).To(Equal(409))
		later := before.Add(time.Hour)
		records := encode(a) + "\n" + encode(b)
		res, err := s.save(ctx, []byte(encode(batch{Count: "2", Records: &records})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Inserted).To(BeZero())
		a1, _ := normalize(a)
		a.Date = new(before.In(time.FixedZone("synthetic", 8*3600)))
		a2, _ := normalize(a)
		Expect(a1.ID).To(Equal(a2.ID))
		field := Filter{Query: "%_", Sender: a.Sender, ConversationID: a.ConversationID, Direction: a.Direction, Service: a.Service, From: &before, Until: &later, Limit: 1}
		page, err := s.List(ctx, field)
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Messages).To(HaveLen(1))
		Expect(page.Messages[0].ID).To(Equal(a1.ID))
		Expect(page.Messages[0].Body).To(Equal(a.Body))
		Expect(page.Messages[0].Date.Equal(before)).To(BeTrue())
		Expect(toolCall(h, "list_messages", Filter{Limit: 1}, false)).To(ContainSubstring("next_offset"))
		Expect(toolCall(h, "search_messages", Filter{Query: "synTHEtic"}, false)).To(ContainSubstring(a1.ID))
		Expect(toolCall(h, "list_conversations", Filter{Limit: 1}, false)).To(ContainSubstring("next_offset"))
		Expect(toolCall(h, "get_message", Lookup{a1.ID}, false)).To(ContainSubstring("SMS"))
		Expect(toolCall(h, "list_messages", Filter{Offset: 1}, false)).To(ContainSubstring("unknown"))
		Expect(toolCall(h, "list_conversations", Filter{Sender: "absent"}, false)).To(ContainSubstring("[]"))
	})
	It("advertises tools and negotiates the Relay event extension across MCP versions", func(ctx SpecContext) {
		init := rpc(h, "initialize", `{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}`)
		Expect(string(init.Result)).To(ContainSubstring(`"events":{}`))
		Expect(string(rpc(h, "events/list", "{}").Result)).To(ContainSubstring(messageReceived))
		Expect(string(rpc(h, "tools/list", "{}").Result)).To(ContainSubstring("get_message"))
		Expect(send(h, "POST", "/mcp", readKey, "broken").Code).ToNot(Equal(200))
		Expect(send(h, "POST", "/mcp", readKey, strings.Repeat("x", 1<<20+1)).Code).To(Equal(400))
		Expect(send(h, "GET", "/mcp", readKey, "").Code).To(Equal(405))
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"events/list"}`))
		r.Header.Set("Authorization", "Bearer "+readKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		Expect(w.Code).To(Equal(415))
		r = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
		r.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		r.Header.Set("Mcp-Method", "server/discover")
		r.Header.Set("Authorization", "Bearer "+readKey)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		Expect(w.Body.String()).To(ContainSubstring(`"events":{}`))
		Expect(w.Body.String()).To(ContainSubstring(`"cacheScope":"private"`))
		worker, stop := context.WithCancel(ctx)
		handler, closePool, err := Open(worker, Config{DSN: dsn, ReadKey: readKey, IngestKey: ingestKey, Events: true})
		Expect(err).NotTo(HaveOccurred())
		defer closePool()
		defer stop()
		Expect(send(handler, "GET", windowPath, ingestKey, "").Code).To(Equal(200))
	})
})

var _ = Describe("event policy", func() {
	It("rejects unsafe callback targets and malformed subscriptions", func(ctx SpecContext) {
		e := events{host: "hook.example.org"}
		for _, raw := range []string{"http://hook.example.org/x", "https://127.0.0.1/x", "https://hook.example.org/redirect#frag", "https://user@hook.example.org/path", "https://another.example.org/x", "https://hook.example.org:456/x", "https://hook.example.org", "https://bad-.example.org/a", "https://a..org/a"} {
			Expect(e.allowedCallback(raw)).To(BeFalse())
		}
		Expect(e.allowedCallback("https://HOOK.example.org/x")).To(BeTrue())
		for _, raw := range []string{"{}",
			`{"name":"message.received","delivery":{"mode":"webhook","url":"https://hook.example.org/a","secret":"invalid"}}`,
			`{"name":"message.received","delivery":{"mode":"webhook","url":"https://hook.example.org/a"},"cursor":"x"}`,
			`{"name":"message.received","delivery":{"mode":"poll","url":"https://hook.example.org/a"}}`,
			`{"name":"message.received","arguments":{"x":1}}`} {
			_, code, _ := e.request(ctx, "events/subscribe", json.RawMessage(raw))
			Expect(code).To(Equal(-32602))
		}
	})
})
