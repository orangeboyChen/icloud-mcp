package calendar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode/utf8"

	ical "github.com/emersion/go-ical"
)

type Lookup struct {
	CalendarID string `json:"calendar_id"`
	EventID    string `json:"event_id"`
}

type Revision struct {
	Lookup
	ETag string `json:"etag" jsonschema:"Exact version returned by get_event or list_events"`
}

type Range struct {
	CalendarID string    `json:"calendar_id"`
	Start      time.Time `json:"start" jsonschema:"Inclusive RFC3339 start"`
	End        time.Time `json:"end" jsonschema:"Exclusive RFC3339 end within 93 days of start"`
	Query      string    `json:"query,omitempty"`
}

type Dates struct {
	Start    string `json:"start" jsonschema:"RFC3339 with offset or YYYY-MM-DD for an all-day event"`
	End      string `json:"end" jsonschema:"RFC3339 with offset or exclusive YYYY-MM-DD for an all-day event"`
	AllDay   bool   `json:"all_day,omitempty"`
	Timezone string `json:"timezone,omitempty" jsonschema:"Optional IANA zone for validating the offsets of a timed event"`
}

type Fields struct {
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	Location    *string `json:"location,omitempty"`
	Dates       *Dates  `json:"dates,omitempty"`
	Reminder    *int    `json:"reminder_minutes,omitempty" jsonschema:"Minutes before the event, or -1 to clear display reminders"`
}

type Create struct {
	CalendarID string `json:"calendar_id"`
	RequestID  string `json:"request_id" jsonschema:"Unique opaque key for this creation. Reuse on retry"`
	Fields
}

type Update struct {
	Revision
	Fields
}

type Event struct {
	Revision
	Instances         []Instance `json:"components"`
	Recurring         bool       `json:"recurring"`
	ManagedScheduling bool       `json:"managed_scheduling"`
}

type Instance struct {
	UID             string   `json:"uid"`
	Title           string   `json:"title"`
	Description     string   `json:"description,omitempty"`
	Location        string   `json:"location,omitempty"`
	Start           string   `json:"start_ical,omitempty"`
	End             string   `json:"end_ical,omitempty"`
	Duration        string   `json:"duration_ical,omitempty"`
	Timezone        string   `json:"timezone,omitempty"`
	EndTimezone     string   `json:"end_timezone,omitempty"`
	AllDay          bool     `json:"all_day"`
	Rule            string   `json:"rrule,omitempty"`
	RecurrenceID    string   `json:"recurrence_id,omitempty"`
	Status          string   `json:"status,omitempty"`
	ExceptionDates  []string `json:"exdates,omitempty"`
	RecurrenceDates []string `json:"rdates,omitempty"`
	Reminders       []string `json:"display_triggers,omitempty"`
}

