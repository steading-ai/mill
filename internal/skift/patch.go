package skift

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
)

// ApplyPatch is the one door to every graph mutation mill makes. Before the
// patch is sent, every operation that would claim, complete, drop,
// reclassify, or unlink a node is checked against that node's assignee
// kind, and the whole patch is refused if any of them touches a user's node
// (docs/domain-model.md §Principal). The check is a read per named node,
// which is the price of the guarantee being in mill's code rather than in
// skift's policy — skift permits all five to the principal mill runs as.
func (c *Client) ApplyPatch(ctx context.Context, requestID, leaseID string, ops ...*skiftv1.PatchOp) (*skiftv1.ApplyPatchResponse, error) {
	if err := c.refuseGateWrites(ctx, ops); err != nil {
		return nil, err
	}
	res, err := c.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
		RequestId: requestID,
		Project:   c.project,
		LeaseId:   leaseID,
		Ops:       ops,
		View:      skiftv1.View_VIEW_REFS,
	})
	if err != nil {
		return nil, wrap("skift: apply patch", err)
	}
	return res, nil
}

// refuseGateWrites is the enforcement of mill's five refusals. Each verb is
// named so the error says which one was attempted.
func (c *Client) refuseGateWrites(ctx context.Context, ops []*skiftv1.PatchOp) error {
	for _, op := range ops {
		var ref, verb string
		switch o := op.GetOp().(type) {
		case *skiftv1.PatchOp_CompleteNode:
			ref, verb = o.CompleteNode.GetNode(), "complete"
		case *skiftv1.PatchOp_DropNode:
			ref, verb = o.DropNode.GetNode(), "drop"
		case *skiftv1.PatchOp_UpdateNode:
			// Reclassifying is changing who may finish a node. Every other
			// field of an update leaves the gate a gate.
			if o.UpdateNode.AssigneeKind == nil && o.UpdateNode.Assignee == nil {
				continue
			}
			ref, verb = o.UpdateNode.GetNode(), "reclassify"
		case *skiftv1.PatchOp_RemoveEdge:
			// Unlinking a gate is removing the edge by which it blocks. Both
			// ends are checked: the gate is the `from` of a blocks edge, and
			// a gate that contains something is the `to`.
			for _, end := range []string{o.RemoveEdge.GetFrom(), o.RemoveEdge.GetTo()} {
				if err := c.refuseIfUser(ctx, end, "unlink"); err != nil {
					return err
				}
			}
			continue
		default:
			continue
		}
		if err := c.refuseIfUser(ctx, ref, verb); err != nil {
			return err
		}
	}
	return nil
}

// refuseIfUser reads a node and refuses the verb when a user owns it. A
// reference the patch itself creates — an alias — names no node yet and
// cannot be a gate mill did not file, so a failed lookup is not a refusal.
func (c *Client) refuseIfUser(ctx context.Context, ref, verb string) error {
	if ref == "" {
		return nil
	}
	node, err := c.Node(ctx, ref)
	if err != nil {
		return nil //nolint:nilerr // an unresolvable reference is an alias, not a gate
	}
	if node.GetAssigneeKind() == skiftv1.AssigneeKind_ASSIGNEE_KIND_USER {
		return &UserNodeError{Ref: ref, Verb: verb}
	}
	return nil
}

// Complete finishes a node with a result and its artifacts. Completing is
// not an RPC: it is an ApplyPatch carrying a complete_node operation, and
// skift releases the lease inside that same patch — which is why the final
// step's usage is posted before this, why there is no Release on the done
// path, and why store.Done comes after it (docs/ledger.md §Resume).
func (c *Client) Complete(ctx context.Context, requestID, leaseID, ref string, result *skiftv1.Result) error {
	_, err := c.ApplyPatch(ctx, requestID, leaseID, &skiftv1.PatchOp{
		Op: &skiftv1.PatchOp_CompleteNode{CompleteNode: &skiftv1.CompleteNodeOp{
			Node:   ref,
			Result: result,
		}},
	})
	return err
}

