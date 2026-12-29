package messages

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	"gorm.io/gorm/schema"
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
		toolCall(h, "list_calendars", struct{}{}, true)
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
			{DSN: c.DSN, ReadKey: readKey, IngestKey: ingestKey}, c} {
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
			wire, err := readBatch([]byte(b))
			if err == nil {
				_, err = wire.rows(window{})
			}
			Expect(errors.Is(err, errInvalid)).To(BeTrue(), "%s", b)
		}
		for _, item := range []Fields{{Body: "test"}, {Service: "invalid"}, {Direction: "invalid"}, {Body: "\x00"}, {SourceID: "a", Date: new(time.Time)}} {
			_, err := normalize(item)
			Expect(err).To(HaveOccurred())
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

func openSyntheticDB(dsn, prefix string) *gorm.DB {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard, NamingStrategy: schema.NamingStrategy{TablePrefix: prefix}})
	Expect(err).NotTo(HaveOccurred())
	pool, err := db.DB()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(pool.Close)
	return db
}

func database(ctx context.Context) (*gorm.DB, string, string) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		Skip("requires a disposable PostgreSQL TEST_DATABASE_URL")
	}
	prefixBytes := make([]byte, 8)
	_, err := rand.Read(prefixBytes)
	Expect(err).NotTo(HaveOccurred())
	prefix := "test_" + hex.EncodeToString(prefixBytes) + "_"
	db := openSyntheticDB(raw, prefix)
	Expect(migrate(ctx, db)).To(Succeed())
	DeferCleanup(func() {
		Expect(db.Migrator().DropTable(&Message{}, &page{}, &checkpoint{}, &receipt{}, &subscription{}, &delivery{}, &calendarCheckpoint{}, &calendarPollSchedule{})).To(Succeed())
	})
	return db, raw, prefix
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
		db, url, _ := database(ctx)
		dsn = url
		s = &store{db: db, key: ingestKey, events: &events{db: db, binding: digest([]byte(readKey))}}
		h = s.handler(readKey)
	})

	It("pins committed inserts across paging, empty scans and replays", func(ctx SpecContext) {
		latest := Filter{BatchID: "latest", Limit: 1}
		list := func(f Filter) Page {
			var result Page
			Expect(json.Unmarshal([]byte(toolCall(h, "list_messages", f, false)), &result)).To(Succeed())
			return result
		}
		Expect(list(latest).Messages).To(BeEmpty())
		upload := func(body string) receipt {
			var result receipt
			w := send(h, "POST", ingestPath, ingestKey, body)
			Expect(w.Code).To(Equal(200))
			Expect(json.Unmarshal(w.Body.Bytes(), &result)).To(Succeed())
			return result
		}
		first := encode(batch{Messages: []Fields{{SourceID: "original", Body: "old"}}})
		Expect(upload(first).BatchID).To(Equal(int64(1)))
		Expect(migrate(ctx, s.db)).To(Succeed())
		Expect(list(latest).BatchID).To(Equal("1"))
		existing := list(latest).Messages[0].ID
		bounds, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		part := encode(batch{Window: bounds.Token, End: "2", Total: "3", Messages: []Fields{
			{SourceID: "original", Body: "old"}, {SourceID: "extra", Body: "one"},
		}})
		tail := encode(batch{Window: bounds.Token, End: "3", Total: "3", Messages: []Fields{{SourceID: "last", Body: "two"}}})
		Expect(upload(part).BatchID).To(BeZero())
		Expect(upload(part).Pending).To(BeTrue())
		invalid := encode(batch{Window: bounds.Token, End: "3", Total: "3", Messages: []Fields{{SourceID: "broken", Date: new(bounds.Until.Add(time.Second))}}})
		Expect(send(h, "POST", ingestPath, ingestKey, invalid).Code).To(Equal(400))
		Expect(list(latest).BatchID).To(Equal("1"))
		ack := upload(tail)
		Expect(ack.Inserted).To(Equal(2))
		Expect(ack.BatchID).To(Equal(int64(2)))
		page := list(latest)
		Expect(page.BatchID).To(Equal("2"))
		Expect(page.Next).To(HaveValue(Equal(1)))
		Expect(page.Messages[0].ID).NotTo(Equal(existing))
		Expect(upload(encode(batch{Messages: []Fields{{SourceID: "original", Body: "old"}, {SourceID: "last", Body: "two"}}})).BatchID).To(Equal(int64(3)))
		Expect(upload(tail)).To(Equal(ack))
		Expect(list(latest).Messages).To(BeEmpty())
		Expect(list(latest).BatchID).To(Equal("3"))
		second := list(Filter{BatchID: page.BatchID, Offset: *page.Next})
		Expect(second.Messages).To(HaveLen(1))
		other := second.Messages[0].ID
		Expect(other).NotTo(Equal(page.Messages[0].ID))
		Expect(list(Filter{IDs: []string{other, existing, other}}).Messages).To(HaveLen(2))
		Expect(list(Filter{BatchID: "2", IDs: []string{other, existing}}).Messages).To(Equal(second.Messages))
		Expect(toolCall(h, "search_messages", Filter{BatchID: "2", Query: "one"}, false)).To(ContainSubstring("one"))
		for _, bad := range []Filter{{BatchID: "0"}, {BatchID: "-1"}, {BatchID: "new"}, {IDs: []string{"bad"}}, {IDs: make([]string, 101)}} {
			toolCall(h, "list_messages", bad, true)
		}
		toolCall(h, "list_messages", map[string]any{"ids": []string{}}, true)
		toolCall(h, "list_conversations", Filter{BatchID: "latest"}, true)
		Expect(list(Filter{BatchID: "2", IDs: []string{existing}}).Messages).To(BeEmpty())
		Expect(list(Filter{IDs: []string{"msg_" + strings.Repeat("f", 64)}}).Messages).To(BeEmpty())
		Expect(upload(encode(batch{Count: "0", Records: new("")})).BatchID).To(Equal(int64(4)))
		Expect(list(latest).BatchID).To(Equal("4"))
		Expect(list(latest).Messages).To(BeEmpty())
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
		Expect(bounds.From.Unix()).To(BeZero())
		body := encode(batch{Window: bounds.Token, Count: "0", Records: new("")})
		Expect(send(h, "POST", ingestPath, ingestKey, body).Code).To(Equal(200))
		next, err := s.window(ctx, bounds.Until.Add(72*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.From).To(BeTemporally("==", bounds.From))
		Expect(next.Until).To(BeTemporally("==", bounds.Until.Add(72*time.Hour)))
		for _, payload := range []string{encode(batch{Window: next.Token + "x", Messages: []Fields{}}), encode(batch{Window: next.Token, Messages: []Fields{{Body: "future", Date: new(next.Until.Add(time.Hour))}}})} {
			Expect(send(h, "POST", ingestPath, ingestKey, payload).Code).To(Equal(400))
		}
		Expect(send(h, "POST", ingestPath, ingestKey, body).Body.String()).NotTo(ContainSubstring("body:"))
		unchanged, err := s.window(ctx, bounds.Until.Add(72*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(unchanged).To(Equal(next))
	})
	It("keeps the last dated message across empty and unidentifiable scans", func(ctx SpecContext) {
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
		// A bare date has no usable identity. It still contributes to the wire count.
		overlap := scan(base.Add(30 * time.Minute))
		after := Fields{Date: &overlap.Until, Body: "later synthetic text"}
		media.Date = second.Date
		media.Sender = ""
		mixed := []Fields{media, second, after}
		for i := 0; i < 2; i++ {
			upload := submit(overlap, mixed, "3")
			Expect(upload.Received).To(Equal(2))
			Expect(upload.Inserted).To(Equal(1))
		}
		next := scan(base.Add(time.Hour))
		Expect(next.From).To(BeTemporally("==", overlap.Until))
		Expect(submit(next, []Fields{after}, "1").Inserted).To(BeZero())
		only := scan(base.Add(90 * time.Minute))
		media.Date = after.Date
		Expect(submit(only, []Fields{media}, "1").Inserted).To(BeZero())
		empty := scan(base.Add(2 * time.Hour))
		Expect(empty.From).To(BeTemporally("==", overlap.Until))
		Expect(submit(empty, nil, "0").Received).To(BeZero())
		gap := scan(base.Add(150 * time.Minute))
		Expect(gap.From).To(BeTemporally("==", overlap.Until))
		for _, item := range []Fields{{Date: new(gap.Until.Add(time.Hour))}} {
			invalid := encode(batch{Window: gap.Token, Messages: []Fields{item}})
			Expect(send(h, "POST", ingestPath, ingestKey, invalid).Code).To(Equal(400))
		}
		Expect(scan(base.Add(150 * time.Minute))).To(Equal(gap))
		Expect(send(h, "POST", ingestPath, ingestKey, encode(batch{Window: gap.Token, Count: "0"})).Code).To(Equal(200))
		Expect(scan(base.Add(180 * time.Minute)).From).To(BeTemporally("==", overlap.Until))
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
	It("resolves numeric service handles without a raw thread ID or a sender", func() {
		for _, handle := range []string{"101", "000000000001", "001234567890123", "0000012345678901", "00000000000000000001"} {
			fields := Fields{Body: "fixture", Date: new(time.Now()), Properties: map[string]any{
				"conversationURL": "sms://open?groupid=" + handle,
				"conversation":    map[string]any{"conversationGUID": "", "displayName": handle},
			}}
			msg, err := normalize(fields)
			Expect(err).NotTo(HaveOccurred())
			Expect(msg.ConversationID).To(Equal(directID(handle)))
			Expect(msg.directPeer()).To(Equal(handle))
			Expect(msg.Sender).To(BeEmpty())
		}
		group := Message{Fields: Fields{ConversationID: "group_fixture", Properties: map[string]any{"conversationURL": "sms://open?groupid=101"}}}
		Expect(group.directPeer()).To(BeEmpty())
		group.ConversationID = directID("202")
		Expect(group.directPeer()).To(BeEmpty())
	})
	It("reads a direct SMS peer without assuming an author, service, or direction", func(ctx SpecContext) {
		w, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		// Long numeric service handles must remain exact, including leading zeros.
		const peer = "00000000000000000001"
		props := map[string]any{
			"conversationURL": "sms://open?groupid=" + peer,
			"conversation":    map[string]any{"conversationGUID": "", "displayName": "fixture"},
			"author":          map[string]any{"display": "fixture", "phones": "000\n111"},
			"GUID":            "", "service": "", "isRead": "否",
		}
		var lines []string
		for i := 1; i <= 2; i++ {
			props["messageURL"] = fmt.Sprintf("sms://open?message-guid=00000000-0000-4000-8000-%012d", i)
			record := map[string]any{"date": w.Until, "body": "fixture", "properties": props}
			if i == 1 {
				record["properties"] = encode(props)
				record["conversation_id"] = ""
				record["sender"] = ""
			}
			lines = append(lines, encode(record))
		}
		records := strings.Join(lines, "\n")
		ack, err := s.save(ctx, []byte(encode(batch{Window: w.Token, Count: "2", Records: &records})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.Inserted).To(Equal(2))
		filter := Filter{Peer: peer, Limit: 5}
		Expect(filter.valid()).To(BeTrue())
		chats, err := s.Conversations(ctx, filter)
		Expect(err).NotTo(HaveOccurred())
		Expect(chats.Conversations).To(HaveLen(1))
		chat := chats.Conversations[0]
		Expect(chat.Peer).To(Equal(peer))
		Expect(chat.ConversationID).To(HavePrefix("direct_"))
		Expect(chat.Count).To(Equal(int64(2)))
		page, err := s.List(ctx, filter)
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Messages).To(HaveLen(2))
		for _, msg := range page.Messages {
			Expect(msg.Sender).To(BeEmpty())
			Expect(msg.Direction).To(Equal("unknown"))
			Expect(msg.Service).To(Equal("unknown"))
			Expect(msg.Peer).To(Equal(peer))
			Expect(msg.ConversationID).To(Equal(chat.ConversationID))
			Expect(msg.SourceID).NotTo(BeEmpty())
		}
		stored, err := s.Get(ctx, page.Messages[0].ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.Peer).To(Equal(peer))
		Expect(toolCall(h, "list_conversations", filter, false)).To(ContainSubstring(peer))
		toolCall(h, "list_messages", Filter{Peer: "101,202"}, true)
		filter.Peer = "00000000000000000002"
		subset, err := s.List(ctx, filter)
		Expect(err).NotTo(HaveOccurred())
		Expect(subset.Messages).To(BeEmpty())
	})
	It("accepts SMS without an author and emits only safe diagnostics", func(ctx SpecContext) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(previous)
		Expect(send(h, "GET", "/healthz", "", "").Code).To(Equal(204))
		Expect(logs.Len()).To(BeZero())
		var w window
		Expect(json.Unmarshal(send(h, "GET", "/v1/messages/window", ingestKey, "").Body.Bytes(), &w)).To(Succeed())
		sms := Fields{Service: "SMS", Body: "synthetic-private", Date: &w.Until}
		body := encode(batch{Window: w.Token, Messages: []Fields{sms}})
		for _, data := range []string{body, body + " "} {
			Expect(send(h, "POST", ingestPath, ingestKey, data).Code).To(Equal(200))
		}
		var stored Message
		Expect(s.db.First(&stored).Error).To(Succeed())
		Expect(stored.Sender).To(BeEmpty())
		Expect(stored.Direction).To(Equal("unknown"))
		Expect(stored.Body).To(Equal(sms.Body))
		for _, data := range []string{`{"count":2,"records":"{}"}`, `{"records":"bad"}`, `{"messages":[{"date":"synthetic-private"}]}`, `{"messages":[],"end":"1"}`, `{"count":{},"records":"{}"}`, `{"messages":[{"body":"x"}]}`} {
			Expect(send(h, "POST", ingestPath, ingestKey, data).Code).To(Equal(400))
		}
		_, err := s.save(ctx, []byte(body), strings.Repeat("x", 129))
		Expect(err).To(HaveOccurred())
		Expect(logs.String()).To(ContainSubstring("duplicates=1"))
		Expect(logs.String()).To(ContainSubstring("date_format"))
		for _, secret := range []string{sms.Body, ingestKey, readKey, w.Token, stored.ID} {
			Expect(logs.String()).NotTo(ContainSubstring(secret))
		}
	})
	It("ignores null and future archive dates and preserves the exact greatest valid instant", func(ctx SpecContext) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		old := now.Add(-500*24*time.Hour + 123*time.Microsecond)
		_, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{{SourceID: "undated"}, {Date: new(now.Add(time.Hour)), Body: "clock skew"}, {Date: &old, Body: "archive"}}})), "")
		Expect(err).NotTo(HaveOccurred())
		w, err := s.window(ctx, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.From).To(Equal(old))
		prior := fmt.Sprintf("%d.%d", old.Unix(), now.Unix())
		legacy, err := s.bounds(prior + "." + s.sign(prior))
		Expect(err).NotTo(HaveOccurred())
		Expect(legacy.From).To(Equal(old.Truncate(time.Second)))
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = s.window(canceled, now)
		Expect(err).To(HaveOccurred())
	})
	It("keeps a thread across title and membership changes when Messages supplies a group URL", func() {
		props := map[string]any{"conversationURL": "sms://open?groupid=chat123&body=fixture", "conversation": map[string]any{"conversationName": "test"}}
		key := conversationKey(props)
		Expect(key).To(HavePrefix("group_"))
		props["conversationURL"] = "sms://open?groupid=chat%31%32%33"
		props["conversation"] = map[string]any{"displayName": "renamed"}
		props["recipients"] = []any{map[string]any{"display": "changed"}}
		Expect(conversationKey(props)).To(Equal(key))
		props["conversationURL"] = "sms://open?groupid=chat987"
		Expect(conversationKey(props)).NotTo(Equal(key))
	})
	It("upgrades old message-only projections without replaying a received event", func(ctx SpecContext) {
		fields := Fields{Date: new(time.Now().UTC().Truncate(time.Microsecond)), Body: "synthetic", Sender: "fixture"}
		prior, err := normalize(fields)
		Expect(err).NotTo(HaveOccurred())
		const guid = "00000000-0000-4000-8000-000000000041"
		prior.Properties = map[string]any{"conversationURL": "sms://open?message-guid=" + guid}
		Expect(s.db.Create(&prior).Error).To(Succeed())
		Expect(s.db.Model(&checkpoint{ID: 1}).Update("grouping_version", 1).Error).To(Succeed())
		Expect(migrate(ctx, s.db)).To(Succeed())
		stored, err := s.Get(ctx, prior.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.SourceID).To(Equal(guid))
		Expect(stored.ConversationID).To(BeEmpty())
		fields.Properties = map[string]any{"messageURL": "sms://open?message-guid=" + guid}
		replay, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{fields}})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(replay.Inserted).To(BeZero())
	})
	It("uses message links strictly for source identity across direct and group imports", func(ctx SpecContext) {
		const first = "00000000-0000-4000-8000-00000000000A"
		const second = "00000000-0000-4000-8000-00000000000B"
		const prefix = "sms://open?message-guid="
		props := map[string]any{"GUID": "", "messageURL": prefix + strings.ToLower(first), "conversationURL": "sms://open?address=101"}
		row, err := normalize(Fields{Properties: props})
		Expect(err).NotTo(HaveOccurred())
		Expect(row.SourceID).To(Equal(first))
		Expect(row.ConversationID).To(HavePrefix("direct_"))
		props["messageURL"] = prefix + second
		next, err := normalize(Fields{Properties: props})
		Expect(err).NotTo(HaveOccurred())
		Expect(next.ConversationID).To(Equal(row.ConversationID))
		Expect(next.ID).NotTo(Equal(row.ID))
		props["GUID"] = "native"
		explicit, err := normalize(Fields{SourceID: "explicit", ConversationID: "chosen", Properties: props})
		Expect(err).NotTo(HaveOccurred())
		Expect(explicit.SourceID).To(Equal("explicit"))
		Expect(explicit.ConversationID).To(Equal("chosen"))
		native, err := normalize(Fields{Properties: props})
		Expect(err).NotTo(HaveOccurred())
		Expect(native.SourceID).To(Equal("native"))
		Expect(conversationKey(map[string]any{"conversationURL": prefix + first})).To(BeEmpty())
		Expect(projectedGUID(map[string]any{"conversationURL": prefix + first})).To(Equal(first))
		for _, bad := range []string{prefix + "bad", prefix + first + "&message-guid=" + second, "https://example.invalid/?message-guid=" + first, prefix + first + "#fragment", "sms://open?groupid=" + first} {
			Expect(projectedGUID(map[string]any{"messageURL": bad})).To(BeEmpty())
		}
		_, err = normalize(Fields{Body: prefix + first, Properties: map[string]any{"links": []any{map[string]any{"url": prefix + first}}}})
		Expect(err).To(MatchError(errIdentity))
		f := Fields{Properties: map[string]any{"messageURL": prefix + first, "conversationURL": "sms://open?groupid=chat123"}}
		saved, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{f}})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(saved.Inserted).To(Equal(1))
		f.Body = "synthetic variation"
		f.Properties["messageURL"] = prefix + strings.ToLower(first)
		retry, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{f}})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(retry.Inserted).To(BeZero())
	})
	It("recognizes a single SMS or iMessage handle without selecting a group member", func() {
		key := func(raw string) string { return conversationFromURL(raw).id }
		direct := key("sms://open?address=+12025550101")
		Expect(direct).To(HavePrefix("direct_"))
		Expect(direct).NotTo(ContainSubstring("12025550101"))
		Expect(key("sms://open?addresses=%2B1(202)555-0101")).To(Equal(direct))
		Expect(key("sms://open?groupid=+12025550101")).To(Equal(direct))
		Expect(key("sms://open?address=12025550101")).NotTo(Equal(direct))
		mail := key("sms://open?addresses=fixture%2Btag%40example.invalid")
		Expect(mail).To(HavePrefix("direct_"))
		Expect(key("sms://open?groupid=fixture+tag@EXAMPLE.INVALID")).To(Equal(mail))
		Expect(key("sms://open?address=fixture@example.invalid")).NotTo(Equal(mail))
		Expect(key("sms://open?groupid=101&addresses=101,202")).To(HavePrefix("group_"))
		Expect(key("sms://open?addresses=101,202&groupid=chat123")).To(HavePrefix("group_"))
		for _, bad := range []string{"", "https://example.invalid/?groupid=x", "sms://open?groupid=", "sms://open?groupid=x&groupid=y", "sms://open?groupid=%xx", "sms://open?addresses=fixture", "sms://open?addresses=101%2C202", "sms://open?address=101&addresses=202", "sms://open?address=101&address=202", "sms://open?addresses=a@b@c.example", "sms://open?address=+", "sms://open?addresses=101%3B202"} {
			Expect(key(bad)).To(BeEmpty())
		}
		for _, service := range []string{"SMS", "iMessage"} {
			props := map[string]any{"conversationURL": "sms://open?address=+12025550101", "service": service}
			incoming, err := normalize(Fields{SourceID: "incoming", Direction: "incoming", Properties: props})
			Expect(err).NotTo(HaveOccurred())
			outgoing, err := normalize(Fields{SourceID: "outgoing", Direction: "outgoing", Properties: props})
			Expect(err).NotTo(HaveOccurred())
			Expect(incoming.ConversationID).To(Equal(direct))
			Expect(outgoing.ConversationID).To(Equal(direct))
			Expect(outgoing.Service).To(Equal(service))
		}
	})
	It("preserves message IDs and duplicate detection when upgrading single-handle URL keys", func(ctx SpecContext) {
		raw := "sms://open?groupid=%2B12025550101"
		thread := conversationFromURL(raw)
		key, prior := thread.id, thread.prior
		Expect(prior).To(HavePrefix("group_"))
		f := Fields{ConversationID: prior, Properties: map[string]any{"conversationURL": raw}, Body: "fixture", Date: new(time.Now().UTC().Truncate(time.Microsecond))}
		old, err := normalize(f)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.db.Create(&old).Error).To(Succeed())
		Expect(s.db.Model(&checkpoint{ID: 1}).Update("grouping_version", 1).Error).To(Succeed())
		Expect(migrate(ctx, s.db)).To(Succeed())
		stored, err := s.Get(ctx, old.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.ConversationID).To(Equal(key))
		f.ConversationID = ""
		f.Properties["conversationURL"] = "sms://open?address=+12025550101"
		ack, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{f}})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.Inserted).To(BeZero())
	})
	It("upgrades old grouping keys without changing an exposed message ID or replaying an insert", func(ctx SpecContext) {
		props := map[string]any{"conversation": map[string]any{"conversationName": "first"}, "recipients": []any{map[string]any{"phones": "101\n202"}}}
		f := Fields{Date: new(time.Now().UTC().Truncate(time.Microsecond)), Body: "synthetic", ConversationID: participantKey(props, true), Properties: props}
		original, err := normalize(f)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.db.Create(&original).Error).To(Succeed())
		Expect(s.db.Model(&checkpoint{ID: 1}).Update("grouping_version", 0).Error).To(Succeed())
		Expect(migrate(ctx, s.db)).To(Succeed())
		Expect(migrate(ctx, s.db)).To(Succeed())
		stored, err := s.Get(ctx, original.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.ConversationID).NotTo(Equal(f.ConversationID))
		f.ConversationID = ""
		props["conversation"] = map[string]any{"conversationName": "second"}
		props["recipients"] = []any{map[string]any{"phones": "202\n101"}}
		replay, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{f}})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(replay.Inserted).To(BeZero())
		f.Body = "next"
		observed, err := s.save(ctx, []byte(encode(batch{Messages: []Fields{f}})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(observed.Inserted).To(Equal(1))
		page, err := s.List(ctx, Filter{ConversationID: stored.ConversationID, Limit: 5})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Messages).To(HaveLen(2))
	})
	It("groups synthetic direct and group chats with empty GUIDs using the original message time", func(ctx SpecContext) {
		w, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		stamp := "2023-03-04T08:11:12+08:00"
		row := func(name, display, people, body string) string {
			props := map[string]any{
				"conversation": map[string]string{"conversationGUID": "", "conversationName": name, "displayName": display, "dateLastActive": "2024-04-01T00:00:00Z"},
				"recipients":   people,
			}
			return encode(map[string]any{"date": stamp, "conversation_id": "", "properties": encode(props), "body": body})
		}
		single := `{"display":"Fixture","phones":"000-00","emails":""}`
		other := `{"display":"Other"}`
		lines := strings.Join([]string{
			row("", "Fixture", single, "one"),
			row("Team", "Team", single+"\n"+other, "two"),
			row("Renamed", "Renamed", other+"\n"+single, "three"),
			row("Team", "Team", other, "four"),
		}, "\n")
		result, err := s.save(ctx, []byte(encode(batch{Window: w.Token, Records: &lines, Count: "4"})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Inserted).To(Equal(4))
		Expect(result.MissingDate).To(BeZero())
		chats, err := s.Conversations(ctx, Filter{Limit: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(chats.Conversations).To(HaveLen(3))
		var counts []int64
		for _, chat := range chats.Conversations {
			Expect(chat.ConversationID).To(HavePrefix("local_"))
			counts = append(counts, chat.Count)
		}
		Expect(counts).To(ConsistOf(int64(1), int64(2), int64(1)))
		next, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(next.From).To(Equal(time.Date(2023, 3, 4, 0, 11, 12, 0, time.UTC)))
		Expect(conversationKey(nil)).To(BeEmpty())
		Expect(conversationKey(map[string]any{"conversation": map[string]any{"conversationGUID": "native", "displayName": "fixture"}})).To(Equal("native"))
	})
	It("deduplicates matching verbose and sparse phone records and retains textless media", func(ctx SpecContext) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		w, err := s.window(ctx, now)
		Expect(err).NotTo(HaveOccurred())
		files := encode(map[string]any{"name": "synthetic.heic", "size": 0})
		old := encode(map[string]any{"body": "", "sender": "fixture", "date": now, "conversation_id": "", "properties": encode(map[string]any{"isRead": "否", "GUID": "", "attachments": files, "links": "", "referencedMessage": map[string]any{"body": "", "date": ""}})})
		sparse := encode(map[string]any{"sender": "fixture", "date": now, "properties": map[string]any{"isRead": "否", "attachments": files}})
		undated := encode(map[string]any{"body": "synthetic", "sender": "fixture", "properties": map[string]any{"isRead": false}})
		lines := strings.Join([]string{sparse, old, undated}, "\n")
		ack, err := s.save(ctx, []byte(encode(batch{Window: w.Token, Count: "3", End: "3", Total: "3", Records: &lines})), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.Parsed).To(Equal(3))
		Expect(ack.Inserted).To(Equal(2))
		Expect(ack.MissingDate).To(Equal(1))
		Expect(ack.MissingBody).To(Equal(2))
		var media Message
		Expect(s.db.Where("date = ?", now).First(&media).Error).To(Succeed())
		Expect(media.Properties["isRead"]).To(BeFalse())
		Expect(media.Properties["attachments"]).To(HaveLen(1))
		Expect(media.Properties).NotTo(HaveKey("referencedMessage"))
	})
	It("imports localized Shortcut flags alongside an empty date and JSON-line recipients", func(ctx SpecContext) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		w, err := s.window(ctx, now)
		Expect(err).NotTo(HaveOccurred())
		recipients := []string{}
		for i := 1; i <= 4; i++ {
			recipients = append(recipients, encode(map[string]string{"display": fmt.Sprintf("fixture-%d", i), "phones": "", "emails": ""}))
		}
		props := map[string]any{
			"isRead": "是", "conversationIsRead": "是", "GUID": "",
			"attachments": "", "customAttachments": "", "audioMessage": "",
			"author":            map[string]any{"display": "fixture", "phones": "", "emails": ""},
			"conversation":      map[string]any{"conversationGUID": "", "displayName": "synthetic"},
			"referencedMessage": map[string]any{"date": "", "body": ""},
			"recipients":        strings.Join(recipients, "\n"),
		}
		first := encode(map[string]any{"body": "synthetic undated", "date": "", "sender": "fixture", "conversation_id": "", "properties": encode(props)})
		props["isRead"] = "否"
		props["conversationIsRead"] = "否"
		second := encode(map[string]any{"body": "synthetic dated", "date": now, "properties": encode(props)})
		records := first + "\n" + second
		response := send(h, "POST", ingestPath, ingestKey, encode(batch{Window: w.Token, Count: "2", End: "2", Total: "2", Records: &records}))
		Expect(response.Code).To(Equal(200), response.Body.String())
		var ack receipt
		Expect(json.Unmarshal(response.Body.Bytes(), &ack)).To(Succeed())
		Expect(ack.Inserted).To(Equal(2))
		Expect(ack.MissingDate).To(Equal(1))
		var rows []Message
		Expect(s.db.Find(&rows).Error).To(Succeed())
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			Expect(row.Properties["isRead"]).To(Equal(row.Date == nil))
			Expect(row.Properties["conversationIsRead"]).To(Equal(row.Date == nil))
			Expect(row.Properties["recipients"]).To(HaveLen(4))
		}
		props["conversationIsRead"] = "unrecognized-private-value"
		bad := encode(map[string]any{"source_id": "fixture", "properties": encode(props)})
		lines := first + "\n" + bad
		rejected := send(h, "POST", ingestPath, ingestKey, encode(batch{Window: w.Token, Count: "2", Records: &lines}))
		Expect(rejected.Code).To(Equal(400))
		Expect(rejected.Body.String()).To(ContainSubstring("properties.conversationIsRead item=2"))
		Expect(rejected.Body.String()).NotTo(ContainSubstring("unrecognized-private-value"))

	})
	It("accepts absent, null and empty Shortcut properties", func(ctx SpecContext) {
		w, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		for i, variant := range []string{"", `,"properties":null`, `,"properties":"null"`, `,"properties":""`, `,"properties":{}`, `,"properties":"{}"`} {
			record := fmt.Sprintf(`{"source_id":"fixture-%d"%s}`, i, variant)
			ack, err := s.save(ctx, []byte(encode(batch{Window: w.Token, Count: "1", Records: &record})), "")
			Expect(err).NotTo(HaveOccurred())
			Expect(ack.Inserted).To(Equal(1))
		}
	})
	It("distinguishes simultaneous media from the same peer across repeated scans", func(ctx SpecContext) {
		now := time.Now().UTC()
		for i, expected := range []int{6, 0} {
			w, err := s.window(ctx, now.Add(time.Duration(i)*time.Hour))
			Expect(err).NotTo(HaveOccurred())
			records := []string{}
			for _, peer := range []string{"sender", "conversation_id"} {
				for _, props := range []map[string]any{
					{"attachments": []any{map[string]any{"name": "fixture.png"}}},
					{"customAttachments": []any{map[string]any{"description": "fixture sticker"}}},
					{}, {},
				} {
					props["isRead"] = i == 1
					record := map[string]any{"date": now.Truncate(time.Second), "body": "", "properties": encode(props)}
					record[peer] = "synthetic"
					records = append(records, encode(record))
				}
			}
			lines := strings.Join(records, "\n")
			ack, err := s.save(ctx, []byte(encode(batch{Window: w.Token, Count: "8", Records: &lines})), "")
			Expect(err).NotTo(HaveOccurred())
			Expect(ack.Received).To(Equal(8))
			Expect(ack.Inserted).To(Equal(expected))
		}
	})
	It("round trips bounded synthetic entity properties through JSONB and MCP", func(ctx SpecContext) {
		w, err := s.window(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		props := map[string]any{"GUID": "synthetic-guid", "service": "sms", "messageType": "sticker", "isRead": "false", "attachments": `{"name":"sample.png","size":24}`, "reaction": "emoji", "referencedGUID": "synthetic-parent", "recipients": []any{map[string]any{"person": "synthetic"}}, "future": map[string]any{"value": 12, "flag": true}}
		post := func(value any) *httptest.ResponseRecorder {
			record := encode(map[string]any{"body": "", "date": "", "properties": value})
			return send(h, "POST", ingestPath, ingestKey, encode(batch{Window: w.Token, Count: "1", Records: &record}))
		}
		Expect(post(encode(props)).Code).To(Equal(200))
		Expect(post(map[string]any{"GUID": "synthetic-guid", "isRead": "true", "conversationIsRead": "0", "author": map[string]any{"display": "sample"}, "customAttachments": `{"description":"sample sticker"}`}).Code).To(Equal(200))
		Expect(post(props).Body.String()).To(ContainSubstring(`"inserted":0`))
		var row Message
		Expect(s.db.First(&row).Error).To(Succeed())
		Expect(row.SourceID).To(Equal("synthetic-guid"))
		Expect(row.Service).To(Equal("SMS"))
		Expect(row.Properties["isRead"]).To(Equal(false))
		Expect(row.Properties["attachments"]).To(HaveLen(1))
		Expect(toolCall(h, "get_message", Lookup{row.ID}, false)).To(ContainSubstring("sample.png"))
		Expect(toolCall(h, "list_messages", Filter{}, false)).To(ContainSubstring("synthetic-parent"))
		Expect(post(map[string]any{"GUID": "synthetic-search", "subject": "synthetic"}).Code).To(Equal(200))
		search := encode(map[string]any{"body": "synthetic find", "source_id": "queryable", "properties": map[string]any{"reaction": "fixture-reaction"}})
		Expect(send(h, "POST", ingestPath, ingestKey, encode(batch{Window: w.Token, Count: "1", Records: &search})).Code).To(Equal(200))
		Expect(toolCall(h, "search_messages", Filter{Query: "synthetic find"}, false)).To(ContainSubstring("fixture-reaction"))
		media := map[string]any{"date": w.Until, "properties": map[string]any{"attachments": []any{map[string]any{"name": "test.png", "size": 14}}}}
		Expect(send(h, "POST", ingestPath, ingestKey, encode(map[string]any{"window": w.Token, "messages": []any{media}})).Code).To(Equal(200))
		for _, service := range []string{"MMS", "RCS", "iMessage", "future"} {
			extra := map[string]any{"service": service, "GUID": service, "conversation": map[string]any{"conversationGUID": "synthetic"}, "isRead": "1", "conversationIsRead": true, "recipients": "", "customAttachments": "{}\n{}"}
			Expect(post(extra).Code).To(Equal(200))
		}
		for _, bad := range []any{map[string]any{"conversation": false}, map[string]any{"props": strings.Repeat("a", 8193)}, "{", []any{}, map[string]any{"attachments": "not-json"}, map[string]any{"GUID": true}, map[string]any{"body": strings.Repeat("x", 8193)}, map[string]any{"links": true}, map[string]any{"isRead": []int{}}, map[string]any{"bad": make([]int, 129)}, map[string]any{"bad": strings.Repeat("x", 65537)}, map[string]any{"bad": "data:image/png;base64,AAAA"}, map[string]any{"": "null"}} {
			Expect(post(bad).Code).To(Equal(400))
		}
	})
	It("keeps nullable synthetic text, sticker and image metadata without fabricating dates", func(ctx SpecContext) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		w, err := s.window(ctx, now)
		Expect(err).NotTo(HaveOccurred())
		var items []string
		for _, name := range []string{"sender", "conversation_id", "date", "body"} {
			for i, value := range []any{nil, "", nil} {
				f := map[string]any{"sender": "synthetic", "conversation_id": "group", "date": now.Add(-time.Duration(len(items)) * time.Second), "body": fmt.Sprintf("fixture-%d", len(items))}
				if i == 0 {
					delete(f, name)
				} else {
					f[name] = value
				}
				items = append(items, encode(f))
			}
		}
		items = append(items, `{"source_id":"sticker","body":"","date":null,"conversation_id":"group"}`, `{"date":"","body":"synthetic","sender":"example"}`, `{}`, `{"body":"","date":"","sender":"","conversation_id":""}`, `{"body":null,"date":null,"sender":null,"conversation_id":null}`, `{"sender":"alone"}`)
		payload := encode(map[string]any{"window": w.Token, "count": len(items), "records": strings.Join(items, "\n")})
		ack, err := s.save(ctx, []byte(payload), "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ack.Parsed).To(Equal(18))
		Expect(ack.Ignored).To(Equal(4))
		Expect(ack.Inserted).To(Equal(14))
		Expect(ack.MissingDate).To(Equal(5))
		Expect(ack.MissingBody).To(Equal(4))
		next, err := s.window(ctx, now.Add(360*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.From).To(Equal(now))
		var unknown []Message
		Expect(s.db.Where("date IS NULL").Find(&unknown).Error).To(Succeed())
		Expect(unknown).To(HaveLen(5))
		for _, bad := range []string{`{"date":"sensitive"}`, `{"body":true}`, `{"sender":{}}`, `{"conversation_id":[]}`, `{"sensitive":true}`, `{"service":"sensitive"}`, `null`, `{"body":"\u0000"}`, `{"direction":"sensitive"}`} {
			raw := encode(batch{Window: w.Token, Count: "2", Records: new(items[0] + "\n" + bad)})
			response := send(h, "POST", ingestPath, ingestKey, raw)
			Expect(response.Code).To(Equal(400))
			Expect(response.Body.String()).To(ContainSubstring("item=2"))
			Expect(response.Body.String()).NotTo(ContainSubstring("sensitive"))
		}
	})
	It("commits only complete ordered scans beyond both request limits", func(ctx SpecContext) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		w, err := s.window(ctx, now)
		Expect(err).NotTo(HaveOccurred())
		old := now.Add(-2400 * time.Hour)
		rows := make([]Fields, maxRows)
		for i := range rows {
			rows[i] = Fields{Date: &old, SourceID: fmt.Sprint(i), Body: strings.Repeat("x", 4200)}
		}
		post := func(items []Fields, end, total string) *httptest.ResponseRecorder {
			return send(h, "POST", ingestPath, ingestKey, encode(batch{Window: w.Token, Messages: items, End: end, Total: total}))
		}
		Expect(post(rows, "2000", "2001").Code).To(Equal(413))
		Expect(post(make([]Fields, maxRows+1), "", "").Code).To(Equal(400))
		tail := []Fields{{Date: &old, Body: "boundary"}}
		Expect(post(tail, "2001", "2001").Body.String()).To(ContainSubstring("page_sequence"))
		Expect(post(tail, "x", "1").Code).To(Equal(400))
		first := post(rows[:1000], "1000", "2001")
		Expect(first.Body.String()).To(ContainSubstring("pending"))
		Expect(post(rows[:1000], "1000", "2001").Body.String()).To(Equal(first.Body.String()))
		Expect(post(tail, "2001", "2001").Code).To(Equal(400))
		Expect(post(tail, "1001", "2002").Code).To(Equal(400))
		Expect(post(rows[1000:], "2000", "2001").Code).To(Equal(200))
		current, err := s.window(ctx, now)
		Expect(err).NotTo(HaveOccurred())
		Expect(current).To(Equal(w))
		Expect(post([]Fields{{Date: new(now.Add(time.Minute)), Body: "future"}}, "2001", "2001").Code).To(Equal(400))
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Go(func() {
				defer GinkgoRecover()
				final := post(tail, "2001", "2001")
				Expect(final.Body.String()).To(ContainSubstring(`"inserted":2001`))
			})
		}
		wg.Wait()
		next, err := s.window(ctx, now.Add(70*24*time.Hour))
		Expect(err).NotTo(HaveOccurred())
		Expect(next.From).To(Equal(old))
		Expect(next.Until).To(Equal(now.Add(70 * 24 * time.Hour)))
		ack, err := s.save(ctx, []byte(encode(batch{Window: next.Token, Messages: []Fields{tail[0], {Date: &old, Body: "same tick"}}})), "")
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
				Expect(res.BatchID).To(Equal(int64(1)))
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
		Expect(res.BatchID).To(Equal(int64(2)))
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
		Expect(toolCall(h, "list_messages", Filter{Offset: 1}, false)).To(Or(ContainSubstring(a1.ID), ContainSubstring("thread-b")))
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
		e := events{}
		for _, raw := range []string{"http://hook.example.org/x", "https://127.0.0.1/x", "https://hook.example.org/redirect#frag", "https://user@hook.example.org/path", "https://hook.example.org:456/x", "https://hook.example.org", "https://bad-.example.org/a", "https://a..org/a"} {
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
