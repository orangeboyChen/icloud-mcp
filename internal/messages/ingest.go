package messages

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// maxRows bounds each scan before storage or outbox fan-out.
const maxRows = 2000

var errInvalid = errors.New("invalid import")

// One timeline per deployment. The Shortcut has no reliable per-device identifier.
// Message stores the first accepted fields for a stable message ID. Overlap does not overwrite a row.
type Message struct {
	ID     string `gorm:"primaryKey" json:"id"`
	Fields `gorm:"embedded"`
}

// Fields contains only values exported by the phone. Missing metadata stays missing.
type Fields struct {
	SourceID       string     `json:"source_id,omitempty"`
	Date           *time.Time `gorm:"index:timeline,sort:desc" json:"date"`
	Sender         string     `json:"sender,omitempty"`
	ConversationID string     `gorm:"index" json:"conversation_id,omitempty"`
	Service        string     `json:"service"`
	Direction      string     `json:"direction"`
	Body           string     `json:"body"`
}

// checkpoint holds the greatest fully acknowledged live phone window for this timeline.
type checkpoint struct {
	ID      int `gorm:"primaryKey;autoIncrement:false"`
	Through time.Time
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
	Count    string   `json:"count"`
}

// receipt binds an idempotency key to a payload digest and the original result counts.
type receipt struct {
	Key       string    `gorm:"primaryKey" json:"-"`
	Digest    string    `json:"-"`
	Received  int       `json:"received"`
	Inserted  int       `json:"inserted"`
	CreatedAt time.Time `json:"-"`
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
	if f.Service == "" {
		f.Service = "unknown"
	}
	if f.Direction == "" {
		f.Direction = "unknown"
	}
	switch f.Service {
	case "SMS", "iMessage", "RCS", "MMS", "unknown":
	default:
		return Message{}, errInvalid
	}
	switch f.Direction {
	case "incoming", "outgoing", "unknown":
	default:
		return Message{}, errInvalid
	}
	if len(f.Body) > 128<<10 || len(f.Sender) > 1024 || len(f.ConversationID) > 1024 || len(f.SourceID) > 512 ||
		strings.ContainsAny(f.Body+f.Sender+f.ConversationID+f.SourceID, "\x00") {
		return Message{}, errInvalid
	}
	var identity []byte
	if f.Date != nil {
		t := f.Date.UTC().Truncate(time.Microsecond)
		if t.Year() < 1970 || t.Year() > 9999 {
			return Message{}, errInvalid
		}
		f.Date = &t
	}
	if f.SourceID != "" {
		identity = []byte("source:" + f.SourceID)
	} else {
		if f.Date == nil || f.Body == "" {
			return Message{}, errInvalid
		}
		identity, _ = json.Marshal(f)
	}
	return Message{ID: "msg_" + digest(identity), Fields: f}, nil
}

// An authenticated window prevents an arbitrary backfill from advancing a phone's watermark.
// window overlaps the previous successful end by two hours and advances by at most one day.
func (s *store) window(ctx context.Context, now time.Time) (window, error) {
	var state checkpoint
	if err := s.db.WithContext(ctx).Where("id = 1").Find(&state).Error; err != nil {
		return window{}, err
	}
	end := now.UTC().Truncate(time.Second)
	from := end.Add(-24 * time.Hour)
	if !state.Through.IsZero() {
		from = state.Through.Add(-2 * time.Hour)
		end = minTime(end, state.Through.Add(24*time.Hour))
	}
	raw := strconv.FormatInt(from.Unix(), 10) + "." + strconv.FormatInt(end.Unix(), 10)
	return window{from, end, raw + "." + s.sign(raw)}, nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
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
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(s.sign(parts[0]+"."+parts[1]))) {
		return window{}, errInvalid
	}
	start, _ := strconv.ParseInt(parts[0], 10, 64)
	end, _ := strconv.ParseInt(parts[1], 10, 64)
	return window{time.Unix(start, 0).UTC(), time.Unix(end, 0).UTC(), token}, nil
}