// Comment adds a comment to a node: the last findings on a park.
func (c *Client) Comment(ctx context.Context, requestID, leaseID, ref, body string) error {
	_, err := c.ApplyPatch(ctx, requestID, leaseID, &skiftv1.PatchOp{
		Op: &skiftv1.PatchOp_AddComment{AddComment: &skiftv1.AddCommentOp{
			Node: ref,
			Body: body,
		}},
	})
	return err
}

// ResolveComment marks a comment resolved. Resolving, like adding, is not a
// write to the node it is on: skift fences node writes against whichever
// lease holds the node, but a comment "changes neither the node's row nor
// its readiness" (skift internal/domain/comment.go), so this needs no
// lease — the same exemption CommentFinding already relies on for
// AddComment.
func (c *Client) ResolveComment(ctx context.Context, requestID, commentID string) error {
	_, err := c.ApplyPatch(ctx, requestID, "", &skiftv1.PatchOp{
		Op: &skiftv1.PatchOp_ResolveComment{ResolveComment: &skiftv1.ResolveCommentOp{
			CommentId: commentID,
		}},
	})
	return err
}

// Gate is what a gate step or the circuit breaker asks a human.
type Gate struct {
	// Title is the gate node's title.
	Title string
	// Body is the ask.
	Body string
	// Blocks is the node the gate holds up: the run's own node.
	Blocks string
	// Labels are carried onto the gate node.
	Labels []string
}

// gateAlias names the created gate for the edge in the same patch.
const gateAlias = "gate"

// CreateGate files a human decision the only way skift allows: a node with
// assignee_kind `user`, a child of the run's node, with a blocks edge into
// it. One patch, so the gate and the edge that makes it block arrive
// together; the store records the id it returns before the lease is
// released (docs/architecture.md §"Gate steps").
func (c *Client) CreateGate(ctx context.Context, requestID, leaseID string, gate Gate) (*skiftv1.Node, error) {
	res, err := c.ApplyPatch(ctx, requestID, leaseID,
		&skiftv1.PatchOp{Op: &skiftv1.PatchOp_CreateNode{CreateNode: &skiftv1.CreateNodeOp{
			Alias:        gateAlias,
			Parent:       gate.Blocks,
			Kind:         "chore",
			Title:        gate.Title,
			Body:         gate.Body,
			AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_USER,
			Labels:       gate.Labels,
		}}},
		&skiftv1.PatchOp{Op: &skiftv1.PatchOp_AddEdge{AddEdge: &skiftv1.AddEdgeOp{
			From: gateAlias,
			To:   gate.Blocks,
			Kind: skiftv1.EdgeKind_EDGE_KIND_BLOCKS,
		}}},
	)
	if err != nil {
		return nil, err
	}
	ref, ok := res.GetAliases()[gateAlias]
	if !ok {
		return nil, fmt.Errorf("skift: the patch that filed the gate returned no %q alias", gateAlias)
	}
	return c.Node(ctx, ref)
}

// AttachText attaches an artifact carrying its own content to a node: a
// plan, a verdict, a step's summary. Every artifact mill attaches carries
// the run id in its metadata, which is how skift's side of a run joins to
// the ledger's.
func (c *Client) AttachText(ctx context.Context, requestID, leaseID, ref, name, description, body string, meta map[string]any) error {
	value, err := structpb.NewStruct(meta)
	if err != nil {
		return fmt.Errorf("skift: artifact %s metadata: %w", name, err)
	}
	_, err = c.ApplyPatch(ctx, requestID, leaseID, &skiftv1.PatchOp{
		Op: &skiftv1.PatchOp_AttachArtifact{AttachArtifact: &skiftv1.AttachArtifactOp{
			Node: ref,
			Artifact: &skiftv1.Artifact{
				Name:        name,
				Description: description,
				Parts: []*skiftv1.Part{{
					Content: &skiftv1.Part_Text{Text: &skiftv1.TextPart{
						Text:      body,
						MediaType: "text/markdown",
					}},
				}},
				Metadata: value,
			},
		}},
	})
	return err
}

