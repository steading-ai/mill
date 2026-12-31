package skift_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	"github.com/steading-ai/mill/internal/skift"
)

var _ = DescribeTable("The attempt that filed a gate",
	func(want int64, labels ...string) {
		Expect(skift.GateAttempt(&skiftv1.Node{Labels: labels})).To(Equal(want))
	},
	Entry("is read back from its label", int64(12), skift.GateLabel, skift.AttemptLabel(12)),
	Entry("is 0 for a gate that does not say", int64(0), skift.GateLabel, skift.StepLabel("merge")),
	Entry("is 0 for a label that names no number", int64(0), "mill-attempt-last"),
)
