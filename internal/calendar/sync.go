package calendar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	ical "github.com/emersion/go-ical"
)

const (
	calendarDiscoveryTTL = 15 * time.Minute
	maxSyncPageMembers   = 500
	maxSyncResources     = 100_000
)

var errSyncLimitRefused = errors.New("iCloud CalDAV could not honor the synchronization result limit")

var errInvalidSyncToken = errors.New("iCloud calendar sync token is no longer valid")

// SyncState contains only collection revisions and resource identifiers.
type SyncState struct {
	Token     string
	Resources map[string]Resource
}

type Resource struct {
	ETag  string
	Event bool
}

type Change struct {
	EventID   string
	Operation string
}

func (c *Client) Configured() bool {
	return c != nil && c.account != "" && c.password != ""
}

// SyncScope separates persisted state when another Apple Account is configured.
func (c *Client) SyncScope() string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(c.account))))
	return hex.EncodeToString(sum[:])
}

func (c *Client) SyncCalendars(ctx context.Context) ([]Calendar, error) {
	c.syncDiscoveryMu.Lock()
	defer c.syncDiscoveryMu.Unlock()
	if time.Now().Before(c.syncDiscoveryEnds) {
		return slices.Clone(c.syncDiscovery), nil
	}
	items, err := c.calendars(ctx)
	if err != nil {
		return nil, err
	}
	c.syncDiscovery = items
	c.syncDiscoveryEnds = time.Now().Add(calendarDiscoveryTTL)
	return slices.Clone(items), nil
}

// SyncPage reads one bounded page. A rejected token starts a fresh inventory;
// the caller continues comparing against its last committed snapshot.
func (c *Client) SyncPage(ctx context.Context, cal Calendar, before SyncState) (SyncState, bool, error) {
	next, more, err := c.syncPage(ctx, cal, before)
	if errors.Is(err, errInvalidSyncToken) && before.Token != "" {
		next, more, err = c.syncPage(ctx, cal, SyncState{})
	}
	if errors.Is(err, errResourceNotFound) {
		c.syncDiscoveryMu.Lock()
		c.syncDiscoveryEnds = time.Time{}
		c.syncDiscoveryMu.Unlock()
	}
	return next, more, err
}

func (c *Client) syncPage(ctx context.Context, cal Calendar, before SyncState) (SyncState, bool, error) {
	report, err := c.syncReport(ctx, cal, before.Token, true)
	if errors.Is(err, errSyncLimitRefused) {
		// A top-level DAV 507 refuses the requested limit; it contains no next
		// token. Try once without the limit, still enforcing local bounds.
		report, err = c.syncReport(ctx, cal, before.Token, false)
	}
	if err != nil {
		return SyncState{}, false, err
	}
	resources := make(map[string]Resource, len(before.Resources))
	maps.Copy(resources, before.Resources)
	return c.applySyncReport(ctx, cal, SyncState{Token: before.Token, Resources: resources}, report)
}

func syncMember(c *Client, cal Calendar, base *url.URL, raw string) (string, *url.URL, error) {
	target, err := c.href(base, raw)
	if err != nil {
		return "", nil, err
	}
	name := strings.TrimPrefix(target.Path, cal.target.Path)
	expected, err := eventTarget(cal, name)
	if err != nil || *expected != *target {
		return "", nil, errors.New("iCloud returned a resource outside its calendar")
	}
	return id(name), target, nil
}

type syncResponse struct {
	XMLName xml.Name `xml:"DAV: multistatus"`
	Token   string   `xml:"DAV: sync-token"`
	Rows    []davRow `xml:"DAV: response"`
	base    *url.URL
}

func (c *Client) syncReport(ctx context.Context, cal Calendar, token string, limited bool) (syncResponse, error) {
	var query bytes.Buffer
	query.WriteString(`<D:sync-collection xmlns:D="DAV:"><D:sync-token>`)
	if err := xml.EscapeText(&query, []byte(token)); err != nil {
		return syncResponse{}, err
	}
	query.WriteString(`</D:sync-token><D:sync-level>1</D:sync-level>`)
	if limited {
		query.WriteString(`<D:limit><D:nresults>250</D:nresults></D:limit>`)
	}
	query.WriteString(`<D:prop><D:getetag/></D:prop></D:sync-collection>`)
	res, err := c.request(ctx, "REPORT", cal.target, query.String(), http.Header{"Depth": {"0"}, "Content-Type": {"application/xml; charset=utf-8"}})
	if err != nil {
		return syncResponse{}, err
	}
	var report syncResponse
	if xml.Unmarshal(res.body, &report) != nil || report.Token == "" || len(report.Token) > 16384 {
		return syncResponse{}, errors.New("invalid iCloud sync report")
	}
	if len(report.Rows) > maxSyncPageMembers+1 {
		return syncResponse{}, errors.New("iCloud sync report exceeded the page size limit")
	}
	report.base = res.target
	return report, nil
}