var etagPattern = regexp.MustCompile(`^"[!#-~]{1,512}"$`)
var requestIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,128}$`)

func parseEvent(ref Revision, raw string) (Event, *ical.Calendar, error) {
	decoder := ical.NewDecoder(strings.NewReader(raw))
	cal, err := decoder.Decode()
	if err != nil {
		return Event{}, nil, errors.New("invalid iCalendar event from iCloud")
	}
	if _, err := decoder.Decode(); !errors.Is(err, io.EOF) {
		return Event{}, nil, errors.New("iCloud returned unexpected data after the event")
	}
	event := Event{Revision: ref, ManagedScheduling: cal.Props.Get("METHOD") != nil}
	for _, child := range cal.Children {
		if child.Name != "VEVENT" {
			continue
		}
		p := child.Props
		value := func(name string) string {
			if prop := p.Get(name); prop != nil {
				return prop.Value
			}
			return ""
		}
		title, _ := p.Text("SUMMARY")
		desc, _ := p.Text("DESCRIPTION")
		location, _ := p.Text("LOCATION")
		instance := Instance{UID: value("UID"), Title: title, Description: desc, Location: location, Start: value("DTSTART"), End: value("DTEND"),
			Duration: value("DURATION"), Rule: value("RRULE"), RecurrenceID: value("RECURRENCE-ID"), Status: value("STATUS")}
		if start := p.Get("DTSTART"); start != nil {
			instance.AllDay = start.ValueType() == ical.ValueDate
			instance.Timezone = start.Params.Get("TZID")
		}
		if end := p.Get("DTEND"); end != nil {
			instance.EndTimezone = end.Params.Get("TZID")
		}
		for _, prop := range p.Values("EXDATE") {
			instance.ExceptionDates = append(instance.ExceptionDates, prop.Value)
		}
		for _, prop := range p.Values("RDATE") {
			instance.RecurrenceDates = append(instance.RecurrenceDates, prop.Value)
		}
		for _, alarm := range child.Children {
			if action := alarm.Props.Get("ACTION"); alarm.Name == "VALARM" && action != nil && strings.EqualFold(action.Value, "DISPLAY") {
				if trigger := alarm.Props.Get("TRIGGER"); trigger != nil {
					instance.Reminders = append(instance.Reminders, trigger.Value)
				}
			}
		}
		event.Recurring = event.Recurring || p.Get("RRULE") != nil || p.Get("RDATE") != nil || p.Get("EXDATE") != nil || p.Get("EXRULE") != nil || p.Get("RECURRENCE-ID") != nil
		event.ManagedScheduling = event.ManagedScheduling || p.Get("ATTENDEE") != nil || p.Get("ORGANIZER") != nil
		event.Instances = append(event.Instances, instance)
	}
	if len(event.Instances) == 0 {
		return Event{}, nil, errors.New("iCloud calendar resource contains no event")
	}
	event.Recurring = event.Recurring || len(event.Instances) > 1
	return event, cal, nil
}

func (c *Client) list(ctx context.Context, in Range) ([]Event, error) {
	if in.Start.IsZero() || !in.Start.Before(in.End) || in.End.Sub(in.Start) > 93*24*time.Hour || len(in.Query) > 512 {
		return nil, errors.New("provide an ordered RFC3339 date range of at most 93 days and a query of at most 512 bytes")
	}
	cal, err := c.collection(ctx, in.CalendarID)
	if err != nil {
		return nil, err
	}
	const layout = "20060102T150405Z"
	query := fmt.Sprintf(`<C:calendar-query%s><D:prop><D:getetag/><C:calendar-data/></D:prop><C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT"><C:time-range start="%s" end="%s"/></C:comp-filter></C:comp-filter></C:filter></C:calendar-query>`,
		properties, in.Start.UTC().Format(layout), in.End.UTC().Format(layout))
	rows, base, err := c.multi(ctx, "REPORT", cal.target, "1", query)
	if err != nil {
		return nil, err
	}
	if len(rows) > 100 {
		return nil, errors.New("over 100 iCloud events matched the date range; narrow the range")
	}
	result := make([]Event, 0, len(rows))
	for _, row := range rows {
		target, err := c.href(base, row.Href)
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(target.Path, cal.target.Path)
		expected, err := eventTarget(cal, name)
		if err != nil || *expected != *target {
			return nil, errors.New("iCloud returned an event outside its calendar")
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
		event, _, err := parseEvent(Revision{Lookup{cal.ID, id(name)}, props.ETag}, props.Data)
		if err != nil {
			return nil, err
		}
		for _, instance := range event.Instances {
			if strings.Contains(strings.ToLower(instance.Title+"\n"+instance.Description+"\n"+instance.Location), strings.ToLower(in.Query)) {
				result = append(result, event)
				break
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].EventID < result[j].EventID })
	return result, nil
}

func targetForLookup(cal Calendar, lookup Lookup) (*url.URL, error) {
	if len(lookup.EventID) > 1400 {
		return nil, errors.New("invalid calendar event ID")
	}
	name, err := base64.RawURLEncoding.Strict().DecodeString(lookup.EventID)
	if err != nil {
		return nil, errors.New("invalid calendar event ID")
	}
	return eventTarget(cal, string(name))
}

func (c *Client) read(ctx context.Context, target *url.URL, lookup Lookup) (Event, *ical.Calendar, error) {
	res, err := c.request(ctx, "GET", target, "", nil)
	if err != nil {
		return Event{}, nil, err
	}
	return parseEvent(Revision{lookup, res.header.Get("ETag")}, string(res.body))
}

