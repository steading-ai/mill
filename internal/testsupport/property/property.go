// Package property runs a Hegel property inside a Ginkgo spec.
package property

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"hegel.dev/go/hegel"
)

// cases is how many inputs [Check] draws when the caller does not say. It is
// well over Hegel's default because the properties here are over pure
// functions, where a thousand cases cost milliseconds.
const cases = 1000

// Check fails the spec when holds is false for any input it draws, naming the
// smallest input Hegel could shrink the failure to.
//
// Assertions inside holds go through g, never the package-level Expect: that
// one fails the spec on the first counterexample, before Hegel has shrunk it.
func Check(holds func(tc hegel.TestCase, g gomega.Gomega), options ...hegel.Option) {
	ginkgo.GinkgoHelper()
	var failure string
	err := hegel.Run(func(tc hegel.TestCase) {
		holds(tc, gomega.NewGomega(func(message string, _ ...int) {
			failure = message
			tc.FailNow()
		}))
	}, append([]hegel.Option{hegel.WithTestCases(cases)}, options...)...)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s", failure)
}
