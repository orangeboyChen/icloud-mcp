package calendar

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	ical "github.com/emersion/go-ical"
)

const (
	maxCalendarQueryResources   = 100
	maxCalendarQueryOccurrences = 1000
	maxCalendarPageSize         = 100
	icalDate                    = "20060102"
	icalLocal                   = "20060102T150405"
	icalUTC                     = icalLocal + "Z"
)

// Occurrence is a read projection. The revision always identifies the
// original calendar resource, which can contain an entire recurring series.
type Occurrence struct {
	Revision
	Instance
	ID       string    `json:"occurrence_id"`
	StartsAt time.Time `json:"start"`
	EndsAt   time.Time `json:"end"`
}

func (c *Client) list(ctx context.Context, in Range) ([]Occurrence, error) {
	if in.Start.IsZero() || !in.Start.Before(in.End) || in.End.Sub(in.Start) > 93*24*time.Hour ||
		in.Start.UTC().Year() < 1 || in.End.UTC().Year() > 9999 || len(in.Query) > 512 {
		return nil, errors.New("provide an ordered RFC3339 date range of at most 93 days and a query of at most 512 bytes")
	}
	loc, err := listingZone(in)
	if err != nil {
		return nil, err
	}
	cal, err := c.collection(ctx, in.CalendarID)
	if err != nil {
		return nil, err
	}
	query, err := occurrenceQuery(in, loc)
	if err != nil {
		return nil, err
	}
	rows, base, err := c.multi(ctx, "REPORT", cal.target, "1", query)
	if err != nil {
		return nil, err
	}
	if len(rows) > maxCalendarQueryResources {
		return nil, errors.New("over 100 iCloud event resources matched the date range; narrow the range")
	}
	result := make([]Occurrence, 0, len(rows))
	seen := make(map[string]bool)
	needle := strings.ToLower(in.Query)
	for _, row := range rows {
		key, _, err := syncMember(c, cal, base, row.Href)
		if err != nil {
			return nil, err
		}
		var props davProps
		for _, p := range row.Properties {
			if !successful(p.Status) {
				continue
			}
			if p.Prop.Data != "" {
				props.Data = p.Prop.Data
			}
			if p.Prop.ETag != "" {
				props.ETag = p.Prop.ETag
			}
		}
		if !etagPattern.MatchString(props.ETag) {
			return nil, errors.New("iCloud returned an event without a strong ETag")
		}
		event, doc, err := decodeCalendarEvent(Revision{Lookup{cal.ID, key}, props.ETag}, props.Data)
		if err != nil {
			return nil, err
		}
		for _, child := range doc.Children {
			p := child.Props
			if child.Name == "VEVENT" && (p.Get("RRULE") != nil || p.Get("EXRULE") != nil || p.Get("EXDATE") != nil || p.Get("RDATE") != nil) {
				return nil, errors.New("iCloud did not expand the event recurrence")
			}
		}
		for _, instance := range event.Instances {
			if strings.EqualFold(instance.Status, "CANCELLED") {
				continue
			}
			start, end, err := occurrenceTimes(instance, loc)
			if err != nil {
				return nil, err
			}
			// Events without a duration are instants with an inclusive start.
			if !start.Before(in.End) || (start.Equal(end) && start.Before(in.Start)) || (!start.Equal(end) && !end.After(in.Start)) {
				continue
			}
			if !strings.Contains(strings.ToLower(instance.Title+"\n"+instance.Description+"\n"+instance.Location), needle) {
				continue
			}
			sum := sha256.Sum256([]byte(cal.ID + ":" + key + ":" + instance.RecurrenceID))
			identifier := fmt.Sprintf("%x", sum)
			if seen[identifier] {
				return nil, errors.New("iCloud returned a duplicate event occurrence")
			}
			seen[identifier] = true
			result = append(result, Occurrence{event.Revision, instance, identifier, start.UTC(), end.UTC()})
			if len(result) > maxCalendarQueryOccurrences {
				return nil, errors.New("over 1000 iCloud event occurrences matched the date range; narrow the range")
			}
		}
	}
	slices.SortFunc(result, func(a, b Occurrence) int {
		if order := a.StartsAt.Compare(b.StartsAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return result, nil
}

func listingZone(in Range) (*time.Location, error) {
	if in.Timezone == "" {
		_, offset := in.Start.Zone()
		return time.FixedZone("", offset), nil
	}
	loc, err := time.LoadLocation(in.Timezone)
	if err != nil || in.Timezone == "Local" {
		return nil, errors.New("invalid IANA listing timezone")
	}
	return loc, nil
}

func occurrenceQuery(in Range, loc *time.Location) (string, error) {
	start := in.Start.UTC().Truncate(time.Second)
	end := in.End.UTC()
	if end.Nanosecond() != 0 {
		end = end.Truncate(time.Second).Add(time.Second)
	}
	if end.Year() > 9999 {
		return "", errors.New("calendar range cannot be represented at whole-second resolution")
	}
	bounds := fmt.Sprintf(`start="%s" end="%s"`, start.Format(icalUTC), end.Format(icalUTC))
	var query strings.Builder
	fmt.Fprintf(&query, `<C:calendar-query%s><D:prop><D:getetag/><C:calendar-data><C:expand %s/></C:calendar-data></D:prop><C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:time-range %s/></C:comp-filter></C:comp-filter></C:filter><C:timezone>`, properties, bounds, bounds)
	if err := xml.EscapeText(&query, []byte(queryTimezone(start, end, loc))); err != nil {
		return "", err
	}
	query.WriteString("</C:timezone></C:calendar-query>")
	return query.String(), nil
}

// The query and the local overlap check use the same rules for dates and
// floating times. Zoned series are expanded by the server in their own zone.
func queryTimezone(start, end time.Time, loc *time.Location) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//icloud-mcp//EN\r\nBEGIN:VTIMEZONE\r\nTZID:icloud-mcp-query\r\n")
	at := start.AddDate(-1, 0, 0).In(loc)
	if at.Year() < 1 {
		at = time.Date(1, 1, 2, 0, 0, 0, 0, loc)
	}
	_, previous := at.Zone()
	for {
		kind := "STANDARD"
		if at.IsDST() {
			kind = "DAYLIGHT"
		}
		_, offset := at.Zone()
		wall := at.UTC().Add(time.Duration(previous) * time.Second).Format(icalLocal)
		fmt.Fprintf(&b, "BEGIN:%s\r\nDTSTART:%s\r\nTZOFFSETFROM:%s\r\nTZOFFSETTO:%s\r\nEND:%s\r\n",
			kind, wall, offsetValue(previous), offsetValue(offset), kind)
		_, transition := at.ZoneBounds()
		if transition.IsZero() || transition.Year() > 9999 || transition.After(end.AddDate(1, 0, 0)) {
			break
		}
		at, previous = transition.In(loc), offset
		// Some zones have synthetic year-end bounds. Ensure the walk moves
		// past a bound that refers to the same instant.
		if _, bound := at.ZoneBounds(); !bound.IsZero() && !bound.After(at) {
			at = at.Add(time.Hour)
		}
	}
	b.WriteString("END:VTIMEZONE\r\nEND:VCALENDAR\r\n")
	return b.String()
}

func offsetValue(seconds int) string {
	sign := "+"
	if seconds < 0 {
		sign, seconds = "-", -seconds
	}
	value := fmt.Sprintf("%s%02d%02d", sign, seconds/3600, seconds/60%60)
	if seconds%60 != 0 {
		value += fmt.Sprintf("%02d", seconds%60)
	}
	return value
}

func occurrenceTimes(in Instance, loc *time.Location) (time.Time, time.Time, error) {
	start, err := occurrenceTime(in.Start, in.Timezone, loc)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end := start
	switch {
	case in.End != "":
		end, err = occurrenceTime(in.End, in.EndTimezone, loc)
	case in.Duration != "":
		end, err = durationEnd(start, in.Start, in.Duration)
	case in.AllDay:
		end, err = addOccurrenceDays(start, in.Start, 1)
	}
	if err != nil || end.Before(start) || end.Year() > 9999 {
		return time.Time{}, time.Time{}, errors.New("invalid end of iCloud event occurrence")
	}
	return start, end, nil
}

func occurrenceTime(value, tzid string, loc *time.Location) (time.Time, error) {
	layout := icalLocal
	switch {
	case strings.HasSuffix(value, "Z"):
		layout, loc = icalUTC, time.UTC
	case len(value) == len(icalDate):
		layout = icalDate
	case tzid != "":
		var err error
		loc, err = time.LoadLocation(tzid)
		if err != nil || tzid == "Local" {
			return time.Time{}, errors.New("unrecognized timezone in iCloud event occurrence")
		}
	}
	wall, err := time.Parse(layout, value)
	if err != nil || wall.Year() < 1 {
		return time.Time{}, errors.New("invalid date of iCloud event occurrence")
	}
	initial := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, loc)
	return resolveWallTime(wall, initial), nil
}

// RFC 5545 uses the first occurrence of ambiguous wall times and the offset
// before a gap for nonexistent wall times.
func resolveWallTime(wall, initial time.Time) time.Time {
	zoneStart, zoneEnd := initial.ZoneBounds()
	candidates := []time.Time{initial}
	if !zoneStart.IsZero() {
		candidates = append(candidates, zoneStart.Add(-time.Second))
	}
	if !zoneEnd.IsZero() {
		candidates = append(candidates, zoneEnd)
	}
	var exact, after time.Time
	var closest time.Duration
	for _, candidate := range candidates {
		_, offset := candidate.Zone()
		value := wall.Add(-time.Duration(offset) * time.Second).In(initial.Location())
		_, actual := value.Zone()
		difference := time.Duration(actual-offset) * time.Second
		if difference == 0 && (exact.IsZero() || value.Before(exact)) {
			exact = value
		}
		if difference > 0 && (after.IsZero() || difference < closest) {
			after, closest = value, difference
		}
	}
	if !exact.IsZero() {
		return exact
	}
	return after
}

func durationEnd(start time.Time, rawStart, value string) (time.Time, error) {
	p := ical.NewProp("DURATION")
	p.Value = value
	duration, err := p.Duration()
	if err != nil || duration < 0 {
		return time.Time{}, errors.New("invalid duration of iCloud event occurrence")
	}
	// Days and weeks are nominal local days. Time units remain exact seconds.
	date, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(strings.ToUpper(value), "+"), "P"), "T")
	if date == "" {
		return start.Add(duration), nil
	}
	days, err := strconv.Atoi(date[:len(date)-1])
	if err != nil || days < 0 || days > 100_000 {
		return time.Time{}, errors.New("invalid duration of iCloud event occurrence")
	}
	if strings.HasSuffix(date, "W") {
		days *= 7
	}
	if days > 100_000 {
		return time.Time{}, errors.New("invalid duration of iCloud event occurrence")
	}
	nominal := time.Duration(days) * 24 * time.Hour
	if nominal > duration {
		return time.Time{}, errors.New("invalid duration of iCloud event occurrence")
	}
	day, err := addOccurrenceDays(start, rawStart, days)
	return day.Add(duration - nominal), err
}

func addOccurrenceDays(start time.Time, raw string, days int) (time.Time, error) {
	layout := icalLocal
	switch {
	case len(raw) == len(icalDate):
		layout = icalDate
	case strings.HasSuffix(raw, "Z"):
		layout = icalUTC
	}
	wall, err := time.Parse(layout, raw)
	if err != nil {
		return time.Time{}, err
	}
	wall = wall.AddDate(0, 0, days)
	return occurrenceTime(wall.Format(layout), "", start.Location())
}
