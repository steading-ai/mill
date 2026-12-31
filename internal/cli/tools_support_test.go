package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/structpb"

	harnessv1 "github.com/steading-ai/mill/gen/harness/v1"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/gen/mill/v1/millv1connect"
	"github.com/steading-ai/mill/internal/cli"
	"github.com/steading-ai/mill/internal/testsupport"
	"github.com/steading-ai/mill/internal/workflow"
)

// The operator tools are specified against a real service over a real
// socket, with a ledger a spec composed through the same Connect API a
// worker writes it with. Nothing here fakes the store: what these specs are
// about is what a tool prints for a given ledger, and a fake ledger would
// make them specs about the fake.

// ledger is a store client on a running service's socket. The spec process
// is the account the service runs as, so it holds the service role and may
// write the record a worker would have written.
func ledger(m mill) millv1connect.StoreServiceClient {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", m.socket)
		},
	}}
	return millv1connect.NewStoreServiceClient(client, "http://mill")
}

// runs is a ledger with one run in it, at whatever point a spec needs.
type runs struct {
	mill     mill
	store    millv1connect.StoreServiceClient
	workflow *millv1.Workflow
	lease    string
	run      *millv1.Run
	nodeRef  string
}

// openRun starts a service, pushes quick-fix, and opens a run on a node that
// follows it. The run is `running` with its workflow selected, which is the
// state every read tool is interesting about.
func openRun(ctx context.Context, nodeRef, nodeID string) *runs {
	GinkgoHelper()
	return openRunOn(ctx, serving(ctx), nodeRef, nodeID)
}

// openRunOn is openRun against a service the caller already started, which
// is how a spec puts a run in the ledger of a process that is also running a
// worker.
func openRunOn(ctx context.Context, m mill, nodeRef, nodeID string) *runs {
	GinkgoHelper()
	store := ledger(m)

	definition, skills, err := workflow.Load(quickFix)
	Expect(err).NotTo(HaveOccurred())
	for _, skill := range skills {
		_, err := store.PutSkill(ctx, connect.NewRequest(&millv1.PutSkillRequest{Skill: skill}))
		Expect(err).NotTo(HaveOccurred())
	}
	return openRunFollowing(ctx, m, definition, nodeRef, nodeID)
}

// openRunFollowing is openRunOn with the workflow the run follows given,
// for a spec that needs two runs on two definitions.
func openRunFollowing(ctx context.Context, m mill, definition *millv1.Workflow, nodeRef, nodeID string) *runs {
	GinkgoHelper()
	store := ledger(m)
	stored, err := store.PutWorkflow(ctx, connect.NewRequest(&millv1.PutWorkflowRequest{Workflow: definition}))
	Expect(err).NotTo(HaveOccurred())

	r := &runs{mill: m, store: store, workflow: stored.Msg.GetWorkflow(), lease: "01HZZZZZZZZZZZZZZZZZZZZZZ9", nodeRef: nodeRef}
	created, err := store.CreateRun(ctx, connect.NewRequest(&millv1.CreateRunRequest{
		LeaseId: r.lease, NodeId: nodeID, NodeRef: nodeRef, ContextId: nodeID,
		Generation: 1, WorkerRef: "spec@host", Branch: "mill/" + strings.ReplaceAll(nodeRef, "#", "-"),
	}))
	Expect(err).NotTo(HaveOccurred())
	r.run = created.Msg.GetRun()

	// Selection is a closed step run carrying the workflow id: the only
	// write that moves a run out of `selecting`.
	r.close(ctx, r.start(ctx, "select", millv1.StepKind_STEP_KIND_SKILL), &millv1.CloseStepRunRequest{
		WorkflowId: r.workflow.GetId(),
		Evidence: &millv1.Evidence{
			Kind:       millv1.EvidenceKind_EVIDENCE_KIND_STRUCTURED,
			Value:      &millv1.Evidence_Structured{Structured: structOf(map[string]any{"workflow": "quick-fix"})},
			VerifiedBy: "spec",
		},
	})
	// The toolchain step readied the machine and closed on its record, as
	// every run's first step does before a session runs (docs/sandbox.md
	// §"Preparatory steps").
	r.close(ctx, r.start(ctx, "toolchain", millv1.StepKind_STEP_KIND_PREPARATORY), &millv1.CloseStepRunRequest{
		Evidence: &millv1.Evidence{
			Kind:       millv1.EvidenceKind_EVIDENCE_KIND_EXIT,
			Value:      &millv1.Evidence_Exit{Exit: &harnessv1.ProcessExit{Status: 0}},
			Output:     "mise all tools are installed\n",
			VerifiedBy: "preparatory toolchain",
		},
	})
	return r
}

