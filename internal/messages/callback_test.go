package messages

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestCallbackDialPinsTheValidatedAddress(t *testing.T) {
	var resolutions int
	var dialed []string
	ip1 := netip.MustParseAddr("1.1.1.1")
	ip2 := netip.MustParseAddr("2606:4700:4700::1111")
	private := netip.MustParseAddr("10.0.1.2")
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	dial := callbackDial(func(_ context.Context, network, host string) ([]netip.Addr, error) {
		resolutions++
		if network != "ip" {
			t.Fatalf("unexpected resolver network %s", network)
		}
		switch host {
		case "mixed.example":
			return []netip.Addr{ip1, private}, nil
		case "public.example":
			return []netip.Addr{ip1, ip2}, nil
		case "unreachable.example":
			return []netip.Addr{ip1}, nil
		case "empty.example":
			return nil, nil
		default:
			return nil, errors.New("DNS failure")
		}
	}, func(_ context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" {
			t.Fatalf("unexpected transport %s", network)
		}
		dialed = append(dialed, address)
		if address == "[2606:4700:4700::1111]:443" {
			return a, nil
		}
		return nil, errors.New("connection failed")
	}, nil, nil)
	for _, tc := range []struct{ address, outcome string }{
		{"invalid", "transport_error"}, {"mixed.example:443", "non_public_address"}, {"missing.example:443", "dns_error"}, {"empty.example:443", "dns_no_addresses"},
	} {
		if conn, err := dial(t.Context(), "tcp", tc.address); err == nil || conn != nil {
			t.Fatalf("unexpected dial to %s: %v", tc.address, err)
		}
	}
	if resolutions != 3 || len(dialed) != 0 {
		t.Fatalf("unsafe attempt: %d %v", resolutions, dialed)
	}
	if conn, err := dial(t.Context(), "tcp", "public.example:443"); err != nil || conn != a || strings.Join(dialed, ",") != "1.1.1.1:443,[2606:4700:4700::1111]:443" {
		t.Fatalf("did not pin known address: %v %v", dialed, err)
	}
	if _, err := dial(t.Context(), "tcp", "unreachable.example:443"); err == nil {
		t.Fatal("unreachable destination returned success")
	}
	req := httptest.NewRequest("GET", "https://events.example.com", nil)
	if err := webhookClient(nil, nil).CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("redirects must not be followed")
	}
}

func TestCallbackAllowedCIDRs(t *testing.T) {
	allowed, err := parseCallbackCIDRs("198.18.0.0/15, 10.99.0.0/24, fd42::/64, ::ffff:172.20.0.0/112")
	if err != nil || len(allowed) != 4 {
		t.Fatalf("parse CIDRs: %v %v", allowed, err)
	}
	for _, raw := range []string{"", "   "} {
		if p, err := parseCallbackCIDRs(raw); err != nil || len(p) != 0 {
			t.Fatalf("empty config: %v %v", p, err)
		}
	}
	for _, raw := range []string{"198.18.0.0/33", "not-cidr", "198.18.0.0/15,", "::ffff:198.18.0.0/80"} {
		if _, err := parseCallbackCIDRs(raw); err == nil {
			t.Fatalf("invalid CIDR accepted: %s", raw)
		}
	}
	for _, ip := range []string{"10.99.0.17", "fd42::abcd", "172.20.1.1", "::ffff:172.20.1.1"} {
		addr := netip.MustParseAddr(ip)
		if callbackIPAllowed(addr, nil) || !callbackIPAllowed(addr, allowed) {
			t.Fatalf("explicit CIDR not respected: %s", ip)
		}
	}
	fake := netip.MustParseAddr("198.18.31.93")
	for _, ip := range []string{"198.18.0.0", "198.18.31.93", "198.19.255.255", "::ffff:198.18.31.93"} {
		addr := netip.MustParseAddr(ip)
		if callbackIPAllowed(addr, nil) || !callbackIPAllowed(addr, allowed) {
			t.Fatalf("Fake-IP must require explicit opt-in: %s", ip)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fc00::1", "198.51.100.1"} {
		if callbackIPAllowed(netip.MustParseAddr(ip), allowed) {
			t.Fatalf("unexpected private/reserved address allowed: %s", ip)
		}
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	var dialed []string
	lookup := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "mixed.example" {
			return []netip.Addr{fake, netip.MustParseAddr("192.168.0.1")}, nil
		}
		return []netip.Addr{fake}, nil
	}
	connect := func(_ context.Context, _, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		return a, nil
	}
	if _, err := callbackDial(lookup, connect, nil, nil)(t.Context(), "tcp", "events.example:443"); !errors.Is(err, errCallbackNonPublic) || len(dialed) != 0 {
		t.Fatalf("default accepted Fake-IP: %v %v", dialed, err)
	}
	dial := callbackDial(lookup, connect, allowed, nil)
	if _, err := dial(t.Context(), "tcp", "mixed.example:443"); !errors.Is(err, errCallbackNonPublic) || len(dialed) != 0 {
		t.Fatalf("mixed private result accepted: %v %v", dialed, err)
	}
	if conn, err := dial(t.Context(), "tcp", "events.example:443"); err != nil || conn != a || len(dialed) != 1 || dialed[0] != "198.18.31.93:443" {
		t.Fatalf("trusted Fake-IP was not dialed as returned: %v %v", dialed, err)
	}
	if err := webhookClient(allowed, nil).CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("Fake-IP mode must still block redirects")
	}
}
