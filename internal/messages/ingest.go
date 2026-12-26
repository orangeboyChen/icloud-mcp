package messages

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// maxRows bounds each POST before storage or outbox fan-out.
const maxRows = 2000

var errIdentity = errors.New("missing_identity")
var errInvalid = errors.New("invalid batch")

// One timeline per deployment. The Shortcut has no reliable per-device identifier.
// Message stores the first accepted fields for a stable message ID. Overlap does not overwrite a row.
type Message struct {
	BatchID int64  `gorm:"index" json:"batch_id,omitempty"`
	Peer    string `json:"peer,omitempty" gorm:"-" jsonschema:"Direct conversation handle when available. Does not establish authorship."`
	ID      string `gorm:"primaryKey" json:"id"`
	// ReimportID records the current fallback digest for messages whose published
	// primary key predates rename-safe grouping. Keep existing MCP and event IDs.
	ReimportID string `gorm:"index" json:"-"`
	Fields     `gorm:"embedded"`
}

// Fields contains only values exported by the phone. Missing metadata stays missing.
type Fields struct {
	SourceID       string         `json:"source_id,omitempty"`
	Date           *time.Time     `gorm:"index:timeline,sort:desc" json:"date"`
	Sender         string         `json:"sender,omitempty"`
	ConversationID string         `gorm:"index" json:"conversation_id,omitempty"`
	Service        string         `json:"service"`
	Direction      string         `json:"direction"`
	Body           string         `json:"body"`
	Properties     map[string]any `json:"properties,omitempty" gorm:"type:jsonb;serializer:json"`
}

// The singleton serializes imports. Through is only a legacy-compatible event baseline marker.
type checkpoint struct {
	LastBatch       int64
	GroupingVersion int
	ID              int `gorm:"primaryKey;autoIncrement:false"`
	Through         time.Time
}

// window is a short-lived, signed date range bound to the ingest key.
type window struct {
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
	Token string    `json:"window"`
}

// batch accepts a native historical array or the Shortcut JSON-lines envelope.
type batch struct {
	Window   string   `json:"window"`
	Messages []Fields `json:"messages"`
	Records  *string  `json:"records"`
	End      string   `json:"end,omitempty"`
	Total    string   `json:"total,omitempty"`
	Count    string   `json:"count,omitempty"`
}

// receipt binds an idempotency key to a payload digest and the original result counts.
type receipt struct {
	BatchID     int64     `json:"batch_id,omitempty"`
	Key         string    `gorm:"primaryKey" json:"-"`
	Digest      string    `json:"-"`
	Received    int       `json:"received"`
	Inserted    int       `json:"inserted"`
	Parsed      int       `json:"parsed"`
	MissingBody int       `json:"missing_body"`
	MissingDate int       `json:"missing_date"`
	Ignored     int       `json:"ignored"`
	Pending     bool      `json:"pending,omitempty"`
	CreatedAt   time.Time `json:"-"`
}

