package calendar

import (
	"io"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var _ = Describe("mainland China CalDAV endpoints", func() {
	It("follows a regional redirect and discovers a regional shard using HTTPS", func(ctx SpecContext) {
		c := New("synthetic@example.invalid", "synthetic-only")
		var visited []string
		c.http.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
			visited = append(visited, r.URL.String())
			user, password, _ := r.BasicAuth()
			Expect(user).To(Equal("synthetic@example.invalid"))
			Expect(password).To(Equal("synthetic-only"))
			Expect(r.Method).To(Equal("PROPFIND"))
			w := &http.Response{StatusCode: 207, Header: http.Header{}}
			var row string
			switch r.URL.String() {
			case "https://caldav.icloud.com/":
				w.StatusCode = 307
				w.Header.Set("Location", "https://caldav.icloud.com.cn:443/discover/")
			case "https://caldav.icloud.com.cn/discover/":
				row = `<D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal>`
			case "https://caldav.icloud.com.cn/principal/":
				row = `<C:calendar-home-set><D:href>https://p42-caldav.icloud.com.cn:443/home/</D:href></C:calendar-home-set>`
			case "https://p42-caldav.icloud.com.cn/home/":
				row = `<D:resourcetype><C:calendar/></D:resourcetype><D:displayname>Synthetic</D:displayname>`
			default:
				Fail("unexpected synthetic discovery request")
			}
			w.Body = io.NopCloser(strings.NewReader(`<D:multistatus` + properties + `><D:response><D:href>/home/calendar/</D:href><D:propstat><D:prop>` + row + `</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`))
			return w, nil
		})
		items, err := c.calendars(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(visited).To(HaveLen(4))
		Expect(items).To(HaveLen(1))
		Expect(items[0].target.String()).To(Equal("https://p42-caldav.icloud.com.cn/home/calendar/"))
	})

	It("rejects unsafe discovery and redirect URLs before sending credentials", func(ctx SpecContext) {
		for _, location := range []string{
			"https://caldav.icloud.com.cn.evil.invalid/",
			"https://evil-caldav.icloud.com.cn/",
			"https://p42-caldav.icloud.com.cn.attacker.invalid/",
			"https://px-caldav.icloud.com.cn/",
			"https://www.icloud.com.cn/",
			"http://caldav.icloud.com.cn/",
			"https://caldav.icloud.com.cn:444/",
			"https://p42-caldav.icloud.com.cn:0443/",
			"https://user@caldav.icloud.com.cn/",
			"https://caldav.icloud.com.cn/?redirect=1",
			"https://caldav.icloud.com.cn/#fragment",
			"https://caldav.icloud.com.cn/%2e%2e/private/",
		} {
			c := New("synthetic", "synthetic-only")
			_, err := c.href(c.root, location)
			Expect(err).To(HaveOccurred(), location)
			calls := 0
			c.http.Transport = fixtureTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 307, Header: http.Header{"Location": {location}}, Body: io.NopCloser(strings.NewReader(""))}, nil
			})
			_, err = c.calendars(ctx)
			Expect(err).To(HaveOccurred(), location)
			Expect(calls).To(Equal(1), location)
		}
	})
})