// start opens an attempt at a step.
func (r *runs) start(ctx context.Context, step string, kind millv1.StepKind) *millv1.StepRun {
	GinkgoHelper()
	started, err := r.store.StartStepRun(ctx, connect.NewRequest(&millv1.StartStepRunRequest{
		LeaseId: r.lease, RunId: r.run.GetId(), StepName: step, Kind: kind, WorkerRef: "spec@host",
	}))
	Expect(err).NotTo(HaveOccurred())
	return started.Msg.GetStepRun()
}

// close records the evidence that closes an attempt.
func (r *runs) close(ctx context.Context, sr *millv1.StepRun, request *millv1.CloseStepRunRequest) {
	GinkgoHelper()
	request.LeaseId = r.lease
	request.StepRunId = sr.GetId()
	request.Evidence.StepRunId = sr.GetId()
	_, err := r.store.CloseStepRun(ctx, connect.NewRequest(request))
	Expect(err).NotTo(HaveOccurred())
}

// closeGatherContext closes quick-fix's first step on an artifact digest,
// which is how a run reaches the step the read tools are interesting about.
func (r *runs) closeGatherContext(ctx context.Context, digest string) {
	GinkgoHelper()
	r.close(ctx, r.start(ctx, "gather-context", millv1.StepKind_STEP_KIND_SKILL), &millv1.CloseStepRunRequest{
		Evidence: &millv1.Evidence{
			Kind:       millv1.EvidenceKind_EVIDENCE_KIND_ARTIFACT,
			Value:      &millv1.Evidence_Artifact{Artifact: digest},
			VerifiedBy: "mill: skift accepted the artifact",
		},
	})
}

// fail records an attempt that ended badly, which is what a review round
// that found something looks like in the ledger.
func (r *runs) fail(ctx context.Context, step string, status int32) {
	GinkgoHelper()
	sr := r.start(ctx, step, millv1.StepKind_STEP_KIND_SKILL)
	_, err := r.store.FailStepRun(ctx, connect.NewRequest(&millv1.FailStepRunRequest{
		LeaseId: r.lease, StepRunId: sr.GetId(),
		Exit: processExit(status),
	}))
	Expect(err).NotTo(HaveOccurred())
}

// refuse records an attempt every request of which the upstream turned
// away: what a worker's FailStepRun call leaves on the ledger for mill#57's
// give-and-wait path, before the worker asks again.
func (r *runs) refuse(ctx context.Context, step string) *millv1.StepRun {
	GinkgoHelper()
	sr := r.start(ctx, step, millv1.StepKind_STEP_KIND_SKILL)
	_, err := r.store.FailStepRun(ctx, connect.NewRequest(&millv1.FailStepRunRequest{
		LeaseId: r.lease, StepRunId: sr.GetId(),
		Exit: &harnessv1.ProcessExit{Status: 1, Reason: harnessv1.ExitReason_EXIT_REASON_UPSTREAM_REFUSED},
	}))
	Expect(err).NotTo(HaveOccurred())
	return sr
}

// park trips the circuit breaker on the run, recording the gate a human is
// being asked to answer.
func (r *runs) park(ctx context.Context, gateNodeID string) {
	GinkgoHelper()
	_, err := r.store.Park(ctx, connect.NewRequest(&millv1.ParkRequest{
		LeaseId: r.lease, RunId: r.run.GetId(), GateNodeId: gateNodeID,
		Reason: millv1.ParkedReason_PARKED_REASON_RETRIES,
	}))
	Expect(err).NotTo(HaveOccurred())
}

