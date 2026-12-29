package calendar

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func syncRow(name, tag string) string {
	href := "/users/cal/" + name
	if tag == "" {
		return "<D:response><D:href>" + href + "</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response>"
	}
	return "<D:response><D:href>" + href + "</D:href><D:propstat><D:prop><D:getetag>" + tag +
		"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>"
}

func writeSync(w http.ResponseWriter, token, rows string) {
	w.WriteHeader(207)
	fmt.Fprintf(w, `<D:multistatus%s>%s<D:sync-token>%s</D:sync-token></D:multistatus>`, properties, rows, token)
}

func drainSync(ctx context.Context, c *Client, cal Calendar, state SyncState) (SyncState, error) {
	for range 8 {
		next, more, err := c.SyncPage(ctx, cal, state)
		if err != nil || !more {
			return next, err
		}
		state = next
	}
	return SyncState{}, errors.New("fixture did not finish")
}

var _ = Describe("iCloud collection synchronization", func() {
	It("follows Apple collection rows, paginates changes, filters tasks and rebuilds an expired token", func(ctx SpecContext) {
		f := fixture{}
		appleCollection := syncRow("", `"calendar"`)
		c := testClient(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PROPFIND" {
				f.serve(w, r)
				return
			}
			if r.Method != "REPORT" || r.URL.Path != "/users/cal/" {
				w.WriteHeader(404)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			if strings.Contains(body, "<D:sync-collection") {
				if r.Header.Get("Depth") != "0" || !strings.Contains(body, "<D:sync-level>1</D:sync-level>") {
					w.WriteHeader(400)
					return
				}
				switch {
				case strings.Contains(body, "<D:sync-token></D:sync-token>"):
					writeSync(w, "base-page", appleCollection+syncRow("old.ics", `"old"`)+syncRow("updated.ics", `"v1"`))
				case strings.Contains(body, ">base-page<"):
					writeSync(w, "base", appleCollection)
				case strings.Contains(body, ">base<"):
					writeSync(w, "delta-page", strings.ReplaceAll(syncRow("", ""), "404 Not Found", "507 Insufficient Storage")+syncRow("old.ics", "")+syncRow("updated.ics", `"v2"`))
				case strings.Contains(body, ">delta-page<"):
					writeSync(w, "delta", appleCollection+syncRow("new.ics", `"new"`)+syncRow("task.ics", `"task"`))
				case strings.Contains(body, ">delta<"):
					writeSync(w, "delta", appleCollection)
				case strings.Contains(body, ">expired<"):
					w.WriteHeader(403)
					io.WriteString(w, `<D:error xmlns:D="DAV:"><D:valid-sync-token/></D:error>`)
				default:
					w.WriteHeader(400)
				}
				return
			}
			var requested struct {
				Hrefs []string `xml:"DAV: href"`
			}
			if xml.Unmarshal(raw, &requested) != nil || !strings.Contains(body, "calendar-multiget") || len(r.Header.Values("Depth")) != 0 {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(207)
			fmt.Fprintf(w, "<D:multistatus%s>", properties)
			for _, href := range requested.Hrefs {
				var etag string
				data := original
				switch href {
				case "/users/cal/old.ics":
					etag = `"old"`
				case "/users/cal/updated.ics":
					etag = `"v1"`
					if strings.Contains(body, "old.ics") == false {
						etag = `"v2"`
					}
				case "/users/cal/new.ics":
					etag = `"new"`
				case "/users/cal/task.ics":
					etag = `"task"`
					data = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTODO\r\nUID:task\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
				}
				fmt.Fprint(w, "<D:response><D:href>"+href+"</D:href><D:propstat><D:prop><D:getetag>"+etag+"</D:getetag><C:calendar-data>")
				xml.EscapeText(w, []byte(data))
				io.WriteString(w, "</C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>")
			}
			io.WriteString(w, "</D:multistatus>")
		})
		Expect(c.Configured()).To(BeTrue())
		Expect(c.SyncScope()).To(HaveLen(64))
		calendars, err := c.SyncCalendars(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(calendars).To(HaveLen(1))
		base, err := drainSync(ctx, c, calendars[0], SyncState{})
		Expect(err).NotTo(HaveOccurred())
		Expect(base.Token).To(Equal("base"))
		delta, err := drainSync(ctx, c, calendars[0], base)
		Expect(err).NotTo(HaveOccurred())
		Expect(delta.Token).To(Equal("delta"))
		Expect(base.Changes(delta)).To(ConsistOf(
			Change{id("old.ics"), "deleted"}, Change{id("updated.ics"), "updated"}, Change{id("new.ics"), "created"},
		))
		Expect(base.Resources).To(HaveLen(2))
		Expect(delta.Resources[id("task.ics")].Event).To(BeFalse())
		caughtUp, err := drainSync(ctx, c, calendars[0], delta)
		Expect(err).NotTo(HaveOccurred())
		Expect(delta.Changes(caughtUp)).To(BeEmpty())
		delta.Token = "expired"
		rebuilt, err := drainSync(ctx, c, calendars[0], delta)
		Expect(err).NotTo(HaveOccurred())
		Expect(rebuilt).To(Equal(base))
	})
	It("does not advance a collection on invalid, foreign or stalled pages", func(ctx SpecContext) {
		for _, tc := range []struct{ token, rows, message string }{
			{"", "", "invalid iCloud sync report"},
			{"next", syncRow("../elsewhere.ics", `"v1"`), "invalid iCloud CalDAV resource"},
			{"before", syncRow("expired.ics", ""), "did not advance"},
			{"next", syncRow("x.ics", `W/"weak"`), "incomplete iCloud sync report"},
			{"next", syncRow("x.ics", "") + syncRow("x.ics", ""), "duplicate resource"},
		} {
			f := fixture{}
			c := testClient(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "PROPFIND" {
					f.serve(w, r)
					return
				}
				writeSync(w, tc.token, tc.rows)
			})
			calendars, err := c.SyncCalendars(ctx)
			Expect(err).NotTo(HaveOccurred())
			next, err := drainSync(ctx, c, calendars[0], SyncState{Token: "before"})
			Expect(err).To(MatchError(ContainSubstring(tc.message)))
			Expect(next.Token).To(BeEmpty())
		}
	})
})

