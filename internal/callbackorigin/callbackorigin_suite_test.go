package callbackorigin

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestOrigins(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Callback Origins")
}