// store shares the message database and, when enabled, the transactional outbox.
type store struct {
	db     *gorm.DB
	events *events
	key    string
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func normalize(f Fields) (Message, error) {
	if err := project(&f); err != nil {
		return Message{}, err
	}
	if f.Service == "" {
		f.Service = "unknown"
	}
	if f.Direction == "" {
		f.Direction = "unknown"
	}
	switch f.Service {
	case "SMS", "iMessage", "RCS", "MMS", "unknown":
	default:
		return Message{}, errors.New("service")
	}
	switch f.Direction {
	case "incoming", "outgoing", "unknown":
	default:
		return Message{}, errors.New("direction")
	}
	if len(f.Body) > 128<<10 || len(f.Sender) > 1024 || len(f.ConversationID) > 1024 || len(f.SourceID) > 512 ||
		strings.ContainsAny(f.Body+f.Sender+f.ConversationID+f.SourceID, "\x00") {
		return Message{}, errors.New("field_size_or_nul")
	}
	var identity []byte
	if f.Date != nil {
		t := f.Date.UTC().Truncate(time.Microsecond)
		if t.Year() < 1970 || t.Year() > 9999 {
			return Message{}, errors.New("date_range")
		}
		f.Date = &t
	}
	if f.SourceID != "" {
		identity = []byte("source:" + f.SourceID)
	} else {
		// A bare timestamp or contact cannot distinguish two observations.
		hasPeer := f.Sender != "" || f.ConversationID != ""
		stable := f
		// Keep existing IDs independent of mutable recipient lists and read state.
		stable.Properties = nil
		if f.Date == nil {
			if f.Body == "" || !hasPeer {
				return Message{}, errIdentity
			}
		} else if f.Body == "" {
			stable.Properties = mediaIdentity(f.Properties)
			if !hasPeer && len(stable.Properties) == 0 {
				return Message{}, errIdentity
			}
		}
		identity, _ = json.Marshal(stable)
	}
	return Message{ID: "msg_" + digest(identity), Fields: f}, nil
}

// Read the indexed maximum non-future date, including the boundary on retries.
func (s *store) window(ctx context.Context, now time.Time) (window, error) {
	end := now.UTC().Truncate(time.Microsecond)
	var latest Message
	err := s.db.WithContext(ctx).Select("date").Where("date <= ?", end).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "date"}, Desc: true}).Limit(1).Find(&latest).Error
	if err != nil {
		return window{}, err
	}
	from := time.Unix(0, 0).UTC()
	if latest.Date != nil {
		from = latest.Date.UTC()
	}
	raw := "us." + strconv.FormatInt(from.UnixMicro(), 10) + "." + strconv.FormatInt(end.UnixMicro(), 10)
	return window{from, end, raw + "." + s.sign(raw)}, nil
}

// sign prevents a caller from changing a returned date range before upload.
func (s *store) sign(value string) string {
	mac := hmac.New(sha256.New, []byte(s.key))
	io.WriteString(mac, "messages.window."+value)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *store) bounds(token string) (window, error) {
	if token == "" {
		return window{}, nil
	}
	parts := strings.Split(token, ".")
	if len(parts) == 4 && parts[0] == "us" && hmac.Equal([]byte(parts[3]), []byte(s.sign(strings.Join(parts[:3], ".")))) {
		start, _ := strconv.ParseInt(parts[1], 10, 64)
		end, _ := strconv.ParseInt(parts[2], 10, 64)
		return window{time.UnixMicro(start).UTC(), time.UnixMicro(end).UTC(), token}, nil
	}
	// Accept in-flight second-resolution uploads during a rolling upgrade.
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(s.sign(parts[0]+"."+parts[1]))) {
		return window{}, errInvalid
	}
	start, _ := strconv.ParseInt(parts[0], 10, 64)
	end, _ := strconv.ParseInt(parts[1], 10, 64)
	return window{time.Unix(start, 0).UTC(), time.Unix(end, 0).UTC(), token}, nil
}

// Only server-defined categories and one-based item positions cross the trust boundary.
func invalid(reason string, index int) error {
	if index > 0 {
		return fmt.Errorf("%w: %s item=%d", errInvalid, reason, index)
	}
	return fmt.Errorf("%w: %s", errInvalid, reason)
}

func decodeStrict(data []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errInvalid
	}
	return nil
}

type wireBatch struct {
	Window     string
	Messages   []json.RawMessage
	Records    *string
	Count      json.RawMessage
	End, Total string
}

func readBatch(raw []byte) (wireBatch, error) {
	var b wireBatch
	if !utf8.Valid(raw) {
		return b, invalid("utf8", 0)
	}
	if !json.Valid(raw) {
		return b, invalid("envelope_json", 0)
	}
	if decodeStrict(raw, &b) != nil {
		return b, invalid("envelope_fields", 0)
	}
	return b, nil
}