var _ = It("caches successful discovery and refreshes after a collection disappears", func(ctx SpecContext) {
	f := &fixture{}
	var discoveries atomic.Int32
	c := testClient(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			discoveries.Add(1)
			f.serve(w, r)
			return
		}
		w.WriteHeader(http.StatusGone)
	})
	calendars, err := c.SyncCalendars(ctx)
	Expect(err).NotTo(HaveOccurred())
	discoveryCount := discoveries.Load()
	Expect(discoveryCount).To(BeNumerically(">", 0))
	cached, err := c.SyncCalendars(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(cached).To(Equal(calendars))
	Expect(discoveries.Load()).To(Equal(discoveryCount))
	_, err = drainSync(ctx, c, calendars[0], SyncState{})
	Expect(err).To(MatchError(errResourceNotFound))
	_, err = c.SyncCalendars(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(discoveries.Load()).To(Equal(2 * discoveryCount))
})

var _ = It("surfaces Retry-After from busy CalDAV responses without exposing the body", func(ctx SpecContext) {
	f := &fixture{}
	for _, tc := range []struct {
		status int
		value  string
	}{
		{http.StatusTooManyRequests, "120"},
		{http.StatusServiceUnavailable, time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)},
		{http.StatusTooManyRequests, "invalid"},
	} {
		c := testClient(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PROPFIND" {
				f.serve(w, r)
				return
			}
			w.Header().Set("Retry-After", tc.value)
			w.WriteHeader(tc.status)
			io.WriteString(w, "private provider response")
		})
		calendars, err := c.SyncCalendars(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = drainSync(ctx, c, calendars[0], SyncState{})
		var busy *BusyError
		Expect(errors.As(err, &busy)).To(BeTrue())
		Expect(err.Error()).NotTo(ContainSubstring("private"))
		if tc.value == "invalid" {
			Expect(busy.RetryAt).To(BeZero())
		} else {
			Expect(busy.RetryAt).To(BeTemporally("~", time.Now().Add(2*time.Minute), 5*time.Second))
		}
	}
})

