package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxResponse = 8 << 20
const properties = ` xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"`

var errResourceNotFound = errors.New("iCloud calendar resource not found")

var appleHost = regexp.MustCompile(`^(caldav|p[0-9]+-caldav)\.icloud\.com(\.cn)?$`)

type Client struct {
	account, password string
	root              *url.URL
	http              *http.Client
	allowed           func(*url.URL) bool
	syncDiscoveryMu   sync.Mutex
	syncDiscovery     []Calendar
	syncDiscoveryEnds time.Time
}

func New(account, password string) *Client {
	root := &url.URL{Scheme: "https", Host: "caldav.icloud.com", Path: "/"}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{account: account, password: password, root: root,
		http:    &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		allowed: func(u *url.URL) bool { return appleHost.MatchString(u.Host) }}
}

func (c *Client) safe(u *url.URL) bool {
	return u.Scheme == "https" && c.allowed(u) && u.User == nil && u.Fragment == "" && u.RawQuery == "" &&
		u.RawPath == "" && cleanPath(u.Path) && !u.ForceQuery
}

func cleanPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "\\%\x00\r\n") &&
		(p == path.Clean(p) || p == path.Clean(p)+"/")
}

func (c *Client) href(base *url.URL, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || raw == "" || (u.Path != "" && !cleanPath(u.Path)) {
		return nil, errors.New("invalid iCloud CalDAV resource")
	}
	u = base.ResolveReference(u)
	if u.Port() == "443" && appleHost.MatchString(u.Hostname()) {
		u.Host = u.Hostname()
	}
	if !c.safe(u) {
		return nil, errors.New("invalid iCloud CalDAV resource")
	}
	return u, nil
}

// BusyError carries the provider's cooldown without exposing response content.
type BusyError struct {
	RetryAt time.Time
}

func (e *BusyError) Error() string {
	return "iCloud CalDAV is temporarily busy"
}

func retryAfter(value string, now time.Time) time.Time {
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	at, _ := http.ParseTime(value)
	return at
}

type response struct {
	body   []byte
	header http.Header
	target *url.URL
}

