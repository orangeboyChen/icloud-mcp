package callbackorigin

import (
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Exact HTTPS callback origins", func() {
	It("does not provide an origin grant when unset", func() {
		unset, err := Parse("")
		Expect(err).NotTo(HaveOccurred())
		Expect(unset).To(BeNil())
		Expect(unset.MatchesAddress("agent.example:54443")).To(BeFalse())
	})
	It("recognizes only the configured canonical origin and port", func() {
		origins, err := Parse("https://Chat.Example, https://agent.example:54443")
		Expect(err).NotTo(HaveOccurred())
		for raw, want := range map[string]bool{
			"https://chat.example/path": true, "https://chat.example:443/path": true,
			"https://agent.example:54443/path": true,
			"https://agent.example/path":       false, "https://agent.example:54444/path": false,
			"https://other.example:54443/path": false,
		} {
			u, err := url.Parse(raw)
			Expect(err).NotTo(HaveOccurred())
			Expect(origins.Matches(u)).To(Equal(want), raw)
		}
	})
	It("rejects malformed and duplicate input", func() {
		for _, raw := range []string{
			" ", "https://*.example", "http://chat.example", "https://chat.example/",
			"https://chat.example:0", "https://chat.example:65536", "https://chat.example:abc", "https://chat.example:0443",
			"https://chat.example:", "https://chat.example?value=1", "https://chat.example?",
			"https://chat.example#", "https://user@chat.example", "https://127.0.0.1",
			"https://chat.example,https://CHAT.example:443", "https://chat.example,",
			"https://" + strings.Repeat("a.", 126) + "example",
		} {
			_, err := Parse(raw)
			Expect(err).To(HaveOccurred(), raw)
		}
	})
})