var _ = It("retries a top-level limit refusal once and treats 207 truncation as another page", func(ctx SpecContext) {
	f := &fixture{}
	var reports atomic.Int32
	c := testClient(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			f.serve(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		n := reports.Add(1)
		if r.Header.Get("Depth") != "0" {
			w.WriteHeader(400)
			return
		}
		limit := strings.Contains(string(raw), "<D:limit>")
		if n != 3 && limit != (n == 1 || n == 4) {
			w.WriteHeader(400)
			return
		}
		switch n {
		case 2:
			truncated := strings.ReplaceAll(syncRow("", ""), "404 Not Found", "507 Insufficient Storage")
			writeSync(w, "partial", truncated+syncRow("deleted.ics", ""))
		case 3:
			if !limit || !strings.Contains(string(raw), ">partial<") {
				w.WriteHeader(400)
				return
			}
			writeSync(w, "complete", "")
		default:
			w.WriteHeader(507)
			io.WriteString(w, `<D:error xmlns:D="DAV:"><D:number-of-matches-within-limits/></D:error>`)
		}
	})
	items, err := c.SyncCalendars(ctx)
	Expect(err).NotTo(HaveOccurred())
	partial, more, err := c.SyncPage(ctx, items[0], SyncState{})
	Expect(err).NotTo(HaveOccurred())
	Expect(more).To(BeTrue())
	Expect(partial.Token).To(Equal("partial"))
	complete, more, err := c.SyncPage(ctx, items[0], partial)
	Expect(err).NotTo(HaveOccurred())
	Expect(more).To(BeFalse())
	Expect(complete.Token).To(Equal("complete"))
	_, _, err = c.SyncPage(ctx, items[0], complete)
	Expect(err).To(MatchError(errSyncLimitRefused))
	Expect(reports.Load()).To(Equal(int32(5)))
})

var _ = It("rejects oversized pages and discards a page when multiget observes a changed ETag", func(ctx SpecContext) {
	f := &fixture{}
	for _, tc := range []struct {
		mode string
		want string
	}{
		{"large", "page size limit"},
		{"changed", "changed during synchronization"},
		{"collection-failure", "failed for the collection"},
		{"no-space", "insufficient storage"},
	} {
		c := testClient(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "PROPFIND" {
				f.serve(w, r)
				return
			}
			body, _ := io.ReadAll(r.Body)
			switch {
			case strings.Contains(string(body), "calendar-multiget"):
				w.WriteHeader(207)
				fmt.Fprintf(w, "<D:multistatus%s>", properties)
				occurrenceRow(w, "raced.ics", original)
				io.WriteString(w, "</D:multistatus>")
			case tc.mode == "large":
				writeSync(w, "oversized", strings.Repeat(syncRow("member.ics", ""), maxSyncPageMembers+2))
			case tc.mode == "collection-failure":
				writeSync(w, "unavailable", strings.ReplaceAll(syncRow("", ""), "404 Not Found", "403 Forbidden"))
			case tc.mode == "no-space":
				w.WriteHeader(507)
			default:
				writeSync(w, "after-race", syncRow("raced.ics", `"before-race"`))
			}
		})
		calendars, err := c.SyncCalendars(ctx)
		Expect(err).NotTo(HaveOccurred())
		state := SyncState{Token: "previous", Resources: map[string]Resource{"existing": {ETag: `"earlier"`, Event: true}}}
		next, more, err := c.SyncPage(ctx, calendars[0], state)
		Expect(err).To(MatchError(ContainSubstring(tc.want)))
		Expect(more).To(BeFalse())
		Expect(next.Token).To(BeEmpty())
		Expect(state.Resources).To(HaveLen(1))
	}
})
