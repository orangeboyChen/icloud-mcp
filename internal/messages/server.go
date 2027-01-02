package messages

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/orangeboyChen/icloud-mcp/internal/calendar"

	"github.com/orangeboyChen/icloud-mcp/internal/callbackorigin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// Config contains process-local connection and credential settings.
// IngestKey authenticates phone imports. ReadKey protects MCP and event subscriptions. Each is independent.
type Config struct {
	DSN, IngestKey, ReadKey string
	Calendar                *calendar.Client
	CalendarSyncInterval    string
	Events                  bool
	CIDRs                   string
	CallbackOrigins         string
}

// Environment reads the deployment settings used by Open.
func Environment() Config {
	return Config{DSN: os.Getenv("DATABASE_URL"), IngestKey: os.Getenv("INGEST_API_KEY"), ReadKey: os.Getenv("MCP_API_KEY"),
		Calendar:             calendar.New(os.Getenv("ICLOUD_CALDAV_ACCOUNT"), os.Getenv("ICLOUD_CALDAV_APP_PASSWORD")),
		CalendarSyncInterval: os.Getenv("ICLOUD_CALDAV_SYNC_INTERVAL"),
		Events:               os.Getenv("MCP_EVENTS_ENABLED") == "true", CIDRs: os.Getenv("MCP_EVENTS_ALLOWED_CIDRS"),
		CallbackOrigins: os.Getenv("MCP_EVENTS_CALLBACK_ORIGINS")}
}

// Open validates configuration, performs transactional schema migration and builds the authenticated HTTP handler.
// The returned close function releases the PostgreSQL pool. Cancel ctx to stop callback workers.
func Open(ctx context.Context, c Config) (http.Handler, func(), error) {
	if c.DSN == "" || len(c.ReadKey) < 24 || len(c.IngestKey) < 24 || c.ReadKey == c.IngestKey || strings.ContainsAny(c.ReadKey+c.IngestKey, " \t\r\n") {
		return nil, nil, errors.New("set DATABASE_URL and distinct INGEST_API_KEY and MCP_API_KEY (at least 24 characters each)")
	}
	interval := defaultCalendarSyncInterval
	if c.Events && c.Calendar.Configured() {
		var err error
		interval, err = calendarSyncInterval(c.CalendarSyncInterval)
		if err != nil {
			return nil, nil, err
		}
	}
	allowed, err := parseCallbackCIDRs(c.CIDRs)
	if err != nil {
		return nil, nil, errors.New("invalid callback configuration")
	}
	origins, err := callbackorigin.Parse(c.CallbackOrigins)
	if err != nil {
		return nil, nil, err
	}
	db, err := gorm.Open(postgres.Open(c.DSN), &gorm.Config{Logger: logger.Discard, DisableAutomaticPing: true})
	if err != nil {
		return nil, nil, errors.New("database configuration failed")
	}
	pool, _ := db.DB()
	pool.SetMaxOpenConns(10)
	pool.SetMaxIdleConns(3)
	if err = migrate(ctx, db); err != nil {
		pool.Close()
		return nil, nil, errors.New("database initialization failed")
	}
	s := &store{db: db, key: c.IngestKey}
	if c.Events {
		s.events = &events{db: db, client: webhookClient(allowed, origins), binding: digest([]byte(c.ReadKey)), calendarEnabled: c.Calendar.Configured(), origins: origins}
		go s.events.run(ctx)
		if s.events.calendarEnabled {
			go s.events.runCalendarSync(ctx, c.Calendar, interval)
		}
	}
	slog.Info("messages ready", "events", c.Events)
	return s.handler(c.ReadKey, c.Calendar), func() { pool.Close() }, nil
}

// migrate creates the shared schema inside one transaction.
func migrate(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.AutoMigrate(&Message{}, &page{}, &checkpoint{}, &receipt{}, &subscription{}, &delivery{}, &calendarCheckpoint{}, &calendarPollSchedule{}); err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&checkpoint{ID: 1}).Error; err != nil {
			return err
		}
		return migrateConversationKeys(tx)
	})
}

func respond(w http.ResponseWriter, data any, err error) {
	if err != nil {
		http.Error(w, "storage unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func protect(key string, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Header.Get("Origin") != "" {
			slog.Warn("origin rejected", "status", 403)
			http.Error(w, "browser origin rejected", 403)
			return
		}
		headers := r.Header.Values("Authorization")
		if len(headers) != 1 || subtle.ConstantTimeCompare([]byte(headers[0]), []byte("Bearer "+key)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			slog.Warn("access rejected", "status", 401)
			http.Error(w, "unauthorized", 401)
			return
		}
		r.Header.Del("Authorization")
		handler.ServeHTTP(w, r)
	})
}

func (s *store) handler(readKey string, calendars ...*calendar.Client) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.Handle("GET /v1/messages/window", protect(s.key, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		window, err := s.window(r.Context(), time.Now())
		if err != nil {
			slog.Warn("window", "status", 503, "reason", "storage")
		} else {
			slog.Info("window", "status", 200, "from", window.From, "until", window.Until)
		}
		respond(w, window, err)
	})))
	mux.Handle("POST /v1/messages/ingest", protect(s.key, http.HandlerFunc(s.ingest)))
	mcp := toolsHandler(s, calendars...)
	if s.events != nil {
		mcp = s.events.wrap(mcp)
	}
	mux.Handle("/mcp", protect(readKey, mcp))
	return mux
}
