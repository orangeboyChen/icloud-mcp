package calendar

import (
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestCalendar(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Calendar")
}

const member = "/users/cal/sample.ics"
const original = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nUID:synthetic\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;VALUE=DATE:20260401\r\nDTEND;VALUE=DATE:20260402\r\nSUMMARY:Sample\r\nX-EXAMPLE:retain\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func wrapped(w http.ResponseWriter, href, props string) {
	w.WriteHeader(207)
	fmt.Fprintf(w, `<D:multistatus%s><D:response><D:href>%s</D:href><D:propstat><D:prop>%s</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, properties, href, props)
}

type fixture struct {
	mu         sync.Mutex
	data, etag string
	created    string
	writes     int
	locks      bool
	deny       bool
}

func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	user, pass, _ := r.BasicAuth()
	if user != "synthetic@example.invalid" || pass != "synthetic-only" {
		w.WriteHeader(401)
		return
	}
	switch r.Method {
	case "PROPFIND":
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/discovery/", 307)
		case "/discovery/":
			wrapped(w, "/discovery/", `<D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal>`)
		case "/principal/":
			wrapped(w, "/principal/", `<C:calendar-home-set><D:href>/users/</D:href></C:calendar-home-set>`)
		case "/users/":
			priv := "<D:write/>"
			if f.deny {
				priv = "<D:read/>"
			}
			wrapped(w, "/users/cal/", `<D:resourcetype><D:collection/><C:calendar/></D:resourcetype><D:displayname>Fixture</D:displayname><D:current-user-privilege-set><D:privilege>`+priv+`</D:privilege></D:current-user-privilege-set>`)
		default:
			w.WriteHeader(404)
		}
	case "REPORT":
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/users/cal/" || r.Header.Get("Depth") != "1" || !strings.Contains(string(raw), `<C:expand start="20260401T000000Z" end="20260420T000000Z"/>`) {
			w.WriteHeader(400)
			return
		}
		var data strings.Builder
		xml.EscapeText(&data, []byte(f.data))
		wrapped(w, member, `<D:getetag>`+f.etag+`</D:getetag><C:calendar-data>`+data.String()+`</C:calendar-data>`)
	case "GET":
		if r.URL.Path != member || f.data == "" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", f.etag)
		io.WriteString(w, f.data)
	case "PUT":
		if r.Header.Get("Schedule-Reply") != "F" || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/calendar") {
			w.WriteHeader(400)
			return
		}
		if r.URL.Path == member {
			if r.Header.Get("If-Match") != f.etag || f.locks {
				w.WriteHeader(412)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			f.data = string(raw)
			f.etag = `"updated"`
			f.writes++
			w.Header().Set("ETag", f.etag)
			w.WriteHeader(204)
		} else {
			if r.Header.Get("If-None-Match") != "*" || f.created != "" {
				w.WriteHeader(412)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			f.created = string(raw)
			w.Header().Set("ETag", `"created"`)
			w.WriteHeader(201)
		}
	case "DELETE":
		if r.URL.Path != member || r.Header.Get("If-Match") != f.etag {
			w.WriteHeader(412)
			return
		}
		f.data = ""
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

func testClient(handler http.HandlerFunc) *Client {
	tls := httptest.NewTLSServer(handler)
	DeferCleanup(tls.Close)
	client := New("synthetic@example.invalid", "synthetic-only")
	client.http.Transport = tls.Client().Transport
	client.root, _ = url.Parse(tls.URL + "/")
	client.allowed = func(u *url.URL) bool { return u.Host == client.root.Host }
	return client
}

var _ = Describe("iCloud CalDAV", func() {
	var f *fixture
	var c *Client
	var lookup Lookup
	var dates Range
	BeforeEach(func() {
		f = &fixture{data: original, etag: `"original"`}
		c = testClient(f.serve)
		lookup = Lookup{fmt.Sprintf("%x", sha256.Sum256([]byte("/users/cal/"))), id("sample.ics")}
		dates = Range{CalendarID: lookup.CalendarID, Start: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 4, 20, 0, 0, 0, 0, time.UTC)}
	})
	It("reads and mutates an event through streamable MCP HTTP", func(ctx SpecContext) {
		s := mcp.NewServer(&mcp.Implementation{Name: "test-calendar", Version: "1"}, nil)
		c.Register(s)
		h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(h.Close)
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: h.URL}, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(session.Close)
		call := func(name string, args any) *mcp.CallToolResult {
			response, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
			Expect(err).NotTo(HaveOccurred())
			Expect(response.IsError).To(BeFalse(), "%s: %v", name, response.Content)
			return response
		}
		call("list_calendars", struct{}{})
		call("list_events", dates)
		dates.Query = "sample"
		call("search_events", dates)
		call("get_event", lookup)
		title := "New; 📦" + strings.Repeat("é", 55)
		desc := "First, line\nSecond"
		minutes := 10
		call("create_event", Create{CalendarID: lookup.CalendarID, RequestID: "synthetic-retry-key", Fields: Fields{Title: &title, Description: &desc, Reminder: &minutes, Dates: &Dates{
			Start: "2026-03-08T01:30:00-05:00", End: "2026-03-08T03:30:00-04:00", Timezone: "America/New_York",
		}}})
		f.mu.Lock()
		Expect(f.created).To(ContainSubstring("DTSTART:20260308T063000Z"))
		f.mu.Unlock()
		f.mu.Lock()
		Expect(f.created).To(ContainSubstring("DTEND:20260308T073000Z"))
		f.mu.Unlock()
		f.mu.Lock()
		Expect(f.created).To(ContainSubstring("TRIGGER:-PT600S"))
		f.mu.Unlock()
		f.mu.Lock()
		Expect(f.created).To(ContainSubstring("\r\n "))
		f.mu.Unlock()
		call("update_event", Update{Revision{lookup, `"original"`}, Fields{Title: &title}})
		f.mu.Lock()
		Expect(f.data).To(ContainSubstring("X-EXAMPLE:retain"))
		f.mu.Unlock()
		f.mu.Lock()
		Expect(f.data).To(ContainSubstring("DTSTART;VALUE=DATE:20260401"))
		f.mu.Unlock()
		call("delete_event", Revision{lookup, `"updated"`})
		f.mu.Lock()
		Expect(f.data).To(BeEmpty())
		f.mu.Unlock()
	})
	It("preserves recurrence and refuses series, scheduling and read-only mutations", func(ctx SpecContext) {
		rev := Revision{lookup, `"original"`}
		f.mu.Lock()
		f.data = strings.Replace(original, "X-EXAMPLE:retain", "RRULE:FREQ=DAILY\r\nEXDATE;VALUE=DATE:20260402\r\nRDATE;VALUE=DATE:20260403", 1)
		f.mu.Unlock()
		event, err := c.get(ctx, lookup)
		Expect(err).NotTo(HaveOccurred())
		Expect(event.Recurring).To(BeTrue())
		Expect(event.Instances[0].AllDay).To(BeTrue())
		_, err = c.mutate(ctx, rev, nil)
		Expect(err).To(MatchError(ContainSubstring("recurring")))
		f.mu.Lock()
		f.data = strings.Replace(original, "X-EXAMPLE:retain", "ATTENDEE:mailto:synthetic@example.invalid", 1)
		f.mu.Unlock()
		_, err = c.mutate(ctx, rev, &Fields{})
		Expect(err).To(MatchError(ContainSubstring("scheduling")))
		f.mu.Lock()
		f.deny = true
		f.mu.Unlock()
		_, err = c.mutate(ctx, rev, nil)
		Expect(err).To(MatchError(ContainSubstring("permission")))
		f.mu.Lock()
		Expect(f.writes).To(BeZero())
		f.mu.Unlock()
	})
	It("rejects stale versions and transport-level write conflicts", func(ctx SpecContext) {
		_, err := c.mutate(ctx, Revision{lookup, `"stale"`}, nil)
		Expect(err).To(MatchError(ContainSubstring("conflict")))
		_, err = c.mutate(ctx, Revision{lookup, "*"}, nil)
		Expect(err).To(MatchError(ContainSubstring("strong")))
		f.mu.Lock()
		f.locks = true
		f.mu.Unlock()
		_, err = c.mutate(ctx, Revision{lookup, `"original"`}, &Fields{})
		Expect(err).To(MatchError(ContainSubstring("conflict")))
		f.mu.Lock()
		Expect(f.writes).To(BeZero())
		f.mu.Unlock()
	})
	It("rejects ambiguous or unsafe input", func(ctx SpecContext) {
		_, err := c.get(ctx, Lookup{lookup.CalendarID, id("../other.ics")})
		Expect(err).To(MatchError(ContainSubstring("invalid")))
		_, err = c.get(ctx, Lookup{"bad", lookup.EventID})
		Expect(err).To(MatchError(ContainSubstring("unknown")))
		_, err = c.list(ctx, Range{})
		Expect(err).To(HaveOccurred())
		_, err = c.create(ctx, Create{})
		Expect(err).To(HaveOccurred())
		Expect(setDates(nil, Dates{Start: "2026-03-08T02:30:00-05:00", End: "2026-03-08T04:30:00-04:00", Timezone: "America/New_York"})).To(HaveOccurred())
		_, err = New("", "").calendars(ctx)
		Expect(err).To(MatchError(ContainSubstring("not configured")))
		for _, location := range []string{"https://evil.invalid/", "http://caldav.icloud.com/", "https://caldav.icloud.com:444/", "https://caldav.icloud.com/../other", "//evil.invalid/"} {
			apple := New("synthetic", "synthetic")
			_, err = apple.href(apple.root, location)
			Expect(err).To(HaveOccurred(), location)
		}
	})
	It("keeps upstream errors sanitized and blocks off-host redirects", func(ctx SpecContext) {
		for status, message := range map[int]string{401: "authentication", 403: "denied", 404: "not found", 409: "conflict", 500: "request failed", 202: "request failed"} {
			up := testClient(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				io.WriteString(w, "secret upstream body")
			})
			_, err := up.calendars(ctx)
			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(err.Error()).NotTo(ContainSubstring("secret"))
		}
		up := testClient(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "https://offhost.invalid/", 307) })
		_, err := up.calendars(ctx)
		Expect(err).To(MatchError(ContainSubstring("invalid iCloud CalDAV resource")))
	})
})

var _ = Describe("CalDAV edge cases", func() {
	It("rejects malformed discovery, incomplete discovery, unbounded redirects and oversized responses", func(ctx SpecContext) {
		for _, tc := range []struct{ body, message string }{
			{"not XML", "multistatus"},
			{`<D:multistatus xmlns:D="DAV:"/>`, "discovery"},
			{strings.Repeat("x", maxResponse+1), "oversized"},
		} {
			c := testClient(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(207); io.WriteString(w, tc.body) })
			_, err := c.calendars(ctx)
			Expect(err).To(MatchError(ContainSubstring(tc.message)))
		}
		c := testClient(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", 307) })
		_, err := c.calendars(ctx)
		Expect(err).To(MatchError(ContainSubstring("too many")))
		apple := New("synthetic", "synthetic")
		shard, err := apple.href(apple.root, "https://p12-caldav.icloud.com:443/users/")
		Expect(err).NotTo(HaveOccurred())
		Expect(shard.Host).To(Equal("p12-caldav.icloud.com"))
	})
	It("prevents duplicate creates and refuses unsafe event text and notification alarms", func(ctx SpecContext) {
		title := "Example"
		calendarID := fmt.Sprintf("%x", sha256.Sum256([]byte("/users/cal/")))
		f := &fixture{data: original, etag: `"original"`}
		c := testClient(f.serve)
		in := Create{CalendarID: calendarID, RequestID: "synthetic-duplicate", Fields: Fields{Title: &title, Dates: &Dates{AllDay: true, Start: "2026-04-01", End: "2026-04-02"}}}
		_, err := c.create(ctx, in)
		Expect(err).NotTo(HaveOccurred())
		_, err = c.create(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("conflict")))
		_, err = c.get(ctx, Lookup{calendarID, "!"})
		Expect(err).To(MatchError(ContainSubstring("invalid")))
		_, err = c.get(ctx, Lookup{calendarID, id("missing.ics")})
		Expect(err).To(MatchError(ContainSubstring("not found")))
		f.mu.Lock()
		f.data = strings.Replace(original, "END:VEVENT", "BEGIN:VALARM\r\nACTION:EMAIL\r\nTRIGGER:-PT300S\r\nEND:VALARM\r\nEND:VEVENT", 1)
		f.mu.Unlock()
		rev := Revision{Lookup{calendarID, id("sample.ics")}, `"original"`}
		_, err = c.mutate(ctx, rev, nil)
		Expect(err).To(MatchError(ContainSubstring("unsupported alarm")))
		badTitle := "Line\rInjection"
		in.Title = &badTitle
		_, err = c.create(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("invalid calendar event text")))
		in.Title = &title
		minutes := -2
		in.Reminder = &minutes
		_, err = c.create(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("reminder")))
		f.mu.Lock()
		f.deny = true
		f.mu.Unlock()
		_, err = c.create(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("create permission")))
	})
	It("recognizes detached exceptions and rejects multiple calendar objects", func() {
		resource := strings.Replace(original, "END:VCALENDAR", "BEGIN:VEVENT\r\nUID:synthetic\r\nDTSTAMP:20260101T000000Z\r\nRECURRENCE-ID;VALUE=DATE:20260402\r\nDTSTART;VALUE=DATE:20260403\r\nEND:VEVENT\r\nEND:VCALENDAR", 1)
		event, _, err := parseEvent(Revision{}, resource)
		Expect(err).NotTo(HaveOccurred())
		Expect(event.Recurring).To(BeTrue())
		Expect(event.Instances).To(HaveLen(2))
		Expect(event.Instances[1].RecurrenceID).To(Equal("20260402"))
		_, _, err = parseEvent(Revision{}, resource+original)
		Expect(err).To(MatchError(ContainSubstring("unexpected data")))
		_, _, err = parseEvent(Revision{}, "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")
		Expect(err).To(MatchError(ContainSubstring("no event")))
	})
})

var _ = It("uses granular collection privileges and ignores non-calendar collections", func(ctx SpecContext) {
	c := testClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			wrapped(w, "/", `<D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal>`)
		case "/principal/":
			wrapped(w, "/principal/", `<C:calendar-home-set><D:href>/users/</D:href></C:calendar-home-set>`)
		default:
			w.WriteHeader(207)
			fmt.Fprintf(w, `<D:multistatus%s>
			<D:response><D:href>/users/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
			<D:response><D:href>/users/shared/</D:href><D:propstat><D:prop><D:resourcetype><C:calendar/></D:resourcetype><D:current-user-privilege-set>
			<D:privilege><C:read-free-busy/></D:privilege><D:privilege><D:bind/></D:privilege>
			<D:privilege><D:write-content/></D:privilege><D:privilege><D:unbind/></D:privilege>
			</D:current-user-privilege-set></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
			<D:propstat><D:prop><D:displayname>Missing</D:displayname></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>
			</D:multistatus>`, properties)
		}
	})
	items, err := c.calendars(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(items).To(HaveLen(1))
	Expect(items[0].CanCreate && items[0].CanUpdate && items[0].CanDelete).To(BeTrue())
	Expect(items[0].Name).To(BeEmpty())
})
