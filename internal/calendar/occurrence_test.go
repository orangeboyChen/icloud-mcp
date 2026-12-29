package calendar

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func occurrenceCalendar(events ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" + strings.Join(events, "") + "END:VCALENDAR\r\n"
}

func sampleOccurrence(uid string, fields ...string) string {
	return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" + strings.Join(fields, "\r\n") + "\r\nEND:VEVENT\r\n"
}

func occurrenceRow(w io.Writer, name, data string) {
	fmt.Fprintf(w, `<D:response><D:href>/users/cal/%s</D:href><D:propstat><D:prop><D:getetag>"revision"</D:getetag><C:calendar-data>`, name)
	xml.EscapeText(w, []byte(data))
	io.WriteString(w, "</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>")
}

var _ = It("lists actual expanded occurrences through MCP and uses the original resource when writing", func(ctx SpecContext) {
	series := occurrenceCalendar(
		sampleOccurrence("series", "DTSTART;TZID=America/New_York:20200101T090000", "DTEND;TZID=America/New_York:20200101T100000",
			"SUMMARY:Routine visit", "RRULE:FREQ=DAILY", "EXDATE;TZID=America/New_York:20261102T090000", "RDATE;TZID=America/New_York:20261104T114500"),
		sampleOccurrence("series", "RECURRENCE-ID;TZID=America/New_York:20261103T090000", "DTSTART;TZID=America/New_York:20261102T143000",
			"DURATION:PT1H", "SUMMARY:Moved appointment"),
	)
	// The fixture models the server projection of the RRULE, EXDATE, RDATE and
	// override in the original. Return rows and components out of order.
	expanded := occurrenceCalendar(
		sampleOccurrence("series", "RECURRENCE-ID:20261104T164500Z", "DTSTART:20261104T164500Z", "SUMMARY:Additional visit"),
		sampleOccurrence("series", "RECURRENCE-ID:20261103T140000Z", "DTSTART:20261102T193000Z", "DURATION:PT1H", "SUMMARY:Moved appointment"),
		sampleOccurrence("series", "RECURRENCE-ID:20261101T140000Z", "DTSTART:20261101T140000Z", "DTEND:20261101T150000Z", "SUMMARY:Routine visit"),
		sampleOccurrence("series", "RECURRENCE-ID:20261031T130000Z", "DTSTART:20261031T130000Z", "SUMMARY:Routine before DST"),
		sampleOccurrence("series", "RECURRENCE-ID:20261102T140000Z", "STATUS:CANCELLED"),
	)
	discovery := &fixture{}
	c := testClient(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			discovery.serve(w, r)
		case "GET":
			if r.URL.Path != "/users/cal/series.ics" {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("ETag", `"revision"`)
			io.WriteString(w, series)
		case "REPORT":
			var query struct {
				XMLName xml.Name `xml:"urn:ietf:params:xml:ns:caldav calendar-query"`
				Prop    struct {
					Data struct {
						Expand struct {
							Start string `xml:"start,attr"`
							End   string `xml:"end,attr"`
						} `xml:"urn:ietf:params:xml:ns:caldav expand"`
					} `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
				} `xml:"DAV: prop"`
				Zone string `xml:"urn:ietf:params:xml:ns:caldav timezone"`
			}
			if r.Header.Get("Depth") != "1" || xml.NewDecoder(r.Body).Decode(&query) != nil ||
				query.Prop.Data.Expand.Start != "20261031T040000Z" || query.Prop.Data.Expand.End != "20261105T050000Z" ||
				!strings.Contains(query.Zone, "DTSTART:20261101T020000\r\nTZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500") {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(207)
			fmt.Fprintf(w, "<D:multistatus%s>", properties)
			occurrenceRow(w, "floating.ics", occurrenceCalendar(
				sampleOccurrence("floating", "DTSTART:20261101T013000", "DURATION:P1D", "SUMMARY:Floating visit")))
			occurrenceRow(w, "empty.ics", occurrenceCalendar())
			occurrenceRow(w, "series.ics", expanded)
			occurrenceRow(w, "date.ics", occurrenceCalendar(
				sampleOccurrence("date", "DTSTART;VALUE=DATE:20261101", "SUMMARY:All day")))
			occurrenceRow(w, "at-end.ics", occurrenceCalendar(
				sampleOccurrence("outside", "DTSTART:20261105T050000Z", "SUMMARY:Outside")))
			io.WriteString(w, "</D:multistatus>")
		default:
			w.WriteHeader(500)
		}
	})
	server := mcp.NewServer(&mcp.Implementation{Name: "calendar-test", Version: "1"}, nil)
	c.Register(server)
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	DeferCleanup(h.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "calendar-test-client", Version: "1"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: h.URL}, nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(session.Close)

	in := Range{CalendarID: fmt.Sprintf("%x", sha256.Sum256([]byte("/users/cal/"))), Timezone: "America/New_York",
		Start: time.Date(2026, 10, 31, 4, 0, 0, 0, time.UTC), End: time.Date(2026, 11, 5, 5, 0, 0, 0, time.UTC)}
	read := func(name string) EventList {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: in})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsError).To(BeFalse(), "%v", result.Content)
		raw, err := json.Marshal(result.StructuredContent)
		Expect(err).NotTo(HaveOccurred())
		var view EventList
		Expect(json.Unmarshal(raw, &view)).To(Succeed())
		return view
	}

	items := read("list_events").Events
	Expect(items).To(HaveLen(6))
	Expect(items[0].Title).To(Equal("Routine before DST"))
	Expect(items[0].StartsAt.Format(time.RFC3339)).To(Equal("2026-10-31T13:00:00Z"))
	Expect(items[1].AllDay).To(BeTrue())
	Expect(items[1].Instance.Start).To(Equal("20261101"))
	Expect(items[1].StartsAt.Format(time.RFC3339)).To(Equal("2026-11-01T04:00:00Z"))
	Expect(items[1].EndsAt.Format(time.RFC3339)).To(Equal("2026-11-02T05:00:00Z"))
	Expect(items[2].StartsAt.Format(time.RFC3339)).To(Equal("2026-11-01T05:30:00Z"))
	Expect(items[2].EndsAt.Format(time.RFC3339)).To(Equal("2026-11-02T06:30:00Z"))
	Expect(items[3].StartsAt.Format(time.RFC3339)).To(Equal("2026-11-01T14:00:00Z"))
	Expect(items[4].RecurrenceID).To(Equal("20261103T140000Z"))
	Expect(items[4].StartsAt.Format(time.RFC3339)).To(Equal("2026-11-02T19:30:00Z"))
	Expect(items[5].Title).To(Equal("Additional visit"))
	Expect(items[3].EventID).To(Equal(items[4].EventID))
	Expect(items[3].ID).NotTo(Equal(items[4].ID))
	Expect(items[3].ETag).To(Equal(`"revision"`))

	in.Query = "moved appointment"
	Expect(read("search_events").Events).To(Equal([]Occurrence{items[4]}))
	in.Query, in.Limit = "", 4
	first := read("list_events")
	Expect(first.Events).To(Equal(items[:4]))
	Expect(first.NextOffset).NotTo(BeNil())
	in.Offset = *first.NextOffset
	second := read("list_events")
	Expect(second.Events).To(Equal(items[4:]))
	Expect(second.NextOffset).To(BeNil())
	in.Offset = -1
	invalid, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_events", Arguments: in})
	Expect(err).NotTo(HaveOccurred())
	Expect(invalid.IsError).To(BeTrue())
	deleted, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "delete_event", Arguments: items[4].Revision})
	Expect(err).NotTo(HaveOccurred())
	Expect(deleted.IsError).To(BeTrue())
	Expect(deleted.Content).To(ContainElement(HaveField("Text", ContainSubstring("recurring"))))
})

var _ = Describe("expanded result limits and validation", func() {
	It("keeps calendar query output bounded even when one resource expands to many occurrences", func(ctx SpecContext) {
		components := make([]string, maxCalendarQueryOccurrences+1)
		base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		for i := range components {
			at := base.Add(time.Duration(i) * time.Minute).Format(icalUTC)
			components[i] = sampleOccurrence("series", "RECURRENCE-ID:"+at, "DTSTART:"+at, "SUMMARY:Busy day")
		}
		f := &fixture{data: occurrenceCalendar(components...), etag: `"revision"`}
		c := testClient(f.serve)
		calendars, err := c.calendars(ctx)
		Expect(err).NotTo(HaveOccurred())
		in := Range{CalendarID: calendars[0].ID, Start: base, End: base.AddDate(0, 0, 19)}
		_, err = c.list(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("over 100")))
		f.mu.Lock()
		f.data = occurrenceCalendar(components[0], components[0])
		f.mu.Unlock()
		_, err = c.list(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("duplicate")))
		f.mu.Lock()
		f.data = occurrenceCalendar(sampleOccurrence("old", "DTSTART:20200101T120000Z", "RRULE:FREQ=DAILY"))
		f.mu.Unlock()
		_, err = c.list(ctx, in)
		Expect(err).To(MatchError(ContainSubstring("did not expand")))
	})
	It("resolves a spring gap and validates bad date, zone and duration data", func() {
		loc, err := time.LoadLocation("America/New_York")
		Expect(err).NotTo(HaveOccurred())
		gap, err := occurrenceTime("20260308T023000", "America/New_York", time.UTC)
		Expect(err).NotTo(HaveOccurred())
		Expect(gap.UTC().Format(time.RFC3339)).To(Equal("2026-03-08T07:30:00Z"))
		_, end, err := occurrenceTimes(Instance{Start: "20260308T023000", Duration: "P1D"}, loc)
		Expect(err).NotTo(HaveOccurred())
		Expect(end.Format(time.RFC3339)).To(Equal("2026-03-09T02:30:00-04:00"))
		_, _, err = occurrenceTimes(Instance{Start: "20260308T020000Z", Duration: "invalid"}, loc)
		Expect(err).To(HaveOccurred())
		_, err = occurrenceTime("20260308T020000", "invalid/zone", loc)
		Expect(err).To(HaveOccurred())
		_, err = occurrenceTime("not an event date", "", loc)
		Expect(err).To(HaveOccurred())
		_, err = listingZone(Range{Timezone: "Local"})
		Expect(err).To(HaveOccurred())
		Expect(offsetValue(-1261)).To(Equal("-002101"))
	})
})

var _ = It("rounds fractional REPORT bounds outwards and refuses boundaries that would overflow iCalendar", func() {
	rangeStart := time.Date(2026, 4, 1, 10, 0, 0, 200, time.UTC)
	query, err := occurrenceQuery(Range{Start: rangeStart, End: rangeStart.Add(time.Second)}, time.UTC)
	Expect(err).NotTo(HaveOccurred())
	Expect(query).To(ContainSubstring(`<C:expand start="20260401T100000Z" end="20260401T100002Z"/>`))
	_, err = occurrenceQuery(Range{Start: rangeStart, End: time.Date(9999, 12, 31, 23, 59, 59, 1, time.UTC)}, time.UTC)
	Expect(err).To(HaveOccurred())

	start := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	end, err := durationEnd(start, "20260401T100000Z", "P1W")
	Expect(err).NotTo(HaveOccurred())
	Expect(end).To(Equal(start.AddDate(0, 0, 7)))
	_, _, err = occurrenceTimes(Instance{Start: "20260401T100000Z", End: "20260401T095959Z"}, time.UTC)
	Expect(err).To(HaveOccurred())
})