// wait records the gate a run filed and is blocked on.
func (r *runs) wait(ctx context.Context, gateNodeID string, sr *millv1.StepRun) {
	GinkgoHelper()
	_, err := r.store.MarkWaiting(ctx, connect.NewRequest(&millv1.MarkWaitingRequest{
		LeaseId: r.lease, RunId: r.run.GetId(), GateNodeId: gateNodeID, StepRunId: sr.GetId(),
	}))
	Expect(err).NotTo(HaveOccurred())
}

// reload reads the run back.
func (r *runs) reload(ctx context.Context) *millv1.Run {
	GinkgoHelper()
	res, err := r.store.Inspect(ctx, connect.NewRequest(&millv1.InspectRequest{Id: r.run.GetId()}))
	Expect(err).NotTo(HaveOccurred())
	return res.Msg.GetSummary().GetRun()
}

// cli runs one command against this spec's service and returns its output.
func (r *runs) cli(ctx context.Context, args ...string) string {
	return r.mill.run(ctx, args...)
}

// gateFixture is a skift with a gate node in it, for the tools that resolve
// a gate node id to a reference and a title.
type gateFixture struct {
	service *testsupport.Skift
	graph   skiftv1connect.GraphServiceClient
	nodeRef string
	nodeID  string
	gateRef string
	gateID  string
	title   string
}

// skiftNode brings up a skift with one project and one node in it: the
// work a run is for, and the node a gate will hang off. The project names
// no repository; skiftNodeWith gives it one.
func skiftNode(ctx context.Context) *gateFixture {
	GinkgoHelper()
	return skiftNodeWith(ctx, "")
}

// skiftNodeWith is skiftNode with the project's repository set, which is
// what a run resolves its forge and its clone from.
func skiftNodeWith(ctx context.Context, vcsURL string) *gateFixture {
	GinkgoHelper()
	service := pg.StartSkift(ctx)
	graph := skiftv1connect.NewGraphServiceClient(service.Conn())
	_, err := graph.CreateProject(ctx, &skiftv1.CreateProjectRequest{
		RequestId: "cli-spec-project", Title: "mill cli specs", Slug: skiftProject, VcsUrl: vcsURL,
	})
	Expect(err).NotTo(HaveOccurred())

	created, err := graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
		RequestId: "cli-spec-node", Project: skiftProject,
		Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_CreateNode{CreateNode: &skiftv1.CreateNodeOp{
			Title: "the work the run is for", Body: "a node with a gate on it",
		}}}},
	})
	Expect(err).NotTo(HaveOccurred())
	f := &gateFixture{service: service, graph: graph, nodeRef: created.GetNodes()[0].GetReference()}
	f.nodeID = f.idOf(ctx, f.nodeRef)
	return f
}

// secondProject creates a second skift project beside the fixture's own,
// with the given slug and vcs_url, and one ready node in it — for the specs
// proving a worker's claim reaches across projects or stays confined to one.
func (g *gateFixture) secondProject(ctx context.Context, slug, vcsURL string) (project, nodeRef string) {
	GinkgoHelper()
	_, err := g.graph.CreateProject(ctx, &skiftv1.CreateProjectRequest{
		RequestId: "cli-spec-second-project", Title: "mill cli specs (second)", Slug: slug, VcsUrl: vcsURL,
	})
	Expect(err).NotTo(HaveOccurred())
	created, err := g.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
		RequestId: "cli-spec-second-node", Project: slug,
		Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_CreateNode{CreateNode: &skiftv1.CreateNodeOp{
			Title: "the work in the second project", Body: "a node with no gate on it",
		}}}},
	})
	Expect(err).NotTo(HaveOccurred())
	return slug, created.GetNodes()[0].GetReference()
}

// idOf is the node's ULID, which the ledger records and a patch response
// does not carry.
func (g *gateFixture) idOf(ctx context.Context, ref string) string {
	GinkgoHelper()
	res, err := g.graph.GetNode(ctx, &skiftv1.GetNodeRequest{
		Project: skiftProject, Node: ref, View: skiftv1.View_VIEW_FULL,
	})
	Expect(err).NotTo(HaveOccurred())
	return res.GetNode().GetId()
}