func (c *Client) request(ctx context.Context, method string, target *url.URL, body string, headers http.Header) (response, error) {
	if c.account == "" || c.password == "" {
		return response{}, errors.New("iCloud Calendar is not configured")
	}
	for range 4 {
		if !c.safe(target) {
			return response{}, errors.New("invalid iCloud CalDAV resource")
		}
		req, err := http.NewRequestWithContext(ctx, method, target.String(), strings.NewReader(body))
		if err != nil {
			return response{}, errors.New("invalid CalDAV request")
		}
		for name, values := range headers {
			req.Header[name] = values
		}
		req.SetBasicAuth(c.account, c.password)
		res, err := c.http.Do(req)
		if err != nil {
			return response{}, errors.New("iCloud CalDAV connection failed")
		}
		if res.StatusCode >= 300 && res.StatusCode < 400 && method == "PROPFIND" {
			res.Body.Close()
			target, err = c.href(target, res.Header.Get("Location"))
			if err != nil {
				return response{}, err
			}
			continue
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case 401:
			return response{}, errors.New("iCloud authentication failed; check the app-specific password")
		case 403:
			if method == "REPORT" {
				var problem struct {
					XMLName xml.Name  `xml:"DAV: error"`
					Invalid *struct{} `xml:"DAV: valid-sync-token"`
				}
				raw, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
				if xml.Unmarshal(raw, &problem) == nil && problem.Invalid != nil {
					return response{}, errInvalidSyncToken
				}
			}
			return response{}, errors.New("iCloud denied access to this calendar operation")
		case 404, 410:
			return response{}, errResourceNotFound
		case http.StatusInsufficientStorage:
			if method == "REPORT" {
				var problem struct {
					XMLName xml.Name  `xml:"DAV: error"`
					Limit   *struct{} `xml:"DAV: number-of-matches-within-limits"`
				}
				raw, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
				if xml.Unmarshal(raw, &problem) == nil && problem.Limit != nil {
					return response{}, errSyncLimitRefused
				}
			}
			return response{}, errors.New("iCloud CalDAV has insufficient storage")
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			return response{}, &BusyError{RetryAt: retryAfter(res.Header.Get("Retry-After"), time.Now())}
		case 409, 412, 428:
			return response{}, errors.New("iCloud calendar conflict; refresh the event before retrying")
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 || res.StatusCode == http.StatusAccepted {
			return response{}, errors.New("iCloud CalDAV request failed")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
		if err != nil || len(data) > maxResponse {
			return response{}, errors.New("invalid or oversized iCloud CalDAV response; narrow the date range")
		}
		return response{data, res.Header, target}, nil
	}
	return response{}, errors.New("too many iCloud CalDAV redirects")
}

type davProps struct {
	Principal string `xml:"DAV: current-user-principal>href"`
	Home      struct {
		Href string `xml:"DAV: href"`
	} `xml:"urn:ietf:params:xml:ns:caldav calendar-home-set"`
	Name     string `xml:"DAV: displayname"`
	Resource struct {
		Calendar *struct{} `xml:"urn:ietf:params:xml:ns:caldav calendar"`
	} `xml:"DAV: resourcetype"`
	Privileges []struct {
		Permission []struct{ XMLName xml.Name } `xml:",any"`
	} `xml:"DAV: current-user-privilege-set>privilege"`
	Data string `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
	ETag string `xml:"DAV: getetag"`
}

type davRow struct {
	Href       string `xml:"DAV: href"`
	Status     string `xml:"DAV: status"`
	Properties []struct {
		Status string   `xml:"DAV: status"`
		Prop   davProps `xml:"DAV: prop"`
	} `xml:"DAV: propstat"`
}

func successful(status string) bool {
	fields := strings.Fields(status)
	return len(fields) >= 2 && len(fields[1]) == 3 && fields[1][0] == '2'
}

func (c *Client) multi(ctx context.Context, method string, target *url.URL, depth, query string) ([]davRow, *url.URL, error) {
	headers := http.Header{"Content-Type": {"application/xml; charset=utf-8"}}
	if depth != "" {
		headers.Set("Depth", depth)
	}
	res, err := c.request(ctx, method, target, query, headers)
	if err != nil {
		return nil, nil, err
	}
	var multi struct {
		XMLName xml.Name `xml:"DAV: multistatus"`
		Rows    []davRow `xml:"DAV: response"`
	}
	if xml.Unmarshal(res.body, &multi) != nil {
		return nil, nil, errors.New("invalid iCloud CalDAV multistatus")
	}
	return multi.Rows, res.target, nil
}

func (c *Client) discover(ctx context.Context, target *url.URL, tag string, property func(davProps) string) (*url.URL, error) {
	rows, base, err := c.multi(ctx, "PROPFIND", target, "0", `<D:propfind`+properties+`><D:prop><`+tag+`/></D:prop></D:propfind>`)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		for _, p := range row.Properties {
			if addr := property(p.Prop); successful(p.Status) && addr != "" {
				return c.href(base, addr)
			}
		}
	}
	return nil, errors.New("iCloud CalDAV discovery did not return the requested collection")
}

type Calendar struct {
	ID        string `json:"calendar_id"`
	Name      string `json:"name"`
	CanCreate bool   `json:"can_create"`
	CanUpdate bool   `json:"can_update"`
	CanDelete bool   `json:"can_delete"`
	target    *url.URL
}

func id(value string) string { return base64.RawURLEncoding.EncodeToString([]byte(value)) }

func (c *Client) calendars(ctx context.Context) ([]Calendar, error) {
	principal, err := c.discover(ctx, c.root, "D:current-user-principal", func(p davProps) string { return p.Principal })
	if err != nil {
		return nil, err
	}
	home, err := c.discover(ctx, principal, "C:calendar-home-set", func(p davProps) string { return p.Home.Href })
	if err != nil {
		return nil, err
	}
	rows, base, err := c.multi(ctx, "PROPFIND", home, "1", `<D:propfind`+properties+`><D:prop><D:resourcetype/><D:displayname/><D:current-user-privilege-set/></D:prop></D:propfind>`)
	if err != nil {
		return nil, err
	}
	result := make([]Calendar, 0)
	for _, row := range rows {
		var item Calendar
		isCalendar := false
		for _, status := range row.Properties {
			if !successful(status.Status) {
				continue
			}
			p := status.Prop
			isCalendar = isCalendar || p.Resource.Calendar != nil
			if p.Name != "" {
				item.Name = p.Name
			}
			for _, priv := range p.Privileges {
				for _, name := range priv.Permission {
					if name.XMLName.Space != "DAV:" {
						continue
					}
					switch name.XMLName.Local {
					case "all", "write":
						item.CanCreate, item.CanUpdate, item.CanDelete = true, true, true
					case "bind":
						item.CanCreate = true
					case "write-content":
						item.CanUpdate = true
					case "unbind":
						item.CanDelete = true
					}
				}
			}
		}
		if !isCalendar {
			continue
		}
		item.target, err = c.href(base, row.Href)
		if err != nil {
			return nil, err
		}
		item.target.Path = strings.TrimSuffix(item.target.Path, "/") + "/"
		digest := sha256.Sum256([]byte(item.target.Path))
		item.ID = hex.EncodeToString(digest[:])
		result = append(result, item)
	}
	return result, nil
}

func (c *Client) collection(ctx context.Context, calendarID string) (Calendar, error) {
	items, err := c.calendars(ctx)
	if err != nil {
		return Calendar{}, err
	}
	for _, item := range items {
		if item.ID == calendarID {
			return item, nil
		}
	}
	return Calendar{}, errors.New("unknown calendar ID; list calendars first")
}

func eventTarget(cal Calendar, name string) (*url.URL, error) {
	if name == "" || len(name) > 1024 || name == "." || name == ".." || strings.ContainsAny(name, "/\\%\x00\r\n") {
		return nil, errors.New("invalid calendar event ID")
	}
	target := *cal.target
	target.Path += name
	return &target, nil
}