// Artifacts are what a node carries. The `artifact` verifier reads them:
// evidence of that kind is a digest skift accepted, so skift is asked.
func (c *Client) Artifacts(ctx context.Context, ref string) ([]*skiftv1.Artifact, error) {
	res, err := c.graph.GetNode(ctx, &skiftv1.GetNodeRequest{
		Project: c.project,
		Node:    ref,
		View:    skiftv1.View_VIEW_FULL,
	})
	if err != nil {
		return nil, fmt.Errorf("skift: get artifacts of %s: %w", ref, err)
	}
	return res.GetArtifacts(), nil
}

// GateLabels are the labels mill puts on every gate it files: one saying
// mill filed it, one naming the run, one naming the step.
//
// They are how a gate is found again. Skift resolves references — `mill#7`
// — and never ids, so the id the ledger holds is not something skift can be
// asked for; a run's own gates are found among its node's children by these
// labels and matched on the id there. They are also how a worker finds a
// gate it filed before it crashed.
func GateLabels(runID, step string) []string {
	return []string{GateLabel, RunLabel(runID), StepLabel(step)}
}

// AttemptLabel names the attempt at a gate step that filed the gate. It is
// not one of [GateLabels], because a gate is searched for by an attempt
// later than the one that filed it.
func AttemptLabel(attempt int64) string {
	return attemptLabelPrefix + strconv.FormatInt(attempt, 10)
}

const attemptLabelPrefix = "mill-attempt-"

// GateAttempt is the attempt a gate says filed it, or 0 for a gate that does
// not say: one a mill older than [AttemptLabel] filed.
func GateAttempt(gate *skiftv1.Node) int64 {
	for _, label := range gate.GetLabels() {
		if n, ok := strings.CutPrefix(label, attemptLabelPrefix); ok {
			if attempt, err := strconv.ParseInt(n, 10, 64); err == nil {
				return attempt
			}
		}
	}
	return 0
}

// RunLabel names the run a gate belongs to.
func RunLabel(runID string) string { return "mill-run-" + runID }

// StepLabel names the step a gate belongs to.
func StepLabel(step string) string { return "mill-step-" + step }

// GateLabel marks every node mill files as a gate.
const GateLabel = "mill-gate"

// Gates are the user-assigned children of a node carrying every one of the
// given labels: the gates mill filed on it, and nothing a human filed for
// their own reasons.
//
// It exists for the one window the write order of docs/ledger.md §Resume
// cannot close. Filing a gate is skift first, store second: a crash between
// them leaves a gate skift has and the store does not, and a rerun that
// trusted the store alone would file a second one for the same step.
// Skift's graph is the source of truth for that single check, so the worker
// asks it before it files (docs/domain-model.md §Gate, "A gate is filed
// once").
//
// Status is deliberately not filtered. The gate is usually still open — that
// is what the crash left behind — but the node it blocks is not claimable
// until somebody answers it, so the rerun that finds it is often the one
// that follows the answer, and a search for open gates alone would miss the
// gate precisely when it is about to file a second.
func (c *Client) Gates(ctx context.Context, parent string, labels ...string) ([]*skiftv1.Node, error) {
	res, err := c.graph.ListNodes(ctx, &skiftv1.ListNodesRequest{
		Filter: &skiftv1.NodeFilter{
			Projects:     []string{c.project},
			Parent:       parent,
			AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_USER,
			Labels:       labels,
		},
		View: skiftv1.View_VIEW_FULL,
	})
	if err != nil {
		return nil, wrap("skift: list the gates on "+parent, err)
	}
	return res.GetNodes(), nil
}

// HealingLabel marks every node this package files for a healing reconciler
// (docs/architecture.md §"Failure and stop"). It is the shared marker
// [Client.Findings] lists project-wide by, independent of any one finding's
// own key — the analogue of [GateLabel] for a node an agent may claim rather
// than a person.
const HealingLabel = "mill-heal"

// KeyLabelPrefix begins every label [KeyLabel] produces, so a caller can
// recognize one among a node's labels without recomputing every possible
// key's hash.
const KeyLabelPrefix = "mill-heal-key-"