// fileGate files the gate a run is blocked on: the same patch mill's own
// CreateGate sends — a user-assignee child of the node, with a blocks edge
// into it, labelled with the run and the step.
func (g *gateFixture) fileGate(ctx context.Context, runID, step, title string) {
	GinkgoHelper()
	filed, err := g.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
		RequestId: "cli-spec-gate-" + step, Project: skiftProject,
		Ops: []*skiftv1.PatchOp{
			{Op: &skiftv1.PatchOp_CreateNode{CreateNode: &skiftv1.CreateNodeOp{
				Alias:        "gate",
				Title:        title,
				Body:         "the ask a person answers",
				Parent:       g.nodeRef,
				Kind:         "chore",
				AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_USER,
				Labels:       []string{"mill-gate", "mill-run-" + runID, "mill-step-" + step},
			}}},
			{Op: &skiftv1.PatchOp_AddEdge{AddEdge: &skiftv1.AddEdgeOp{
				From: "gate", To: g.nodeRef, Kind: skiftv1.EdgeKind_EDGE_KIND_BLOCKS,
			}}},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	g.gateRef = filed.GetNodes()[0].GetReference()
	g.gateID = g.idOf(ctx, g.gateRef)
	g.title = title
}

// answer applies one operation to the gate, as the person it was put to.
func (g *gateFixture) answer(ctx context.Context, op *skiftv1.PatchOp) {
	GinkgoHelper()
	_, err := g.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
		RequestId: "cli-spec-answer-" + g.gateRef, Project: skiftProject, Ops: []*skiftv1.PatchOp{op},
	})
	Expect(err).NotTo(HaveOccurred())
}

// complete completes the gate, which is a person's yes.
func (g *gateFixture) complete(ctx context.Context) {
	GinkgoHelper()
	g.answer(ctx, &skiftv1.PatchOp{Op: &skiftv1.PatchOp_CompleteNode{CompleteNode: &skiftv1.CompleteNodeOp{
		Node: g.gateRef, Result: &skiftv1.Result{Body: "the spec says yes"},
	}}})
}

// drop drops the gate, which leaves its edge blocking the node.
func (g *gateFixture) drop(ctx context.Context) {
	GinkgoHelper()
	g.answer(ctx, &skiftv1.PatchOp{Op: &skiftv1.PatchOp_DropNode{DropNode: &skiftv1.DropNodeOp{
		Node: g.gateRef, Reason: skiftv1.DropReason_DROP_REASON_NOT_VIABLE, Detail: "the spec says no",
	}}})
}

// waitingAtMerge is a run on the fixture's node, waiting on a merge gate
// filed in skift, whose implement attempts say how the work went.
func (g *gateFixture) waitingAtMerge(ctx context.Context) *runs {
	GinkgoHelper()
	r := openRun(ctx, g.nodeRef, g.nodeID)
	r.closeGatherContext(ctx, "sha256:"+strings.Repeat("a", 64))
	r.fail(ctx, "implement", 1)
	sr := r.start(ctx, "merge", millv1.StepKind_STEP_KIND_GATE)
	g.fileGate(ctx, r.run.GetId(), "merge", "Merge the pull request for "+g.nodeRef+"?")
	r.wait(ctx, g.gateID, sr)
	return r
}

// skiftProject is the project the CLI specs file their nodes in.
const skiftProject = "millcli"

// structOf builds a struct value for evidence.
func structOf(fields map[string]any) *structpb.Struct {
	GinkgoHelper()
	value, err := structpb.NewStruct(fields)
	Expect(err).NotTo(HaveOccurred())
	return value
}

// processExit is how a failed attempt's process ended.
func processExit(status int32) *harnessv1.ProcessExit {
	return &harnessv1.ProcessExit{Status: status}
}

// connectRequest is a Connect request, spelled once so a spec that makes one
// directly reads like the tools do.
func connectRequest[T any](message *T) *connect.Request[T] {
	return connect.NewRequest(message)
}

