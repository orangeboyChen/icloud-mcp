package messages

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/orangeboyChen/icloud-mcp/internal/callbackorigin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const messageReceived = "message.received"
const calendarChanged = "calendar.changed"

type subscription struct {
	ID      string `gorm:"primaryKey"`
	Name    string `gorm:"not null;default:message.received"`
	Binding string
	URL     string
	Secret  []byte
	Started time.Time
	Expires time.Time
}

type delivery struct {
	SubscriptionID  string `gorm:"primaryKey"`
	MessageID       string `gorm:"primaryKey"`
	EventID         string
	MessageTime     time.Time
	CalendarID      string
	CalendarEventID string
	Operation       string
	Occurred        time.Time
	NextAttempt     time.Time `gorm:"index"`
	Attempts        int
}

// events stores verified subscriptions and outbox jobs in the shared database.
type events struct {
	db              *gorm.DB
	binding         string
	client          *http.Client
	calendarEnabled bool
	origins         callbackorigin.List
}

var publicIPv6 = netip.MustParsePrefix("2000::/3")

var excludedCallbackIPs = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func publicCallbackIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && (ip.Is4() || publicIPv6.Contains(ip)) && !slices.ContainsFunc(excludedCallbackIPs, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// Explicit CIDRs are additional operator-trusted destinations, including
// synthetic addresses used by a transparent proxy. The normal public policy
// still applies to every address that does not match a configured prefix.
func callbackIPAllowed(ip netip.Addr, allowed []netip.Prefix) bool {
	ip = ip.Unmap()
	return publicCallbackIP(ip) || slices.ContainsFunc(allowed, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func parseCallbackCIDRs(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var prefixes []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(item))
		if err != nil {
			return nil, fmt.Errorf("MCP_EVENTS_ALLOWED_CIDRS contains an invalid CIDR %q", strings.TrimSpace(item))
		}
		// Match the same unmapped IP representation used by the dialer.
		if p.Addr().Is4In6() {
			if p.Bits() < 96 {
				return nil, errors.New("MCP_EVENTS_ALLOWED_CIDRS contains an ambiguous IPv4-mapped IPv6 CIDR")
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		prefixes = append(prefixes, p.Masked())
	}
	return prefixes, nil
}

func webhookClient(allowed []netip.Prefix, origins callbackorigin.List) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     30 * time.Second,
		DialContext:         callbackDial(net.DefaultResolver.LookupNetIP, dialer.DialContext, allowed, origins),
	}
	return &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var (
	errCallbackOrigin      = errors.New("callback origin not permitted")
	errCallbackDNS         = errors.New("callback DNS resolution failed")
	errCallbackNoAddresses = errors.New("callback hostname has no addresses")
	errCallbackNonPublic   = errors.New("callback address not public")
	errCallbackConnection  = errors.New("callback connection failed")
)

// callbackDial validates resolved addresses and dials only the checked IPs.
func callbackDial(lookup func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error), allowed []netip.Prefix, origins callbackorigin.List) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if len(origins) != 0 && !origins.MatchesAddress(address) {
			return nil, errCallbackOrigin
		}
		ips, err := lookup(ctx, "ip", host)
		if err != nil {
			return nil, errors.Join(errCallbackDNS, err)
		}
		if len(ips) == 0 {
			return nil, errCallbackNoAddresses
		}
		for _, ip := range ips {
			if !callbackIPAllowed(ip, allowed) && !origins.AllowsLAN(address, ip) {
				return nil, fmt.Errorf("%w: resolver returned %s", errCallbackNonPublic, ip)
			}
		}
		var failures []error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			failures = append(failures, err)
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.Join(append([]error{errCallbackConnection}, failures...)...)
	}
}

var callbackHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

func validCallbackHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || !callbackHostPattern.MatchString(host) || net.ParseIP(host) != nil {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
	}
	return true
}
func (e events) allowedCallback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Scheme != "https" || u.User != nil ||
		!validCallbackHost(u.Hostname()) || u.Path == "" || strings.ContainsAny(raw, "#\\") {
		return false
	}
	if len(e.origins) != 0 {
		return e.origins.Matches(u)
	}
	return u.Host == u.Hostname()
}

