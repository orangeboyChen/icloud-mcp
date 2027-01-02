package messages

import (
	"strings"
	"testing"

	"github.com/orangeboyChen/icloud-mcp/internal/callbackorigin"
)

func TestCallbackOriginConfiguration(t *testing.T) {
	const list = "https://receiver.example,https://agent.example:54443"
	t.Setenv("MCP_EVENTS_CALLBACK_ORIGINS", list)
	c := Environment()
	if c.CallbackOrigins != list {
		t.Fatal("callback origin list not read from the environment")
	}
	origins, err := callbackorigin.Parse(c.CallbackOrigins)
	if err != nil {
		t.Fatal(err)
	}
	e := events{origins: origins}
	if !e.allowedCallback("https://receiver.example/inbound") ||
		!e.allowedCallback("https://agent.example:54443/inbound") ||
		e.allowedCallback("https://agent.example/inbound") ||
		e.allowedCallback("https://other.example:54443/inbound") {
		t.Fatal("event callback did not enforce the configured exact origins")
	}
	c.DSN, c.IngestKey, c.ReadKey = "synthetic", strings.Repeat("a", 24), strings.Repeat("b", 24)
	c.CallbackOrigins = "not-an-origin"
	if _, _, err := Open(t.Context(), c); err == nil || !strings.Contains(err.Error(), "MCP_EVENTS_CALLBACK_ORIGINS") {
		t.Fatalf("expected the invalid origin list to prevent startup, got %v", err)
	}
}
