package skift

import (
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
)

// ErrUserNode is the refusal docs/domain-model.md §Principal makes mill's
// own: a node whose assignee_kind is `user` is a gate, and mill never
// claims, completes, drops, reclassifies, or unlinks one — including a gate
// it filed itself. Skift permits all five to the operator's principal mill
// runs as, so nothing but this refuses them.
var ErrUserNode = errors.New("skift: the node is assigned to a user; mill does not act on gates")

// ErrFenced is a skift write refused because the lease presented is not the
// node's current one. It is the normal path for a stale worker, not an error
// to retry: the run is abandoned locally and the new holder owns it.
var ErrFenced = errors.New("skift: the lease is not the node's current one")

// ErrNotHolder is the [ErrFenced] refusal that says the lease is live and
// belongs to another principal: nothing was lost, and only its holder can
// write under it or release it.
var ErrNotHolder = errors.New("skift: the lease is held by another principal")

// UserNodeError names the node and the verb that was refused.
type UserNodeError struct {
	// Ref is the node reference.
	Ref string
	// Verb is what was refused: claim, complete, drop, reclassify, unlink.
	Verb string
}

func (e *UserNodeError) Error() string {
	return fmt.Sprintf("skift: refusing to %s %s: it is assigned to a user", e.Verb, e.Ref)
}

// Unwrap makes every refusal match [ErrUserNode].
func (e *UserNodeError) Unwrap() error { return ErrUserNode }

// NotReadyError is a claim on a node skift will not hand over, carrying the
// reasons `explain` gave. The work order's rule is to say why and stop
// rather than wait.
type NotReadyError struct {
	// Ref is the node reference.
	Ref string
	// Reasons is one sentence per condition of readiness that does not hold.
	Reasons []string
}

func (e *NotReadyError) Error() string {
	if len(e.Reasons) == 0 {
		return fmt.Sprintf("skift: %s is not claimable", e.Ref)
	}
	return fmt.Sprintf("skift: %s is not ready: %s", e.Ref, strings.Join(e.Reasons, "; "))
}

// The messages of skift's lease refusals (its internal/domain/lease.go).
// The wire carries no more than the code and the message, and the code is
// shared with every other precondition.
const (
	notLive  = "lease is not live"
	notHeld  = "lease is held by another principal"
	noLease  = "node is held by a lease and the write carries none"
	mismatch = "lease is not the node's current lease"
)

// refusal is the message of a FAILED_PRECONDITION, or "" for anything else.
func refusal(err error) string {
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) || connectErr.Code() != connect.CodeFailedPrecondition {
		return ""
	}
	return connectErr.Message()
}

// wrap turns a Connect failure into an error the run loop can classify,
// keeping the original for anything that wants to read the code. Only a
// lease refusal is [ErrFenced]: other preconditions name leases too, such
// as a completion refused by a blocker, which says how to release one.
func wrap(what string, err error) error {
	if err == nil {
		return nil
	}
	message := refusal(err)
	if strings.Contains(message, notHeld) {
		return fmt.Errorf("%s: %w: %w: %w", what, ErrFenced, ErrNotHolder, err)
	}
	for _, mark := range []string{notLive, noLease, mismatch} {
		if strings.Contains(message, mark) {
			return fmt.Errorf("%s: %w: %w", what, ErrFenced, err)
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}
