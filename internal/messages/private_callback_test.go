package messages

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/orangeboyChen/icloud-mcp/internal/callbackorigin"
)

var _ = Describe("Trusted LAN callbacks", func() {
	It("permits ordinary LAN DNS only for exact operator-configured origins", func() {
		origins, err := callbackorigin.Parse("https://agent.example:54443")
		Expect(err).NotTo(HaveOccurred())
		var answers []netip.Addr
		var targets []string
		lookup := func(context.Context, string, string) ([]netip.Addr, error) { return answers, nil }
		dial := func(_ context.Context, _, addr string) (net.Conn, error) {
			targets = append(targets, addr)
			return nil, nil
		}
		for _, raw := range []string{"10.23.45.67", "172.16.5.4", "192.168.5.4", "fd00::42"} {
			answers = []netip.Addr{netip.MustParseAddr(raw)}
			targets = nil
			_, err = callbackDial(lookup, dial, nil, origins)(context.Background(), "tcp", "agent.example:54443")
			Expect(err).NotTo(HaveOccurred())
			Expect(targets).To(Equal([]string{net.JoinHostPort(raw, "54443")}))
			targets = nil
			_, err = callbackDial(lookup, dial, nil, nil)(context.Background(), "tcp", "agent.example:443")
			Expect(err).To(MatchError(ContainSubstring("not public")))
			Expect(targets).To(BeEmpty())
		}
		for _, raw := range []string{"127.0.0.1", "::1", "169.254.169.254", "100.100.100.200", "fe80::1", "192.0.2.1", "::ffff:127.0.0.1"} {
			answers = []netip.Addr{netip.MustParseAddr(raw)}
			_, err = callbackDial(lookup, dial, nil, origins)(context.Background(), "tcp", "agent.example:54443")
			Expect(err).To(HaveOccurred())
			Expect(targets).To(BeEmpty())
		}
		answers = []netip.Addr{netip.MustParseAddr("10.23.45.67")}
		for _, address := range []string{"other.example:54443", "agent.example:443"} {
			_, err = callbackDial(lookup, dial, nil, origins)(context.Background(), "tcp", address)
			Expect(err).To(MatchError(errCallbackOrigin))
			Expect(targets).To(BeEmpty())
		}
	})

	It("signs a challenge over TLS for an explicitly trusted private origin", func() {
		secret := []byte("synthetic-private-receiver-secret")
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mac := hmac.New(sha256.New, secret)
			_, _ = io.WriteString(mac, r.Header.Get("Webhook-Id")+"."+r.Header.Get("Webhook-Timestamp")+".")
			_, _ = mac.Write(raw)
			if r.TLS.ServerName != "example.com" || r.Header.Get("Webhook-Signature") != "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body struct{ Challenge string }
			_ = json.Unmarshal(raw, &body)
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": body.Challenge})
		}))
		DeferCleanup(srv.Close)
		origins, err := callbackorigin.Parse("https://example.com:54443")
		Expect(err).NotTo(HaveOccurred())
		client := webhookClient(nil, origins)
		tr := client.Transport.(*http.Transport)
		tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		tr.DialContext = callbackDial(func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.23.45.67")}, nil
		}, func(ctx context.Context, network, address string) (net.Conn, error) {
			Expect(address).To(Equal("10.23.45.67:54443"))
			return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
		}, nil, origins)
		e := events{origins: origins, client: client}
		code, ack := e.post(context.Background(), subscription{ID: "synthetic-sub", URL: "https://example.com:54443/inbound", Secret: secret}, "message", []byte(`{"type":"verification","challenge":"synthetic-challenge"}`), true)
		Expect(code).To(Equal(200))
		Expect(ack).To(Equal("synthetic-challenge"))
	})
})
