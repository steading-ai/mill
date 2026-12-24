package skift

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"connectrpc.com/connect"
)

var _ = DescribeTable("wrap reads a refusal as a lost lease only when it is one",
	func(code connect.Code, message string, fencedOut, notHolder bool) {
		err := wrap("skift: write", connect.NewError(code, errors.New(message)))
		Expect(errors.Is(err, ErrFenced)).To(Equal(fencedOut))
		Expect(errors.Is(err, ErrNotHolder)).To(Equal(notHolder))
	},
	Entry("a lease that ended", connect.CodeFailedPrecondition, "lease L: lease is not live", true, false),
	Entry("another principal's lease", connect.CodeFailedPrecondition, "lease L: lease is held by another principal", true, true),
	Entry("a write with no lease on a held node", connect.CodeFailedPrecondition,
		"node N: node is held by a lease and the write carries none", true, false),
	Entry("a lease that is not the node's", connect.CodeFailedPrecondition,
		"node N: lease is not the node's current lease", true, false),
	Entry("a completion past a blocker, which says how to release a lease", connect.CodeFailedPrecondition,
		"node p#1 cannot be completed: blocked by gate p#2; comment what you need on it and release your lease with reason gate: "+
			"an unsatisfied blocker keeps the node open", false, false),
	Entry("a policy refusal that names a lease", connect.CodePermissionDenied, "no rule permits agent release_lease", false, false),
)