type eventParams struct {
	Meta      map[string]json.RawMessage `json:"_meta,omitempty"` // MCP 2.0 request metadata, not subscription identity.
	Name      string
	Arguments struct{}
	Delivery  struct{ Mode, URL, Secret string }
	TTL       *int64 `json:"ttlMs"`
	MaxAge    *int64 `json:"maxAgeMs"` // Accepted but unused: events do not support replay.
	Cursor    *string
}

func (p eventParams) valid(unsubscribe bool) bool {
	return (p.Name == messageReceived || p.Name == calendarChanged) && p.Cursor == nil && (p.Delivery.Mode == "webhook" || unsubscribe && p.Delivery.Mode == "")
}

var messageEventDefinition = json.RawMessage(`{"name":"message.received","description":"Newly imported message. Fetch its content with get_message.","delivery":["webhook"],"inputSchema":{"type":"object","properties":{},"additionalProperties":false},"payloadSchema":{"type":"object","properties":{"message_id":{"type":"string"},"message_time":{"type":"string","format":"date-time"}},"required":["message_id","message_time"],"additionalProperties":false}}`)
var calendarEventDefinition = json.RawMessage(`{"name":"calendar.changed","description":"Observed iCloud calendar event creation, update or deletion. Fetch existing events with get_event.","delivery":["webhook"],"inputSchema":{"type":"object","properties":{},"additionalProperties":false},"payloadSchema":{"type":"object","properties":{"calendar_id":{"type":"string"},"event_id":{"type":"string"},"operation":{"type":"string","enum":["created","updated","deleted"]}},"required":["calendar_id","event_id","operation"],"additionalProperties":false}}`)

type eventResponse struct {
	header http.Header
	bytes.Buffer
	status int
}

func (w *eventResponse) Header() http.Header    { return w.header }
func (w *eventResponse) WriteHeader(status int) { w.status = status }

