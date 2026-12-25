package messages

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("message import through HTTP", func() {
	It("verifies a TLS endpoint, then lets a second server deliver exactly one new unknown-direction record", func(ctx SpecContext) {
		db, dsn := database(ctx)
		clock := time.Now().UTC().Truncate(time.Second)
		write := &store{db: db, key: ingestKey, events: &events{db: db, binding: digest([]byte(readKey)), host: "example.com"}}
		key := []byte(strings.Repeat("s", 32))
		observed := make(chan string, 2)
		callback := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(400)
				return
			}
			mac := hmac.New(sha256.New, key)
			io.WriteString(mac, r.Header.Get("webhook-id")+"."+r.Header.Get("webhook-timestamp")+".")
			mac.Write(raw)
			if !hmac.Equal([]byte(r.Header.Get("webhook-signature")), []byte("v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))) {
				w.WriteHeader(401)
				return
			}
			var obj struct{ Challenge string }
			if json.Unmarshal(raw, &obj) != nil {
				w.WriteHeader(400)
				return
			}
			if obj.Challenge != "" {
				json.NewEncoder(w).Encode(obj)
				return
			}
			observed <- string(raw)
			w.WriteHeader(204)
		}))
		defer callback.Close()
		client := callback.Client()
		tr := client.Transport.(*http.Transport)
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, callback.Listener.Addr().String())
		}
		write.events.client = client
		h := write.handler(readKey)
		args := encode(map[string]any{"name": messageReceived, "delivery": map[string]string{"mode": "webhook", "url": "https://example.com/sink", "secret": "whsec_" + base64.StdEncoding.EncodeToString(key)}})
		Expect(rpc(h, "events/subscribe", args).Error).To(BeNil())
		Expect(db.Model(&subscription{}).Where("1=1").Update("started", clock.Add(-2*time.Hour)).Error).To(Succeed())
		baseline, err := write.window(ctx, clock.Add(-time.Hour))
		Expect(err).NotTo(HaveOccurred())
		archive := encode(batch{Window: baseline.Token, Messages: []Fields{{Date: &baseline.Until, Body: "prior"}}})
		Expect(send(h, "POST", ingestPath, ingestKey, archive).Code).To(Equal(200))
		Expect(write.events.deliver(ctx)).To(BeFalse())

		current, err := write.window(ctx, clock)
		Expect(err).NotTo(HaveOccurred())
		records := encode(Fields{Body: "prior", Date: &baseline.Until}) + "\n" + encode(Fields{Body: "synthetic \"quoted\"\n📦", Date: &current.Until})
		upload := encode(batch{Window: current.Token, Records: &records, Count: "2"})
		for i := 0; i < 2; i++ {
			w := send(h, "POST", ingestPath, ingestKey, upload)
			Expect(w.Code).To(Equal(200))
			Expect(w.Body.String()).To(ContainSubstring(`"inserted":1`))
		}
		peer, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
		Expect(err).NotTo(HaveOccurred())
		sqlDB, err := peer.DB()
		Expect(err).NotTo(HaveOccurred())
		defer sqlDB.Close()
		worker := *write.events
		worker.db = peer
		ok, err := worker.deliver(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		var notice struct{ Data map[string]string }
		var raw string
		Expect(observed).To(Receive(&raw))
		Expect(json.Unmarshal([]byte(raw), &notice)).To(Succeed())
		Expect(notice.Data).To(HaveLen(2))
		Expect(toolCall(h, "get_message", Lookup{notice.Data["message_id"]}, false)).To(ContainSubstring("📦"))
		Expect(write.events.deliver(ctx)).To(BeFalse())
	})
})