func (c *Client) applySyncReport(ctx context.Context, cal Calendar, state SyncState, report syncResponse) (SyncState, bool, error) {
	more := false
	pending := make(map[string]*url.URL)
	seen := make(map[string]bool)
	for _, row := range report.Rows {
		fields := strings.Fields(row.Status)
		status := ""
		if len(fields) >= 2 {
			status = fields[1]
		}
		rowURL, err := c.href(report.base, row.Href)
		if err != nil {
			return SyncState{}, false, err
		}
		if rowURL.Host == cal.target.Host && strings.TrimSuffix(rowURL.Path, "/") == strings.TrimSuffix(cal.target.Path, "/") {
			if status == "507" {
				more = true
			} else if row.Status != "" && !successful(row.Status) {
				return SyncState{}, false, errors.New("iCloud calendar sync failed for the collection")
			}
			continue
		}
		key, target, err := syncMember(c, cal, report.base, row.Href)
		if err != nil {
			return SyncState{}, false, err
		}
		if seen[key] {
			return SyncState{}, false, errors.New("duplicate resource in iCloud sync report")
		}
		seen[key] = true
		if status == "404" || status == "410" {
			delete(state.Resources, key)
			continue
		}
		var etag string
		for _, p := range row.Properties {
			if successful(p.Status) && p.Prop.ETag != "" {
				etag = p.Prop.ETag
			}
		}
		if (row.Status != "" && !successful(row.Status)) || !etagPattern.MatchString(etag) {
			return SyncState{}, false, errors.New("incomplete iCloud sync report")
		}
		if old := state.Resources[key]; old.ETag != etag {
			state.Resources[key] = Resource{ETag: etag}
			pending[key] = target
		}
	}
	if len(state.Resources) > maxSyncResources || len(seen) > maxSyncPageMembers {
		return SyncState{}, false, errors.New("iCloud sync exceeded the inventory or page size limit")
	}
	for keys := range slices.Chunk(slices.Sorted(maps.Keys(pending)), 50) {
		if err := c.syncTypes(ctx, cal, state.Resources, pending, keys); err != nil {
			return SyncState{}, false, err
		}
	}
	// Some iCloud responses omit the RFC 6578 truncation marker. Follow
	// non-empty pages through the next token until the server is caught up.
	more = more || len(seen) > 0
	if more && report.Token == state.Token {
		return SyncState{}, false, errors.New("iCloud calendar sync token did not advance")
	}
	state.Token = report.Token
	return state, more, nil
}

// A component-only multiget keeps event descriptions out of the sync worker and
// distinguishes VEVENT objects from VTODO and other CalDAV object types.
func (c *Client) syncTypes(ctx context.Context, cal Calendar, resources map[string]Resource, pending map[string]*url.URL, keys []string) error {
	var query bytes.Buffer
	query.WriteString(`<C:calendar-multiget` + properties + `><D:prop><D:getetag/><C:calendar-data><C:comp name="VCALENDAR"><C:prop name="VERSION"/><C:comp name="VEVENT"><C:prop name="UID"/></C:comp></C:comp></C:calendar-data></D:prop>`)
	want := make(map[string]bool, len(keys))
	for _, key := range keys {
		want[key] = true
		query.WriteString("<D:href>")
		if err := xml.EscapeText(&query, []byte(pending[key].EscapedPath())); err != nil {
			return err
		}
		query.WriteString("</D:href>")
	}
	query.WriteString("</C:calendar-multiget>")
	rows, base, err := c.multi(ctx, "REPORT", cal.target, "", query.String())
	if err != nil {
		return err
	}
	for _, row := range rows {
		key, _, err := syncMember(c, cal, base, row.Href)
		if err != nil {
			return err
		}
		if !want[key] {
			return errors.New("unexpected resource in iCloud calendar multiget")
		}
		var data, etag string
		for _, p := range row.Properties {
			if !successful(p.Status) {
				continue
			}
			if p.Prop.Data != "" {
				data = p.Prop.Data
			}
			if p.Prop.ETag != "" {
				etag = p.Prop.ETag
			}
		}
		entry := resources[key]
		if entry.ETag != etag {
			return errors.New("iCloud calendar changed during synchronization")
		}
		doc, err := ical.NewDecoder(strings.NewReader(data)).Decode()
		if err != nil {
			return errors.New("invalid iCalendar data for synchronization")
		}
		entry.Event = slices.ContainsFunc(doc.Children, func(child *ical.Component) bool { return child.Name == "VEVENT" })
		resources[key] = entry
		delete(want, key)
	}
	if len(want) != 0 {
		return errors.New("incomplete iCloud calendar multiget")
	}
	return nil
}

func (before SyncState) Changes(next SyncState) []Change {
	var changes []Change
	for key, newResource := range next.Resources {
		if !newResource.Event {
			continue
		}
		old := before.Resources[key]
		if !old.Event {
			changes = append(changes, Change{key, "created"})
		} else if old.ETag != newResource.ETag {
			changes = append(changes, Change{key, "updated"})
		}
	}
	for key, old := range before.Resources {
		if old.Event && !next.Resources[key].Event {
			changes = append(changes, Change{key, "deleted"})
		}
	}
	slices.SortFunc(changes, func(a, b Change) int { return strings.Compare(a.EventID, b.EventID) })
	return changes
}