// wrap adds the Relay Events JSON-RPC methods to the stateless MCP transport.
func (e events) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Origin") != "" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "invalid MCP request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var rpc struct {
			JSONRPC    string
			Method     string
			ID, Params json.RawMessage
		}
		if json.Unmarshal(body, &rpc) != nil || rpc.JSONRPC != "2.0" || len(rpc.ID) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		switch rpc.Method {
		case "initialize", "server/discover":
			response := &eventResponse{header: make(http.Header), status: 200}
			next.ServeHTTP(response, r)
			raw := response.Bytes()
			var discovery struct {
				JSONRPC string                     `json:"jsonrpc"`
				ID      json.RawMessage            `json:"id"`
				Result  map[string]json.RawMessage `json:"result"`
			}
			var caps map[string]json.RawMessage
			if response.status == 200 && json.Unmarshal(raw, &discovery) == nil &&
				json.Unmarshal(discovery.Result["capabilities"], &caps) == nil && caps != nil {
				caps["events"] = json.RawMessage("{}")
				discovery.Result["capabilities"], _ = json.Marshal(caps)
				if rpc.Method == "server/discover" {
					// The added capability is specific to this authenticated principal.
					discovery.Result["cacheScope"] = json.RawMessage(`"private"`)
				}
				raw, _ = json.Marshal(discovery)
				response.header.Del("Content-Length")
			}
			for k, values := range response.header {
				w.Header()[k] = values
			}
			w.WriteHeader(response.status)
			_, _ = w.Write(raw)
		case "events/list", "events/subscribe", "events/unsubscribe":
			media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if media != "application/json" {
				http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
				return
			}
			result, code, reason := e.request(r.Context(), rpc.Method, rpc.Params)
			slog.Info("event negotiation", "method", rpc.Method, "rpc_code", code)
			reply := map[string]any{"jsonrpc": "2.0", "id": rpc.ID}
			if code == 0 {
				reply["result"] = result
			} else {
				reply["error"] = map[string]any{"code": code, "message": reason}
				if code == -32015 {
					reply["error"].(map[string]any)["data"] = map[string]string{"reason": "challenge_failed"}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// request verifies a receiver before persisting it. A new or changed subscription starts at this baseline.
func (e events) request(ctx context.Context, method string, raw json.RawMessage) (any, int, string) {
	if method == "events/list" {
		definitions := []json.RawMessage{messageEventDefinition}
		if e.calendarEnabled {
			definitions = append(definitions, calendarEventDefinition)
		}
		return map[string]any{"events": definitions}, 0, ""
	}

	var p eventParams
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	unsubscribe := method == "events/unsubscribe"
	if decoder.Decode(&p) != nil || !p.valid(unsubscribe) || (p.Name == calendarChanged && !e.calendarEnabled && !unsubscribe) || !e.allowedCallback(p.Delivery.URL) {
		return nil, -32602, "Invalid event parameters or callback"
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{e.binding, p.Name, p.Delivery.URL}, "\x00")))
	id := "sub_" + hex.EncodeToString(sum[:])
	if unsubscribe {
		if e.db.WithContext(ctx).Where("binding = ?", e.binding).Delete(&subscription{ID: id}).Error != nil {
			return nil, -32603, "Subscription storage unavailable"
		}
		return struct{}{}, 0, ""
	}
	secret, err := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(p.Delivery.Secret, "whsec_"))
	if !strings.HasPrefix(p.Delivery.Secret, "whsec_") || err != nil || len(secret) < 24 || len(secret) > 64 || (p.TTL != nil && *p.TTL <= 0) {
		return nil, -32602, "Invalid signing secret or subscription lifetime"
	}
	ttl := 24 * time.Hour
	if p.TTL != nil && *p.TTL < ttl.Milliseconds() {
		ttl = time.Duration(*p.TTL) * time.Millisecond
	}
	sub := subscription{ID: id, Name: p.Name, Binding: e.binding, URL: p.Delivery.URL, Secret: secret}
	var existing subscription
	found := e.db.WithContext(ctx).Take(&existing, "id = ?", id).Error
	if found != nil && !errors.Is(found, gorm.ErrRecordNotFound) {
		return nil, -32603, "Subscription storage unavailable"
	}
	if found != nil || !time.Now().Before(existing.Expires) || !hmac.Equal(existing.Secret, secret) {
		challenge := rand.Text()
		body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
		code, ack := e.post(ctx, sub, "msg_verification_"+rand.Text(), body, true)
		slog.Info("callback verification", "status", code, "matched", hmac.Equal([]byte(challenge), []byte(ack)))
		if code < 200 || code >= 300 || !hmac.Equal([]byte(challenge), []byte(ack)) {
			return nil, -32015, "Callback verification failed"
		}
	}
	sub.Started = time.Now().UTC()
	if found == nil && existing.Expires.After(sub.Started) && hmac.Equal(existing.Secret, secret) {
		sub.Started = existing.Started
	}
	sub.Expires = time.Now().Add(ttl).UTC()
	err = e.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&sub).Error
	if err != nil {
		return nil, -32603, "Subscription storage unavailable"
	}
	return map[string]any{"id": id, "refreshBefore": sub.Expires, "cursor": nil, "truncated": false}, 0, ""
}

// post signs the exact body bytes. Retries retain the same webhook ID.
func (e events) post(ctx context.Context, sub subscription, id string, body []byte, verify bool) (int, string) {
	if !e.allowedCallback(sub.URL) {
		if verify {
			slog.Warn("callback verification failed", "reason", "origin_policy")
		}
		return 403, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.URL, bytes.NewReader(body))
	if err != nil {
		return 403, ""
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, sub.Secret)
	io.WriteString(mac, id+"."+stamp+".")
	mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", stamp)
	req.Header.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-MCP-Subscription-Id", sub.ID)
	resp, err := e.client.Do(req)
	if err != nil {
		if verify {
			slog.Warn("callback verification failed", "reason", callbackFailureReason(err))
		}
		return 0, ""
	}
	defer resp.Body.Close()
	if !verify || resp.StatusCode/100 != 2 {
		if verify {
			slog.Warn("callback verification failed", "reason", "http_error", "http_status", resp.StatusCode)
		}
		return resp.StatusCode, ""
	}
	var ack struct{ Challenge string }
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &ack) != nil {
		return resp.StatusCode, ""
	}
	return resp.StatusCode, ack.Challenge
}

func (e events) active(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Model(&subscription{}).Where("binding = ? AND expires > ?", e.binding, now)
}