func (c *Client) get(ctx context.Context, in Lookup) (Event, error) {
	cal, err := c.collection(ctx, in.CalendarID)
	if err != nil {
		return Event{}, err
	}
	target, err := targetForLookup(cal, in)
	if err != nil {
		return Event{}, err
	}
	event, _, err := c.read(ctx, target, in)
	return event, err
}

func setDates(p ical.Props, dates Dates) error {
	layout := time.RFC3339
	if dates.AllDay {
		layout = time.DateOnly
	}
	start, first := time.Parse(layout, dates.Start)
	end, second := time.Parse(layout, dates.End)
	if first != nil || second != nil || !start.Before(end) || start.Year() < 1 || end.Year() > 9999 ||
		start.Nanosecond() != 0 || end.Nanosecond() != 0 || (dates.AllDay && dates.Timezone != "") {
		return errors.New("invalid event dates; use whole seconds or exclusive all-day dates")
	}
	if dates.Timezone != "" {
		loc, err := time.LoadLocation(dates.Timezone)
		if err != nil || dates.Timezone == "Local" {
			return errors.New("invalid IANA timezone")
		}
		for _, t := range []time.Time{start, end} {
			_, provided := t.Zone()
			_, actual := t.In(loc).Zone()
			if provided != actual {
				return errors.New("date offset does not match the timezone, including daylight saving time")
			}
		}
	}
	p.Del("DURATION")
	if dates.AllDay {
		p.SetDate("DTSTART", start)
		p.SetDate("DTEND", end)
	} else {
		p.SetDateTime("DTSTART", start.UTC())
		p.SetDateTime("DTEND", end.UTC())
	}
	return nil
}

func applyFields(component *ical.Component, fields Fields) error {
	for _, field := range []struct {
		name  string
		value *string
	}{{"SUMMARY", fields.Title}, {"DESCRIPTION", fields.Description}, {"LOCATION", fields.Location}} {
		if field.value == nil {
			continue
		}
		value := strings.ReplaceAll(*field.value, "\r\n", "\n")
		if !utf8.ValidString(value) || len(value) > 16384 || strings.ContainsAny(value, "\r\x00") || (field.name == "SUMMARY" && strings.TrimSpace(value) == "") {
			return errors.New("invalid calendar event text")
		}
		component.Props.SetText(field.name, value)
	}
	if fields.Dates != nil {
		if err := setDates(component.Props, *fields.Dates); err != nil {
			return err
		}
	}
	if fields.Reminder != nil {
		minutes := *fields.Reminder
		if minutes < -1 || minutes > 40320 {
			return errors.New("reminder must be -1 or between 0 and 40320 minutes")
		}
		children := component.Children[:0]
		for _, child := range component.Children {
			if action := child.Props.Get("ACTION"); child.Name == "VALARM" && action != nil && strings.EqualFold(action.Value, "DISPLAY") {
				continue
			}
			children = append(children, child)
		}
		component.Children = children
		if minutes >= 0 {
			alarm := ical.NewComponent("VALARM")
			action := ical.NewProp("ACTION")
			action.Value = "DISPLAY"
			alarm.Props.Set(action)
			alarm.Props.SetText("DESCRIPTION", "Event reminder")
			trigger := ical.NewProp("TRIGGER")
			trigger.SetDuration(-time.Duration(minutes) * time.Minute)
			alarm.Props.Set(trigger)
			component.Children = append(component.Children, alarm)
		}
	}
	return nil
}

// Fold encoded lines at 75 octets without splitting UTF-8 characters.
func fold(data string) string {
	var out strings.Builder
	for _, line := range strings.Split(strings.TrimSuffix(data, "\r\n"), "\r\n") {
		for len(line) > 75 {
			end := 75
			for !utf8.RuneStart(line[end]) {
				end--
			}
			out.WriteString(line[:end])
			out.WriteString("\r\n")
			line = " " + line[end:]
		}
		out.WriteString(line)
		out.WriteString("\r\n")
	}
	return out.String()
}