// KeyLabel is the deterministic label a filed node carries for one finding's
// key: short, and derived from the key alone, so a reconciler that filed a
// node on an earlier pass can recompute the same label from a finding it
// reads again and match the two without storing anything outside skift.
func KeyLabel(key string) string {
	sum := sha256.Sum256([]byte(key))
	return KeyLabelPrefix + hex.EncodeToString(sum[:])[:12]
}

// Finding is a non-gate node a healing reconciler files: a bug an agent may
// claim, not a decision only a person may make.
type Finding struct {
	// Title is the node's title.
	Title string
	// Body is the node's body.
	Body string
	// Labels are carried onto the node beside HealingLabel.
	Labels []string
}

// findingAlias names the created finding for the node lookup that follows in
// the same patch.
const findingAlias = "finding"

// FileFinding files a finding as its own node: no parent, no blocking edge —
// kind bug, assignee kind agent, priority P1, so an agent may claim it
// unprompted, unlike a gate that only a person may close.
func (c *Client) FileFinding(ctx context.Context, requestID string, finding Finding) (*skiftv1.Node, error) {
	res, err := c.ApplyPatch(ctx, requestID, "",
		&skiftv1.PatchOp{Op: &skiftv1.PatchOp_CreateNode{CreateNode: &skiftv1.CreateNodeOp{
			Alias:        findingAlias,
			Kind:         "bug",
			Title:        finding.Title,
			Body:         finding.Body,
			AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_AGENT,
			Priority:     skiftv1.Priority_PRIORITY_P1,
			Labels:       append([]string{HealingLabel}, finding.Labels...),
		}}},
	)
	if err != nil {
		return nil, err
	}
	ref, ok := res.GetAliases()[findingAlias]
	if !ok {
		return nil, fmt.Errorf("skift: the patch that filed the finding returned no %q alias", findingAlias)
	}
	return c.Node(ctx, ref)
}

// DropFinding drops a finding node whose condition no longer holds: the
// branch it named went green with nobody having claimed it.
func (c *Client) DropFinding(ctx context.Context, requestID, leaseID, ref, detail string) error {
	_, err := c.ApplyPatch(ctx, requestID, leaseID, &skiftv1.PatchOp{
		Op: &skiftv1.PatchOp_DropNode{DropNode: &skiftv1.DropNodeOp{
			Node:   ref,
			Reason: skiftv1.DropReason_DROP_REASON_NO_LONGER_RELEVANT,
			Detail: detail,
		}},
	})
	return err
}

// CommentFinding adds a comment to a finding node: a new head sha, or word
// that the branch it named is green again. It never touches the node's
// labels — skift fences an update_node against whatever lease holds the
// node, and a reconciler is never the holder of a claim someone else took on
// it, so add_comment, exempt from that fence, is the only write it can make
// on a claimed node.
func (c *Client) CommentFinding(ctx context.Context, requestID, ref, body string) error {
	_, err := c.ApplyPatch(ctx, requestID, "", &skiftv1.PatchOp{
		Op: &skiftv1.PatchOp_AddComment{AddComment: &skiftv1.AddCommentOp{Node: ref, Body: body}},
	})
	return err
}

// Findings is every open node in the client's own project carrying
// HealingLabel: every finding a healing reconciler has ever filed there and
// not yet dropped or completed, whichever key it was filed under. A caller
// matches a returned node back to a finding's key by scanning its labels for
// the prefix [KeyLabel] produces.
func (c *Client) Findings(ctx context.Context) ([]*skiftv1.Node, error) {
	res, err := c.graph.ListNodes(ctx, &skiftv1.ListNodesRequest{
		Filter: &skiftv1.NodeFilter{
			Projects: []string{c.project},
			Labels:   []string{HealingLabel},
			Status:   skiftv1.Status_STATUS_OPEN,
		},
		View: skiftv1.View_VIEW_FULL,
	})
	if err != nil {
		return nil, wrap("skift: list findings in "+c.project, err)
	}
	return res.GetNodes(), nil
}
