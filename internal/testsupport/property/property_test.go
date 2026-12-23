package property_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"hegel.dev/go/hegel"

	"github.com/steading-ai/mill/internal/testsupport/property"
)

var _ = Describe("Check", Label("unit"), func() {
	It("fails the spec with the shrunk counterexample, not the first one found", func() {
		failures := InterceptGomegaFailures(func() {
			property.Check(func(tc hegel.TestCase, g Gomega) {
				g.Expect(hegel.Draw(tc, hegel.Integers(0, 100000))).To(BeNumerically("<", 777))
			}, hegel.WithDatabase(GinkgoT().TempDir()))
		})

		Expect(failures).To(HaveLen(1))
		Expect(failures[0]).To(ContainSubstring("<int>: 777\nto be <"))
	})
})