// parseBatch validates every item before writes. Older signed-window uploads may count empty-body
// attachment rows, which are skipped after their dates are checked.
func parseBatch(raw []byte, w window) ([]Message, error) {
	if !utf8.Valid(raw) {
		return nil, errInvalid
	}
	var b batch
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&b) != nil || dec.Decode(new(any)) != io.EOF || b.Window != w.Token {
		return nil, errInvalid
	}
	// Shortcuts may omit an empty Combined Text variable. Only an explicit zero
	// count on an authenticated scan can acknowledge that empty result.
	if w.Token != "" && b.Count == "0" && b.Records == nil && b.Messages == nil {
		b.Messages = []Fields{}
	}
	if (b.Records == nil) == (b.Messages == nil) {
		return nil, errInvalid
	}
	if b.Records != nil {
		// Shortcuts converts each Dictionary to JSON text. The JSON may span lines.
		rows := json.NewDecoder(strings.NewReader(*b.Records))
		rows.DisallowUnknownFields()
		for {
			var f Fields
			err := rows.Decode(&f)
			if err == io.EOF {
				break
			}
			if err != nil || len(b.Messages) >= maxRows {
				return nil, errInvalid
			}
			b.Messages = append(b.Messages, f)
		}
		if b.Count != strconv.Itoa(len(b.Messages)) {
			return nil, errInvalid
		}
	}
	if len(b.Messages) > maxRows || (b.Count != "" && b.Count != strconv.Itoa(len(b.Messages))) {
		return nil, errInvalid
	}
	result := make([]Message, 0, len(b.Messages))
	for _, f := range b.Messages {
		if w.Token != "" {
			if f.Date == nil || f.Date.Before(w.From) || f.Date.After(w.Until) {
				return nil, errInvalid
			}
			// An older Shortcut counted attachment-only rows on the wire. They
			// carry no stable identity, so omit them after checking the window.
			if f.Body == "" && f.SourceID == "" {
				continue
			}
		}
		row, err := normalize(f)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, nil
}

var errConflict = errors.New("request id reused")

// save commits new rows, any event jobs, the receipt and the live checkpoint atomically.
func (s *store) save(ctx context.Context, raw []byte, requestID string) (receipt, error) {
	var envelope struct {
		Window string `json:"window"`
	}
	if json.Unmarshal(raw, &envelope) != nil || len(requestID) > 128 {
		return receipt{}, errInvalid
	}
	w, err := s.bounds(envelope.Window)
	if err != nil {
		return receipt{}, err
	}
	rows, err := parseBatch(raw, w)
	if err != nil {
		return receipt{}, err
	}
	hash := digest(raw)
	key := "body:" + hash
	if requestID != "" {
		key = "request:" + digest([]byte(requestID))
	}
	result := receipt{Key: key, Digest: hash, Received: len(rows)}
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
			if prior.Digest != hash {
				return errConflict
			}
			result = prior
			return nil
		}
		var inserted []Message
		for _, row := range rows {
			insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
			if insert.Error != nil {
				return insert.Error
			}
			if insert.RowsAffected == 0 {
				continue
			}
			inserted = append(inserted, row)
		}
		result.Inserted = len(inserted)
		if s.events != nil && w.Token != "" && !state.Through.IsZero() && len(inserted) > 0 {
			if err := s.events.enqueue(tx, inserted, time.Now().UTC()); err != nil {
				return err
			}
		}
		if w.Until.After(state.Through) {
			if err := tx.Model(&state).Update("through", w.Until).Error; err != nil {
				return err
			}
		}
		return tx.Create(&result).Error
	})
	return result, err
}

// ingest never logs or echoes message content. A success acknowledges committed state.
func (s *store) ingest(w http.ResponseWriter, r *http.Request) {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		http.Error(w, "expected JSON", 415)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		http.Error(w, "batch too large", 413)
		return
	}
	result, err := s.save(r.Context(), raw, r.Header.Get("Idempotency-Key"))
	switch {
	case errors.Is(err, errConflict):
		http.Error(w, "idempotency conflict", 409)
	case errors.Is(err, errInvalid):
		http.Error(w, "invalid batch", 400)
	default:
		respond(w, result, err)
	}
}