func (c *Client) put(ctx context.Context, target *url.URL, cal *ical.Calendar, in Lookup, condition, value string) (Revision, error) {
	var body bytes.Buffer
	if ical.NewEncoder(&body).Encode(cal) != nil {
		return Revision{}, errors.New("cannot encode the iCalendar event")
	}
	res, err := c.request(ctx, "PUT", target, fold(body.String()), http.Header{"Content-Type": {"text/calendar; charset=utf-8"}, condition: {value}, "Schedule-Reply": {"F"}})
	if err != nil {
		return Revision{}, err
	}
	return Revision{in, res.header.Get("ETag")}, nil
}

func (c *Client) create(ctx context.Context, in Create) (Revision, error) {
	if in.Title == nil || in.Dates == nil || !requestIDPattern.MatchString(in.RequestID) {
		return Revision{}, errors.New("title, dates and a unique request_id of 16 to 128 letters, digits, hyphens or underscores are required")
	}
	cal, err := c.collection(ctx, in.CalendarID)
	if err != nil {
		return Revision{}, err
	}
	if !cal.CanCreate {
		return Revision{}, errors.New("calendar does not grant create permission")
	}
	uid := fmt.Sprintf("%x@icloud-mcp", sha256.Sum256([]byte(cal.ID+":"+in.RequestID)))
	name := uid + ".ics"
	target, err := eventTarget(cal, name)
	if err != nil {
		return Revision{}, err
	}
	doc := ical.NewCalendar()
	doc.Props.SetText("VERSION", "2.0")
	doc.Props.SetText("PRODID", "-//icloud-mcp//Calendar//EN")
	child := ical.NewComponent("VEVENT")
	child.Props.SetText("UID", uid)
	child.Props.SetDateTime("DTSTAMP", time.Now().UTC())
	if err := applyFields(child, in.Fields); err != nil {
		return Revision{}, err
	}
	doc.Children = []*ical.Component{child}
	return c.put(ctx, target, doc, Lookup{cal.ID, id(name)}, "If-None-Match", "*")
}

func (c *Client) mutate(ctx context.Context, in Revision, fields *Fields) (Revision, error) {
	if !etagPattern.MatchString(in.ETag) {
		return Revision{}, errors.New("a strong event ETag is required; get the event first")
	}
	cal, err := c.collection(ctx, in.CalendarID)
	if err != nil {
		return Revision{}, err
	}
	if (fields == nil && !cal.CanDelete) || (fields != nil && !cal.CanUpdate) {
		return Revision{}, errors.New("calendar does not grant permission for this change")
	}
	target, err := targetForLookup(cal, in.Lookup)
	if err != nil {
		return Revision{}, err
	}
	event, doc, err := c.read(ctx, target, in.Lookup)
	if err != nil {
		return Revision{}, err
	}
	if event.ETag != in.ETag {
		return Revision{}, errors.New("iCloud calendar conflict; refresh the event before retrying")
	}
	if event.Recurring || event.ManagedScheduling {
		return Revision{}, errors.New("editing or deleting recurring events and events with scheduling participants is unsupported")
	}
	for _, child := range doc.Children {
		if child.Name != "VEVENT" && child.Name != "VTIMEZONE" {
			return Revision{}, errors.New("unsupported iCalendar component in event resource")
		}
		if child.Name == "VEVENT" {
			for _, nested := range child.Children {
				action := nested.Props.Get("ACTION")
				if nested.Name != "VALARM" || action == nil || (!strings.EqualFold(action.Value, "DISPLAY") && !strings.EqualFold(action.Value, "AUDIO")) || nested.Props.Get("ATTENDEE") != nil {
					return Revision{}, errors.New("unsupported alarm or scheduling component in event resource")
				}
			}
			if fields != nil {
				if err := applyFields(child, *fields); err != nil {
					return Revision{}, err
				}
				child.Props.SetDateTime("DTSTAMP", time.Now().UTC())
			}
		}
	}
	if fields != nil {
		return c.put(ctx, target, doc, in.Lookup, "If-Match", in.ETag)
	}
	_, err = c.request(ctx, "DELETE", target, "", http.Header{"If-Match": {in.ETag}, "Schedule-Reply": {"F"}})
	return in, err
}