func (b *wireBatch) rows(w window) ([]Message, error) {
	count := string(b.Count)
	if strings.HasPrefix(count, `"`) {
		var value string
		_ = json.Unmarshal(b.Count, &value)
		count = value
	}
	if w.Token != "" && count == "0" && b.Records == nil && b.Messages == nil {
		b.Messages = []json.RawMessage{}
	}
	if (b.Records == nil) == (b.Messages == nil) {
		return nil, invalid("expected_records_or_messages", 0)
	}
	if b.Records != nil {
		rows := json.NewDecoder(strings.NewReader(*b.Records))
		for {
			var record json.RawMessage
			err := rows.Decode(&record)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, invalid("record_json", len(b.Messages)+1)
			}
			if len(b.Messages) >= maxRows {
				return nil, invalid("row_limit", 0)
			}
			b.Messages = append(b.Messages, record)
		}
	}
	n := len(b.Messages)
	if n > maxRows {
		return nil, invalid("row_limit", 0)
	}
	if (b.Records != nil || b.Count != nil) && count != strconv.Itoa(n) {
		return nil, invalid("count_mismatch", 0)
	}
	result := make([]Message, 0, n)
	for i, data := range b.Messages {
		var f Fields
		// Shadow only date so an empty Text value never reaches time.Time.UnmarshalJSON.
		item := struct {
			*Fields
			Date       *string         `json:"date"`
			Properties json.RawMessage `json:"properties"`
		}{Fields: &f}
		if data[0] != '{' {
			return nil, invalid("record_object", i+1)
		}
		if err := decodeStrict(data, &item); err != nil {
			var fieldErr *json.UnmarshalTypeError
			if errors.As(err, &fieldErr) {
				switch strings.ToLower(fieldErr.Field) {
				case "date", "body", "conversation_id", "sender", "source_id", "direction", "service":
					return nil, invalid("field_type_"+strings.ToLower(fieldErr.Field), i+1)
				}
			}
			return nil, invalid("record_fields", i+1)
		}
		if len(item.Properties) > 0 {
			props, err := metadata(item.Properties)
			if err != nil {
				var flag invalidFlag
				if errors.As(err, &flag) {
					return nil, invalid(flag.Error(), i+1)
				}
				return nil, invalid("properties", i+1)
			}
			f.Properties = props
		}
		if item.Date != nil && *item.Date != "" {
			date, err := time.Parse(time.RFC3339Nano, *item.Date)
			if err != nil {
				return nil, invalid("date_format", i+1)
			}
			f.Date = &date
		}
		if w.Token != "" && f.Date != nil && (f.Date.Before(w.From) || f.Date.After(w.Until)) {
			return nil, invalid("date_outside_window", i+1)
		}
		row, err := normalize(f)
		if err != nil {
			if errors.Is(err, errIdentity) && (w.Token != "" || b.Records != nil) {
				continue
			}
			return nil, invalid(err.Error(), i+1)
		}
		result = append(result, row)
	}
	return result, nil
}

var errConflict = errors.New("request id reused")

func (r *receipt) measure(rows []Message) {
	for _, row := range rows {
		if row.Date == nil {
			r.MissingDate++
		}
		if row.Body == "" {
			r.MissingBody++
		}
	}
}