// lines splits output into its non-empty lines.
func lines(output string) []string {
	var out []string
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// rowMatching is the table row whose first cell satisfies match.
func rowMatching(output string, match func(key string) bool) string {
	for _, line := range lines(output) {
		if fields := strings.Fields(line); len(fields) > 0 && match(fields[0]) {
			return line
		}
	}
	return ""
}

// rowFor is the table row whose first cell is name.
func rowFor(output, name string) string {
	return rowMatching(output, func(key string) bool { return key == name })
}

// rowForStep is the table row whose first cell is a STEP key ending in
// "/name" — a by_step key carries the workflow's name and version ahead of
// the step name, so an exact match like rowFor's would miss it.
func rowForStep(output, name string) string {
	return rowMatching(output, func(key string) bool { return strings.HasSuffix(key, "/"+name) })
}

// runCLI runs one command and returns everything a shell would have seen —
// what it printed and what it failed with — for the specs about refusals.
// The command tree silences its own errors, because cli.Run is what prints
// them; this puts the two back together.
func runCLI(ctx context.Context, socket string, args ...string) (string, error) {
	GinkgoHelper()
	var stdout, stderr bytes.Buffer
	root := cli.NewRootCommand(&stdout, &stderr)
	root.SetArgs(runCLIArgs(socket, args))
	err := root.ExecuteContext(ctx)
	out := stdout.String() + stderr.String()
	if err != nil {
		out += "mill: " + err.Error() + "\n"
	}
	return out, err
}

// runCLIArgs is args with --socket appended and, when the target command
// itself takes --skift-socket and the caller did not already name one, a
// --skift-socket pointing at a path this process never listens on. An
// empty socket means the fixture was called before the service it needs was
// up, which is a bug in the spec, not a case to run against the production
// socket. runCLI and (mill).run/(mill).try all build their args through this
// one function.
func runCLIArgs(socket string, args []string) []string {
	GinkgoHelper()
	if socket == "" {
		panic("empty socket passed to runCLIArgs; start a service first, e.g. serving(ctx)")
	}
	if !slices.Contains(args, "--skift-socket") && commandTakesSkiftSocket(args) {
		args = append(args, "--skift-socket", filepath.Join(GinkgoT().TempDir(), "no-skift.sock"))
	}
	return append(args, "--socket", socket)
}

// commandTakesSkiftSocket is whether the command args resolve to declares
// its own --skift-socket flag: most of the command tree never reaches
// skift at all, and handing it an unknown flag is a sharper failure than
// the one the socket guard exists to catch.
func commandTakesSkiftSocket(args []string) bool {
	var stdout, stderr bytes.Buffer
	cmd, _, err := cli.NewRootCommand(&stdout, &stderr).Find(args)
	if err != nil {
		return false
	}
	return cmd.Flags().Lookup("skift-socket") != nil
}

var _ = Describe("runCLI's socket guard", Label("unit"), func() {
	It("panics naming serving(ctx) rather than dial the production socket when called with none", func() {
		Expect(func() { _, _ = runCLI(context.Background(), "", "status") }).To(PanicWith(ContainSubstring("serving(ctx)")))
	})

	It("appends a dead --skift-socket when the target command takes one", func() {
		Expect(runCLIArgs("/nonexistent/mill.sock", []string{"explain", "millcli#1"})).To(ContainElement("--skift-socket"))
	})

	It("does not hand an unknown flag to a command with no --skift-socket", func() {
		Expect(runCLIArgs("/nonexistent/mill.sock", []string{"status"})).NotTo(ContainElement("--skift-socket"))
	})
})

// nodeID is a ULID-shaped id for a node the ledger records but no skift
// holds, for the specs that need no skift at all.
func nodeID(n int) string {
	return fmt.Sprintf("01HZZZZZZZZZZZZZZZZZZZZZ%02d", n)
}

// blockReason is what the gate mill filed because it could not go on with a
// node says, or "" while there is none.
func (g *gateFixture) blockReason(ctx context.Context, project, ref string) string {
	GinkgoHelper()
	res, err := g.graph.ListNodes(ctx, &skiftv1.ListNodesRequest{
		Filter: &skiftv1.NodeFilter{Projects: []string{project}, Parent: ref, Labels: []string{"mill-blocked"}},
		View:   skiftv1.View_VIEW_FULL,
	})
	Expect(err).NotTo(HaveOccurred())
	if len(res.GetNodes()) == 0 {
		return ""
	}
	return res.GetNodes()[len(res.GetNodes())-1].GetBody()
}
