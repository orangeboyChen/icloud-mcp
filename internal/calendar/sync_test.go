package calendar

import (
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
			if xml.Unmarshal(raw, &requested) != nil || !strings.Contains(body, "calendar-multiget") {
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
		base, err := c.Sync(ctx, calendars[0], SyncState{})
		Expect(err).NotTo(HaveOccurred())
		Expect(base.Token).To(Equal("base"))
		delta, err := c.Sync(ctx, calendars[0], base)
		Expect(err).NotTo(HaveOccurred())
		Expect(delta.Token).To(Equal("delta"))
		Expect(base.Changes(delta)).To(ConsistOf(
			Change{id("old.ics"), "deleted"}, Change{id("updated.ics"), "updated"}, Change{id("new.ics"), "created"},
		))
		Expect(base.Resources).To(HaveLen(2))
		Expect(delta.Resources[id("task.ics")].Event).To(BeFalse())
		caughtUp, err := c.Sync(ctx, calendars[0], delta)
		Expect(err).NotTo(HaveOccurred())
		Expect(delta.Changes(caughtUp)).To(BeEmpty())
		delta.Token = "expired"
		rebuilt, err := c.Sync(ctx, calendars[0], delta)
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
			next, err := c.Sync(ctx, calendars[0], SyncState{Token: "before"})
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
	_, err = c.Sync(ctx, calendars[0], SyncState{})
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
		_, err = c.Sync(ctx, calendars[0], SyncState{})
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