// save commits new rows, any event jobs, the receipt and the live checkpoint atomically.
func (s *store) save(ctx context.Context, raw []byte, requestID string) (receipt, error) {
	if len(requestID) > 128 {
		return receipt{}, invalid("idempotency_key_length", 0)
	}
	envelope, err := readBatch(raw)
	if err != nil {
		return receipt{}, err
	}
	w, err := s.bounds(envelope.Window)
	if err != nil {
		return receipt{}, invalid("window_signature", 0)
	}
	rows, err := envelope.rows(w)
	if err != nil {
		return receipt{}, err
	}
	hash := digest(raw)
	key := "body:" + hash
	if requestID != "" {
		key = "request:" + digest([]byte(requestID))
	}
	result := receipt{Key: key, Digest: hash, Received: len(rows), Parsed: len(envelope.Messages), Ignored: len(envelope.Messages) - len(rows)}
	result.measure(rows)
	slog.Info("batch validated", "missing_body", result.MissingBody, "missing_date", result.MissingDate, "parsed", result.Parsed, "accepted", result.Received, "ignored", result.Ignored)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock the timeline so concurrent bootstrap uploads agree on the baseline.
		var state checkpoint
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&state, 1).Error; err != nil {
			return err
		}
		var prior receipt
		if err := tx.Where("key = ?", key).Find(&prior).Error; err != nil {
			return err
		}
		if prior.Key != "" {
			slog.Info("ingest replay", "replayed", true)
			if prior.Digest != hash {
				return errConflict
			}
			result = prior
			return nil
		}
		// The checkpoint lock orders commits across scans. A staged page never
		// publishes this number and a replay returns its saved receipt above.
		nextBatch := state.LastBatch + 1
		notify := s.events != nil && w.Token != "" && !state.Through.IsZero() && w.From.After(time.Unix(0, 0))
		commit := func(items []Message) error {
			if err := resolveReimports(tx, items); err != nil {
				return err
			}
			if w.Token != "" && w.From.Nanosecond() == 0 && !w.From.Equal(time.Unix(0, 0)) {
				if err := bindLegacySecond(tx, items, w.From); err != nil {
					return err
				}
			}
			var added []Message
			for _, row := range items {
				row.BatchID = nextBatch
				insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
				if insert.Error != nil {
					return insert.Error
				}
				if insert.RowsAffected > 0 {
					added = append(added, row)
				}
			}
			result.Inserted += len(added)
			if notify && len(added) > 0 {
				return s.events.enqueue(tx, added, time.Now().UTC())
			}
			return nil
		}
		if envelope.End != "" || envelope.Total != "" {
			if w.Token == "" {
				return invalid("page_window", 0)
			}
			end, err := strconv.Atoi(envelope.End)
			total, totalErr := strconv.Atoi(envelope.Total)
			if err != nil || totalErr != nil || end < result.Parsed || end > total || result.Parsed == 0 {
				return invalid("page_bounds", 0)
			}
			result.Pending = end < total
			if err := stage(tx, w.Token, rows, end, total, &result, commit); err != nil {
				return err
			}
		}
		if !result.Pending {
			if err := commit(rows); err != nil {
				return err
			}
			result.BatchID = nextBatch
			state.LastBatch = nextBatch
			if w.Token != "" && result.Inserted > 0 && state.Through.IsZero() {
				state.Through = w.Until
			}
			if err := tx.Model(&state).Select("LastBatch", "Through").Updates(&state).Error; err != nil {
				return err
			}
		}
		return tx.Create(&result).Error
	})
	return result, err
}

// ingest never logs or echoes message content. A success acknowledges committed state.
func (s *store) ingest(w http.ResponseWriter, r *http.Request) {
	slog.Info("ingest arrived")
	reject := func(status int, reason string) {
		slog.Warn("ingest rejected", "status", status, "reason", reason)
		http.Error(w, reason, status)
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		reject(415, "expected JSON")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			reject(413, "batch too large")
		} else {
			reject(400, "body_read_failed")
		}
		return
	}
	result, err := s.save(r.Context(), raw, r.Header.Get("Idempotency-Key"))
	switch {
	case errors.Is(err, errConflict):
		reject(409, "idempotency conflict")
	case errors.Is(err, errInvalid):
		reject(400, err.Error())
	case err != nil:
		reject(503, "storage unavailable")
	default:
		if !result.Pending {
			slog.Info("batch committed", "duplicates", result.Received-result.Inserted)
		}
		slog.Info("ingest result", "status", 200, "parsed", result.Parsed, "ignored", result.Ignored, "missing_body", result.MissingBody, "missing_date", result.MissingDate, "received", result.Received, "inserted", result.Inserted, "pending", result.Pending)
		respond(w, result, nil)
	}
}