// Called only for the rows returned by INSERT ... ON CONFLICT DO NOTHING.
// enqueue runs in the import transaction and receives only rows inserted by that transaction.
func (e events) enqueue(tx *gorm.DB, rows []Message, now time.Time) error {
	var subs []subscription
	if err := e.active(tx, now).Where("name = ?", messageReceived).Find(&subs).Error; err != nil {
		return err
	}
	var jobs []delivery
	for _, row := range rows {
		if row.Direction == "outgoing" || row.Date == nil || row.Date.Before(now.Add(-48*time.Hour)) || row.Date.After(now) {
			continue
		}
		for _, sub := range subs {
			if !row.Date.Before(sub.Started) {
				jobs = append(jobs, delivery{SubscriptionID: sub.ID, MessageID: row.ID, EventID: "evt_" + rand.Text(), Occurred: now, MessageTime: *row.Date, NextAttempt: now})
			}
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&jobs, 500).Error
}

func (e events) pruneSubscriptions(ctx context.Context, now time.Time) error {
	return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("expires <= ?", now).Delete(&subscription{}).Error; err != nil {
			return err
		}
		return tx.Where("occurred < ?", now.Add(-24*time.Hour)).Delete(&delivery{}).Error
	})
}

// run polls durable jobs. PostgreSQL SKIP LOCKED distributes attempts among replicas.
func (e events) run(ctx context.Context) {
	var pruneAfter time.Time
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if now := time.Now(); !now.Before(pruneAfter) {
			pruneAfter = now.Add(time.Hour)
			if err := e.pruneSubscriptions(ctx, now); err != nil && ctx.Err() == nil {
				pruneAfter = now.Add(time.Minute)
				slog.Warn("expired message subscriptions cleanup will retry")
			}
		}
		worked, err := e.deliver(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("message event queue will retry")
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// deliver claims one due job in PostgreSQL before making its signed HTTP request.
func (e events) deliver(ctx context.Context) (bool, error) {
	worked := false
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row delivery
		now := time.Now().UTC()
		err := tx.Where("next_attempt <= ? AND subscription_id IN (?)", now, e.active(tx, now).Select("id")).
			Clauses(clause.OrderBy{Columns: []clause.OrderByColumn{{Column: clause.Column{Name: "next_attempt"}}}}).
			Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var sub subscription
		err = e.active(tx, now).Take(&sub, "id = ?", row.SubscriptionID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		worked = true
		if now.Sub(row.Occurred) > 24*time.Hour {
			return tx.Delete(&row).Error
		}
		if err != nil {
			return err
		}
		if row.Occurred.Before(sub.Started) {
			return tx.Delete(&row).Error
		}
		data := map[string]any{"message_id": row.MessageID, "message_time": row.MessageTime}
		if sub.Name == calendarChanged {
			data = map[string]any{"calendar_id": row.CalendarID, "event_id": row.CalendarEventID, "operation": row.Operation}
		}
		body, _ := json.Marshal(map[string]any{"eventId": row.EventID, "name": sub.Name, "timestamp": row.Occurred, "data": data, "cursor": nil})
		code, _ := e.post(ctx, sub, row.EventID, body, false)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if code == 410 {
			if err = tx.Where("started = ?", sub.Started).Delete(&sub).Error; err != nil {
				return err
			}
		}
		retry := code == 0 || code == 408 || code == 429 || code >= 500
		slog.Info("callback delivery", "status", code, "retry", retry && row.Attempts < 5, "removed", code == 410)
		if !retry || row.Attempts >= 5 {
			return tx.Delete(&row).Error
		}
		return tx.Model(&row).Updates(map[string]any{"attempts": row.Attempts + 1, "next_attempt": now.Add(time.Minute << row.Attempts)}).Error
	})
	return worked, err
}

func callbackFailureReason(err error) string {
	var cert *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errCallbackOrigin):
		return "origin_policy"
	case errors.Is(err, errCallbackNonPublic):
		return "address_rejected"
	case errors.Is(err, errCallbackDNS), errors.Is(err, errCallbackNoAddresses):
		return "dns_error"
	case errors.As(err, &cert):
		return "tls_error"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "connection_error"
	}
}
