package messages

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/orangeboyChen/icloud-mcp/internal/callbackorigin"
)

var _ = Describe("Callback origin configuration", func() {
	It("reads explicit callback origins from the environment", func() {
		const list = "https://receiver.example,https://agent.example:54443"
		GinkgoT().Setenv("MCP_EVENTS_CALLBACK_ORIGINS", list)
		Expect(Environment().CallbackOrigins).To(Equal(list))
	})
	It("enforces exact origin and port before callback delivery", func() {
		origins, err := callbackorigin.Parse("https://receiver.example,https://agent.example:54443")
		Expect(err).NotTo(HaveOccurred())
		e := events{origins: origins}
		Expect(e.allowedCallback("https://receiver.example/inbound")).To(BeTrue())
		Expect(e.allowedCallback("https://agent.example:54443/inbound")).To(BeTrue())
		Expect(e.allowedCallback("https://agent.example/inbound")).To(BeFalse())
		Expect(e.allowedCallback("https://other.example:54443/inbound")).To(BeFalse())
	})
	It("refuses invalid origin configuration before database access", func(ctx SpecContext) {
		c := Config{DSN: "synthetic", IngestKey: strings.Repeat("a", 24), ReadKey: strings.Repeat("b", 24), CallbackOrigins: "not-an-origin"}
		_, _, err := Open(ctx, c)
		Expect(err).To(MatchError(ContainSubstring("MCP_EVENTS_CALLBACK_ORIGINS")))
	})
})
