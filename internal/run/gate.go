package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/template"
	"time"

	"connectrpc.com/connect"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/check"
	"github.com/steading-ai/mill/internal/evidence"
	"github.com/steading-ai/mill/internal/forge"
	"github.com/steading-ai/mill/internal/notify"
	"github.com/steading-ai/mill/internal/skift"
	"github.com/steading-ai/mill/internal/workspace"
)

// The gate branch of the loop: docs/architecture.md §"Gate steps" and
// docs/domain-model.md §Gate, in that order.
//
// A gate step evaluates its `auto` predicate over the evidence prior steps
// closed on and the run's tier ([evaluate]). If it holds, the ledger records
// an auto-approval and nothing reaches skift at all. If it does not, the
// gate is filed in the three writes whose order is the whole of Invariant
// 12, and the run stops until somebody answers — except in single-run mode,
// where somebody is watching and [Runner.askNow] asks them.

// runGate evaluates a gate step's auto predicate and either records an
// auto-approval or files the gate.
func (r *Runner) runGate(ctx context.Context, s *state, step *millv1.Step, sr *millv1.StepRun, detail *millv1.InspectResponse) (result, error) {
	predicate := step.GetGate().GetAuto()
	env := newPredicateEnv(s.run, detail)
	approved, err := evaluate(predicate, env)
	// Why a name resolved to nothing, said out loud. A predicate that could
	// not be answered is false, and a human about to be asked a question
	// deserves to know it was the mill that could not answer rather than the
	// workflow that decided not to.
	for _, reason := range env.why() {
		r.options.Log.Info("gate predicate", "step", step.GetName(), "auto", predicate, "reason", reason)
		r.printf("  gate %s: %s\n", step.GetName(), reason)
	}
	if err != nil {
		// A predicate that does not parse is a workflow bug, and the safe
		// direction to be wrong in is a human: the gate is filed and the
		// reason is on the record.
		r.options.Log.Warn("gate predicate", "step", step.GetName(), "auto", predicate, "error", err)
		r.printf("  gate %s: %v; asking a human\n", step.GetName(), err)
		approved = false
	}
	if !approved {
		return result{}, r.fileGate(ctx, s, step, sr, detail)
	}
	r.printf("  gate %s auto-approved by %s\n", step.GetName(), predicate)
	out := result{autoApproved: true}
	claim, verified, err := r.approve(ctx, s, step, sr, detail)
	if err != nil {
		var mf mergeFinding
		if errors.As(err, &mf) {
			out.judgment = true
			out.feedback = mf.finding()
		} else if evidence.ChecksUnread(err) {
			out.feedback = err.Error()
		}
		return out, err
	}
	out.claim = claim
	out.verified = verified
	return out, nil
}

// approve is what an approved gate authorizes. A gate is a decision, and the
// workflow says what the decision is for: quick-fix's merge gate declares
// `status` evidence, which is the forge's word on the branch it just agreed
// to merge, so approving it merges. A gate declaring `gate` evidence is a
// decision about nothing but itself and authorizes no act.
//
// The evidence it returns alongside the claim, when not nil, is what the
// step closes on directly: a merge already read the forge's checks — or
// found nothing left to read, the pull request already merged — and the
// generic post-execute verification must not ask a second time (mill#62).
//
// The pull request the forge answers is checked against this run's own head
// before anything below acts on it: a `pr` step earlier in the same run
// already refuses a foreign head (execute.go's pullRequest), but a run
// restarted between `pr` and here can still find the branch reused by
// another generation by the time it reaches the gate (steading#17), and a
// merge must not catch that generation's pull request up or merge it.
func (r *Runner) approve(ctx context.Context, s *state, step *millv1.Step, sr *millv1.StepRun, detail *millv1.InspectResponse) (string, *evidence.Evidence, error) {
	if step.GetEvidence() != millv1.EvidenceKind_EVIDENCE_KIND_STATUS {
		return "", nil, nil
	}
	f := s.repo.Forge
	pr, err := f.PR(ctx, s.run.GetBranch())
	if err != nil {
		return "", nil, err
	}
	head, err := r.head(ctx, s)
	if err != nil {
		return "", nil, err
	}
	if err := checkForeignHead(s.run.GetBranch(), head, pr.HeadSHA); err != nil {
		return "", nil, err
	}
	var verified *evidence.Evidence
	if !pr.Merged() {
		if pr, err = r.catchUp(ctx, s, f, pr); err != nil {
			return "", nil, err
		}
		if pr, verified, err = r.mergeRetrying(ctx, s, f, pr, step, sr, detail); err != nil {
			return "", nil, err
		}
	} else {
		// The merge already happened; nothing the forge says about the
		// checks now may undo it, so nothing is asked (mill#62).
		verified = mergedStatus()
	}
	sha, err := f.MergeCommit(ctx, pr)
	if err != nil {
		return "", nil, err
	}
	s.mergeCommit = sha
	r.printf("  merged as %s\n", short(sha))
	return pr.HeadSHA, verified, nil
}

// mergedStatus is the status evidence a merge gate closes on when it finds
// the pull request already merged, built from that fact directly rather
// than read from the forge (see approve). VerifiedAt is a store-assigned
// column (internal/store/convert.go), not read from here.
func mergedStatus() *evidence.Evidence {
	return &evidence.Evidence{Value: &millv1.Evidence{
		Kind:       millv1.EvidenceKind_EVIDENCE_KIND_STATUS,
		Value:      &millv1.Evidence_Status{Status: string(forge.Success)},
		VerifiedBy: "evidence.status: the pull request was already merged",
	}}
}

// catchUp runs the workspace's local git catch-up against the pull
// request's target, merging it into the run's branch and pushing when the
// target moved since the branch diverged. It returns the pull request
// re-read after a catch-up that merged, since the self-merge just moved the
// branch's head on the forge and the pr the caller holds now names a stale
// one; it returns pr unchanged when catch-up found nothing to do.
func (r *Runner) catchUp(ctx context.Context, s *state, f forge.Forge, pr forge.PullRequest) (forge.PullRequest, error) {
	catchUp, err := s.workspace.CatchUp(ctx, workspace.CatchUpRequest{Target: pr.Target})
	if err != nil {
		return forge.PullRequest{}, err
	}
	if len(catchUp.Overlap) > 0 {
		return forge.PullRequest{}, &catchUpOverlapError{target: pr.Target, files: catchUp.Overlap}
	}
	if !catchUp.Merged {
		return pr, nil
	}
	r.printf("  caught up with %s at %s\n", pr.Target, short(catchUp.SHA))
	if pr, err = f.PR(ctx, s.run.GetBranch()); err != nil {
		return forge.PullRequest{}, err
	}
	// Nothing else ran on this tree: the merge just landed unreviewed, so
	// the checks a step would have run had one run after catch-up run now,
	// against what catch-up actually produced, before the forge is asked to
	// merge it (mill#52 — two changes with no file in common still combined
	// into a tree that would not start).
	if err := r.checkCaughtUp(ctx, s); err != nil {
		return forge.PullRequest{}, err
	}
	return pr, nil
}

// mergeRetryBudget bounds how many times mergeRetrying asks the forge to
// merge inside one step attempt. A refusal still unresolved after this many
// attempts is not the self-clearing transient this loop exists to absorb,
// and surfaces as an ordinary step failure instead of retrying forever
// (mill#42).
const mergeRetryBudget = 5

// mergeRetrying asks the forge to merge, absorbing — inside this one
// attempt, without spending one of the step's own retries — a refusal that
// names its own transience through [forge.MergeRefusedError.Pending] or
// [forge.MergeRefusedError.Conflict], the signal [forge.Retryable] reports
// on. A pending refusal is the forge still computing mergeability after a
// push, which clears on its own, so this waits [Options.MergeRetryWait] and
// asks again. A conflict is the target having moved again after catchUp
// last ran, which a fresh catchUp resolves the same way the first one did.
// Anything else, or the budget spent, propagates unchanged and fails the
// step exactly as it did before this existed.
//
// The forge's checks on the head are read, through [Runner.checkBeforeMerge],
// immediately before the first merge attempt and again after any conflict's
// own catchUp — the only place inside this loop a push can move the head —
// so that whichever head is actually handed to f.Merge was checked right
// before it was (mill#62). A bare pending-mergeability refusal does not
// re-trigger a check: the head has not moved, so there is nothing new to ask
// the forge about.
func (r *Runner) mergeRetrying(ctx context.Context, s *state, f forge.Forge, pr forge.PullRequest, step *millv1.Step, sr *millv1.StepRun, detail *millv1.InspectResponse) (forge.PullRequest, *evidence.Evidence, error) {
	verified, err := r.checkBeforeMerge(ctx, s, step, sr, detail, pr.HeadSHA)
	if err != nil {
		return forge.PullRequest{}, nil, err
	}
	for attempt := 0; ; attempt++ {
		merged, err := f.Merge(ctx, pr)
		if err == nil {
			return merged, &verified, nil
		}
		var refused *forge.MergeRefusedError
		if attempt >= mergeRetryBudget-1 || !errors.As(err, &refused) || !forge.Retryable(refused) {
			return forge.PullRequest{}, nil, err
		}
		if refused.Conflict {
			if pr, err = r.catchUp(ctx, s, f, pr); err != nil {
				return forge.PullRequest{}, nil, err
			}
			if verified, err = r.checkBeforeMerge(ctx, s, step, sr, detail, pr.HeadSHA); err != nil {
				return forge.PullRequest{}, nil, err
			}
			continue
		}
		select {
		case <-ctx.Done():
			return forge.PullRequest{}, nil, ctx.Err()
		case <-time.After(r.options.MergeRetryWait):
		}
	}
}

// checkBeforeMerge reads the forge's checks on sha, the head about to be
// merged, through the same `status` verifier a merge gate's own evidence
// declares — the one implementation of what `status` evidence means and how
// long a pending one waits (evidence.Step.statusPolicy), rather than a
// second one grown here. A pass is returned for the caller to close the step
// on directly; a pending read propagates unchanged, for the run loop's own
// bounded wait, and so does a read the forge refused, which names nothing in
// the tree to fix (mill#97); anything else becomes a [mergeFinding], so
// nothing is merged (mill#62).
func (r *Runner) checkBeforeMerge(ctx context.Context, s *state, step *millv1.Step, sr *millv1.StepRun, detail *millv1.InspectResponse, sha string) (evidence.Evidence, error) {
	verified, err := r.verify(ctx, s, step, sr, detail, result{claim: sha})
	if err != nil && !evidence.Pending(err) && !evidence.ChecksUnread(err) {
		return evidence.Evidence{}, &checksFailedError{err: err}
	}
	return verified, err
}

// checksFailedError is a merge gate's pre-merge read of the forge's checks
// on the head it was about to merge, refused: the forge reports them as
// failed, or they never settled inside the workflow's status timeout.
// Nothing is merged (mill#62).
type checksFailedError struct {
	err error
}

func (e *checksFailedError) Error() string { return e.err.Error() }

func (e *checksFailedError) Unwrap() error { return e.err }

// finding is the judgment feedback that sends the run back through
// `implement` to fix what the forge reported.
func (e *checksFailedError) finding() string {
	return fmt.Sprintf("The merge gate read the forge's checks on the pull request's head before merging it, and %s. "+
		"Nothing was merged: fix what the checks reported and commit it, the same way you would any other change.\n", e.err)
}

// mergeFinding is an error from approve that is not the mill's own plumbing
// failing but a fact about the tree the merge gate found: something a
// session should read and act on, not a step that failed on its own terms.
// runGate turns one of these into a judgment, the same way a reviewer's
// revise verdict is (docs/domain-model.md §Verdict).
type mergeFinding interface {
	error
	finding() string
}

// catchUpOverlapError is a merge gate's catch-up that found the target had
// moved on since the branch diverged, and that the two sides touched a file
// in common: not something to finish without a review.
type catchUpOverlapError struct {
	target string
	files  []string
}

func (e *catchUpOverlapError) Error() string {
	return fmt.Sprintf("catching up with %s touched %s, which this branch also changed; a review is needed before merging",
		e.target, strings.Join(e.files, ", "))
}

// finding is the judgment feedback that sends the run back through
// `implement` and `commit` to resolve what catch-up left staged.
func (e *catchUpOverlapError) finding() string {
	var b strings.Builder
	b.WriteString("Catching up with the target branch touched files this branch's own commits also touched, so the merge could not finish without a review:\n\n")
	for _, f := range e.files {
		fmt.Fprintf(&b, "- %s\n", f)
	}
	b.WriteString("\nIf `git status` shows conflict markers in the working tree, resolve them by editing the files, the same way you would any other change. If it does not, the two sides merged cleanly and there is nothing to resolve. Either way, do not run `git merge` or commit yourself: the merge is already staged, and `commit` finishes it.\n")
	return b.String()
}

// catchUpCheckError is a merge gate's catch-up that merged cleanly — no file
// in common with the target, so no review was needed — but left a tree that
// fails a check the workflow would have run had a step run after catch-up.
// Two changes with no file in common can still combine into something
// broken (mill#52), and nothing else tests that combination before the
// forge is asked to merge it.
type catchUpCheckError struct {
	step, reason, stderr string
}

func (e *catchUpCheckError) Error() string {
	return fmt.Sprintf("catching up merged cleanly, but %s failed against the merged tree: %s", e.step, e.reason)
}

// finding is the judgment feedback that sends the run back through
// `implement` to fix what the check found.
func (e *catchUpCheckError) finding() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Catching up with the target branch merged cleanly, but %s failed against the merged tree: %s\n", e.step, e.reason)
	if e.stderr != "" {
		b.WriteString("\n")
		b.WriteString(e.stderr)
		b.WriteString("\n")
	}
	b.WriteString("\nThe merge is already staged on the branch: fix what the check found and commit it, the same way you would any other change.\n")
	return b.String()
}

// checksBetween is the check-kind steps a workflow runs strictly between two
// named steps, in the order the workflow defines them.
func checksBetween(workflow *millv1.Workflow, after, before string) []*millv1.Step {
	var steps []*millv1.Step
	inSpan := false
	for _, step := range workflow.GetSteps() {
		if step.GetName() == before {
			break
		}
		if inSpan && step.GetKind() == millv1.StepKind_STEP_KIND_CHECK {
			steps = append(steps, step)
		}
		if step.GetName() == after {
			inSpan = true
		}
	}
	return steps
}

// checkCaughtUp runs the workflow's own pre-merge checks — every
// `check`-kind step between `commit` and `merge` — against the tree a clean
// catch-up merge just produced. Nothing else runs on that tree otherwise:
// catch-up merged, signed and pushed it directly, with no step and no
// review in between.
func (r *Runner) checkCaughtUp(ctx context.Context, s *state) error {
	for _, step := range checksBetween(s.workflow, "commit", "merge") {
		checkCtx, cancel := stepContext(ctx, step)
		res, err := check.Run(checkCtx, s.workspace, check.Request{
			Name:        step.GetName(),
			Check:       step.GetCheck(),
			WorkflowDir: r.options.WorkflowDir,
		})
		cancel()
		if err != nil {
			return err
		}
		if !res.Passed {
			return &catchUpCheckError{step: step.GetName(), reason: res.Reason, stderr: strings.TrimRight(res.Stderr, "\n")}
		}
	}
	return nil
}

// fileGate is the three writes, in the one order that survives a crash at
// any point: the patch that creates the gate and its blocking edge, the
// store's record of the gate id, then the release. A crash between the last
// two leaves a gate the store already knows about and will not file twice
// (Invariant 12); a crash between the first two is what [findFiledGate]
// exists for.
func (r *Runner) fileGate(ctx context.Context, s *state, step *millv1.Step, sr *millv1.StepRun, detail *millv1.InspectResponse) error {
	err := r.file(ctx, s, step, sr, detail)
	switch {
	case err == nil:
		return errReleased
	case errors.Is(err, errAnswered), errors.Is(err, errReleased):
		return err
	default:
		// Filing is the mill's own bookkeeping, not the step's work: a
		// patch skift refused or a store write that failed is not a gate
		// a human declined, and parking the run on it would ask somebody to
		// answer a question that was never put to them.
		return fmt.Errorf("%w: filing the %s gate: %w", errAborted, step.GetName(), err)
	}
}

// errAborted ends a run without parking it. The circuit breaker is for work
// that failed; this is for the mill failing to keep its own record, which a
// human answers by looking at the worker, not at the node.
var errAborted = errors.New("run: aborted")

// file is fileGate's three writes, so that everything they can go wrong with
// is one error to classify.
func (r *Runner) file(ctx context.Context, s *state, step *millv1.Step, sr *millv1.StepRun, detail *millv1.InspectResponse) error {
	gate, err := r.findFiledGate(ctx, s, step, detail)
	if err != nil {
		return err
	}
	if gate == nil {
		ask, err := r.renderAsk(ctx, s, step, detail)
		if err != nil {
			return err
		}
		gate, err = s.skift.CreateGate(ctx,
			skift.RequestID(s.run.GetId(), step.GetName(), sr.GetAttempt()), s.leaseID(),
			skift.Gate{
				Title:  ask.title,
				Body:   ask.body,
				Blocks: s.node.GetReference(),
				Labels: append(skift.GateLabels(s.run.GetId(), step.GetName()), skift.AttemptLabel(sr.GetAttempt())),
			})
		if err != nil {
			return err
		}
		if err := s.activity.Record(&millv1.Activity{
			Source: millv1.ActivitySource_ACTIVITY_SOURCE_MILL,
			Body: &millv1.Activity_GateFiled{GateFiled: &millv1.GateFiled{
				Kind:    string(noticeKind(step)),
				NodeId:  gate.GetId(),
				NodeRef: gate.GetReference(),
				Title:   ask.title,
			}},
		}); err != nil {
			return err
		}
		if err := s.activity.Close(); err != nil {
			return err
		}
		detachActivitySink(s)
		s.activity = nil
		// Only for a gate this attempt filed. A gate found already filed is
		// one somebody has already been told about, and telling them again
		// is the second message a crash recovery must not send.
		r.notified(ctx, s, sr.GetId(), notify.Notice{
			Kind:  noticeKind(step),
			Gate:  gate.GetReference(),
			Title: ask.title,
			Body:  ask.body,
		})
	}
	// The attempt stays open across the wait; its credential does not. The
	// token is revoked before the store forgets which lease fences this
	// run, because a revocation is a store write like any other.
	if s.token != "" {
		if _, err := call(ctx, r.options.Store.RevokeStepToken, &millv1.RevokeStepTokenRequest{
			LeaseId:     s.leaseID(),
			StepTokenId: s.token,
		}); err != nil {
			return err
		}
	}
	if _, err := call(ctx, r.options.Store.MarkWaiting, &millv1.MarkWaitingRequest{
		LeaseId:    s.leaseID(),
		RunId:      s.run.GetId(),
		GateNodeId: gate.GetId(),
		StepRunId:  sr.GetId(),
	}); err != nil {
		return err
	}
	// Single-run mode: there is a person watching, so the ask goes to them
	// rather than to nobody. The lease is not released and this attempt is
	// not closed; the next pass of the loop is the ordinary resume through
	// a gate, reading the answer they just wrote.
	//
	// A question withdrawn by a stop is answered by nobody here, so the run
	// is left as a worker leaves it, and the release has to land even when
	// the stop was a kill.
	if r.options.Answers != nil {
		if err := r.askNow(ctx, s, gate); !errors.Is(err, errWithdrawn) && !errors.Is(err, errUnrecorded) {
			return err
		}
		var cancel context.CancelFunc
		ctx, cancel = stopping(ctx)
		defer cancel()
	}
	if err := r.options.Skift.Release(ctx, s.leaseID(), skiftv1.ReleaseReason_RELEASE_REASON_GATE, "gate "+gate.GetReference()); err != nil {
		return err
	}
	r.printf("  gate %s filed as %s; waiting on a human\n", step.GetName(), gate.GetReference())
	return nil
}

// askNow puts a gate to the person running `mill run` and writes their
// answer to skift as theirs.
//
// The gate is filed and recorded first, in the same writes and the same
// order a worker uses, so a process killed while the question is on screen
// leaves exactly what a worker's crash leaves. What single-run mode skips is
// the release: the lease is still held, so the run reads the answer instead
// of waiting to be claimed again.
//
// That matters beyond convenience. Skift's rule is that a dropped gate
// never satisfies the edge out of it, so a node whose gate was denied is
// never ready again — a run that had released its lease could not be claimed
// back to record the denial (skift's docs/domain-model.md §Gates).
//
// A process asked to stop withdraws the question and returns
// [errWithdrawn]: no work is in flight to finish, only a person thinking,
// and whoever interrupted the question did not answer it.
func (r *Runner) askNow(ctx context.Context, s *state, gate *skiftv1.Node) error {
	asking, withdraw := context.WithCancel(s.processContext())
	defer withdraw()
	go func() {
		select {
		case <-s.draining:
			withdraw()
		case <-asking.Done():
		}
	}()
	approved, err := r.options.Answers.Answer(asking, Ask{
		NodeRef: s.node.GetReference(),
		GateRef: gate.GetReference(),
		Title:   gate.GetTitle(),
		Body:    gate.GetBody(),
	})
	if err != nil {
		if asking.Err() != nil {
			return errWithdrawn
		}
		return err
	}
	answer := "Denied at the terminal, under `mill run`, by the person the gate was put to."
	if approved {
		answer = "Approved at the terminal, under `mill run`, by the person the gate was put to."
	}
	// As the person, never as the mill: no lease, and a request id that
	// does not begin with mill's prefix (docs/domain-model.md §Principal).
	if err := r.options.Skift.AnswerGate(ctx,
		skift.UserRequestIDPrefix+gate.GetId(), gate.GetReference(), approved,
		&skiftv1.Result{Body: answer}); err != nil {
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			return err
		}
		// Mill runs as an agent, which skift refuses a gate's
		// answer: the write would be mill's, whoever typed it.
		r.printf("  that answer is not recorded: skift refuses it to the principal mill runs as (%s).\n"+
			"  Answer %s from your own account: `skift complete %s --result \"...\"` to approve,\n"+
			"  `skift drop %s --reason not_viable` to deny.\n", connect.CodeOf(err), gate.GetReference(), gate.GetReference(), gate.GetReference())
		return errUnrecorded
	}
	// MarkWaiting took the lease off the run, because for a worker that is
	// where the run stops. This one has not stopped: the same lease, which
	// skift still holds, goes back on so that the writes which follow are
	// fenced by it again.
	leased, err := call(ctx, r.options.Store.SetLease, &millv1.SetLeaseRequest{
		LeaseId:   s.leaseID(),
		RunId:     s.run.GetId(),
		WorkerRef: r.options.WorkerRef,
	})
	if err != nil {
		return err
	}
	s.run = leased.GetRun()
	// The run held no lease while the question was up, so a rerun may have
	// sent the work back in the meantime and paid for its attempts.
	if err := r.restoreRetried(ctx, s); err != nil {
		return err
	}
	r.printf("  gate %s answered at the terminal: %s\n", gate.GetReference(), decision(approved))
	return errAnswered
}

// errAnswered ends a gate step's attempt without closing or failing it: the
// gate has an answer, and the loop's next pass reads it on the same branch a
// worker takes when it is claimed again.
var errAnswered = errors.New("run: the gate was answered")

// errUnrecorded is an answer skift would not take from mill's principal. The
// gate stays open and the run waits on it, as a worker's does.
var errUnrecorded = errors.New("run: the gate's answer could not be recorded")

// errWithdrawn is a question the process stopped asking before anybody
// answered it. The gate stays open in skift.
var errWithdrawn = errors.New("run: the gate's question was withdrawn")

// findFiledGate is the answer to the one window the write order cannot
// close. `ApplyPatch` comes before the store's record of the gate id, so a
// process that dies between them leaves a gate skift has and the ledger
// does not; a rerun that trusted the ledger alone would file a second one
// for the same step. Skift's graph is the source of truth for that single
// check, and mill's own labels — the run and the step — say which gate is
// this step's rather than some other child a human filed.
//
// A gate found this way is recorded and waited on exactly as one just filed
// is, whether or not it has already been answered. Making the answered case
// its own path would buy one claim cycle in a crash recovery and cost a
// second way for a gate to close; the run is marked waiting, the lease goes
// back, and the ordinary resume branch reads the answer on the next claim.
//
// A gate asked about work that has since been superseded is not this
// step's, answered or not. The gate carries the number of the attempt that
// filed it, and attempts only count up, so every gate up to the newest
// superseded attempt was asked before the redo and every gate after it since.
// The attempt that filed a gate need not be superseded itself: one that died
// before the ledger heard of its gate is `aborted`, and a later attempt
// waited on it.
//
// Nothing else in the loop reads skift to decide what to write. This does,
// and the reason is written into docs/ledger.md §Resume beside it.
func (r *Runner) findFiledGate(ctx context.Context, s *state, step *millv1.Step, detail *millv1.InspectResponse) (*skiftv1.Node, error) {
	gates, err := s.skift.Gates(ctx, s.node.GetReference(),
		skift.GateLabels(s.run.GetId(), step.GetName())...)
	if err != nil {
		return nil, err
	}
	if redone := lastSuperseded(detail, step.GetName()); redone > 0 {
		gates = slices.DeleteFunc(gates, func(gate *skiftv1.Node) bool {
			return skift.GateAttempt(gate) <= redone
		})
	}
	if len(gates) == 0 {
		return nil, nil
	}
	// The newest, in the vanishing case of more than one: a gate filed by a
	// generation that restart has already retired shares no run id, so the
	// labels have narrowed this to this run's own attempts at this step.
	filed := gates[len(gates)-1]
	r.printf("  gate %s was already filed as %s; not filing another\n", step.GetName(), filed.GetReference())
	return filed, nil
}

// gateByID is the gate the ledger recorded, read back from skift.
//
// It is a search rather than a lookup because skift resolves references and
// not ids — `mill#7` is a reference, the ULID beside it is not something the
// API can be asked for — and what the ledger holds, correctly, is the id.
// Mill's own labels narrow the node's children to this run's gates, and the
// id picks the one out.
func (r *Runner) gateByID(ctx context.Context, s *state, id string) (*skiftv1.Node, error) {
	gates, err := s.skift.Gates(ctx, s.node.GetReference(),
		skift.GateLabel, skift.RunLabel(s.run.GetId()))
	if err != nil {
		return nil, err
	}
	for _, gate := range gates {
		if gate.GetId() == id {
			return gate, nil
		}
	}
	return nil, fmt.Errorf("run %s: gate %s is not a gate on %s", s.run.GetId(), id, s.node.GetReference())
}

// resumeGate is the branch at the top of the loop: a run whose gate is
// already filed reads it rather than filing another. A gate that is done
// closes the step with `gate` evidence; a gate a human disposed of instead
// of completing is a denial, and fails the run.
func (r *Runner) resumeGate(ctx context.Context, s *state, step *millv1.Step, detail *millv1.InspectResponse) error {
	gate, err := r.gateByID(ctx, s, s.run.GetGateNodeId())
	if err != nil {
		return err
	}
	sr := latestStepRun(detail, step.GetName())
	if sr == nil {
		return fmt.Errorf("run %s: gate %s is filed but has no attempt", s.run.GetId(), step.GetName())
	}
	if gate.GetStatus() == skiftv1.Status_STATUS_OPEN {
		// Nobody has answered yet. A node blocked by an open gate is not in
		// the ready set, so this is a `mill run` aimed at it by hand; give
		// the lease back and leave the run exactly as it was.
		if err := r.options.Skift.Release(ctx, s.leaseID(),
			skiftv1.ReleaseReason_RELEASE_REASON_GATE, "gate "+gate.GetReference()); err != nil {
			return err
		}
		r.printf("  gate %s is still open; %s waits\n", gate.GetReference(), s.node.GetReference())
		return errReleased
	}

	if err := r.reopenActivity(s, step, sr); err != nil {
		return err
	}
	// closeStep and denyGate below already end the writer on success; this
	// only catches a failure between here and there, which would otherwise
	// leave the reopened writer open (mill#30). abortActivity is idempotent,
	// so it is a no-op once either has already closed the attempt.
	defer abortActivity(s)

	switch gate.GetStatus() {
	case skiftv1.Status_STATUS_DONE:
		verified, err := evidence.Verify(ctx, millv1.EvidenceKind_EVIDENCE_KIND_GATE, evidence.Step{
			Name:       step.GetName(),
			Definition: step,
			Workflow:   s.workflow,
			Claim:      gate.GetId(),
			Gates:      gates{runner: r, state: s},
			Now:        r.options.Now,
		})
		if err != nil {
			return err
		}
		// The attempt that filed the gate is the attempt that closes on it:
		// the step has one step run, not two, because waiting for a human
		// is not a second try at anything.
		return r.closeStep(ctx, s, sr, step, verified, result{claim: gate.GetId()})

	default:
		return r.denyGate(ctx, s, step, sr, gate)
	}
}

// denyGate ends a run whose gate a human disposed of rather than completing.
// The step's deny_result goes on the node as a comment, so whoever asked for
// the work is told why it stopped. The node is left open: a dropped gate
// never satisfies its edge, and skift does not complete a node past one. What
// happens to it next is a person's call. skift first, store second, as
// everywhere else, and the lease last: the store's write needs it.
func (r *Runner) denyGate(ctx context.Context, s *state, step *millv1.Step, sr *millv1.StepRun, gate *skiftv1.Node) error {
	body := step.GetGate().GetDenyResult()
	if body == "" {
		body = fmt.Sprintf("The %s gate was not approved.", step.GetName())
	}
	ref := s.node.GetReference()
	comment := fmt.Sprintf("%s\n\nGate %s was dropped, so the run stopped and this node is still open. "+
		"A dropped gate blocks the node for as long as its blocks edge is there. To give up, drop the node. "+
		"To try again, run `mill restart %s`, then remove that edge "+
		"(a `remove_edge` op in `skift patch apply`).", strings.TrimSpace(body), gate.GetReference(), ref)
	if err := s.skift.Comment(ctx,
		skift.RequestID(s.run.GetId(), "denied-"+gate.GetId(), s.run.GetGeneration()), s.leaseID(),
		ref, comment); err != nil {
		return err
	}
	if err := r.endActivity(ctx, s, step, sr, millv1.StepRunStatus_STEP_RUN_STATUS_FAILED, millv1.EvidenceKind_EVIDENCE_KIND_GATE, "gate denied"); err != nil {
		return err
	}
	if _, err := call(ctx, r.options.Store.Fail, &millv1.FailRequest{
		LeaseId: s.leaseID(),
		RunId:   s.run.GetId(),
		Reason:  fmt.Sprintf("gate %s was denied at step %s", gate.GetReference(), step.GetName()),
	}); err != nil {
		return err
	}
	if err := r.options.Skift.Release(ctx, s.leaseID(),
		skiftv1.ReleaseReason_RELEASE_REASON_GATE, "gate "+gate.GetReference()+" denied"); err != nil {
		return err
	}
	r.printf("  gate %s was denied; %s stops here and is left open\n", step.GetName(), ref)
	return errReleased
}

// ask is a gate's rendered title and body.
type ask struct {
	title string
	body  string
}

// renderAsk fills the gate's templates from the run. The fields are the ones
// docs/domain-model.md §Gate names: which node, which step, and the
// artifacts the decision is about.
func (r *Runner) renderAsk(ctx context.Context, s *state, step *millv1.Step, detail *millv1.InspectResponse) (ask, error) {
	data := r.templateData(s, step)
	funcs := r.askFuncs(ctx, s, detail)
	title, err := renderWith(step.GetGate().GetAsk().GetTitle(), data, funcs)
	if err != nil {
		return ask{}, err
	}
	body, err := renderWith(step.GetGate().GetAsk().GetBody(), data, funcs)
	if err != nil {
		return ask{}, err
	}
	return ask{title: title, body: body}, nil
}

// askFuncs are the two functions a gate's ask may call, and the reason the
// ask is more than the run's own facts.
//
// A gate is answered by reading, and what is being read is regularly a step's
// artifact: `feature`'s plan gate asks a person to approve a plan, and a
// question that does not carry the plan is a question that cannot be answered
// where it is asked. The artifact is on the node in skift, so `artifact`
// fetches it and `head` cuts it to the length a notification can carry.
//
// Neither ever fails the ask. An artifact that is not there yields a line
// saying so and the gate is filed regardless: a person who has to open skift
// to read the plan is a worse outcome than a run that stops, and stopping the
// run is what an error here would do (docs/domain-model.md §Gate).
func (r *Runner) askFuncs(ctx context.Context, s *state, detail *millv1.InspectResponse) template.FuncMap {
	return template.FuncMap{
		"artifact": func(step string) string { return r.artifactOf(ctx, s, detail, step) },
		"head":     head,
	}
}

// artifactOf is the text of a step's artifact evidence, read from skift.
// The ledger holds the digest of what was attached, not the bytes, so the
// node is where the bytes are.
func (r *Runner) artifactOf(ctx context.Context, s *state, detail *millv1.InspectResponse, step string) string {
	digest := ""
	for _, d := range detail.GetSteps() {
		if d.GetStepRun().GetStepName() == step &&
			d.GetEvidence().GetKind() == millv1.EvidenceKind_EVIDENCE_KIND_ARTIFACT {
			digest = d.GetEvidence().GetArtifact()
		}
	}
	if digest == "" {
		return fmt.Sprintf("(step %s has attached no artifact to %s)", step, s.node.GetReference())
	}
	held, err := s.skift.Artifacts(ctx, s.node.GetReference())
	if err != nil {
		r.options.Log.Warn("gate ask", "artifact", step, "error", err)
		return fmt.Sprintf("(the artifact of %s could not be read from %s: %v)", step, s.node.GetReference(), err)
	}
	for _, artifact := range held {
		if artifact.GetMetadata().GetFields()["digest"].GetStringValue() != digest {
			continue
		}
		var b strings.Builder
		for _, part := range artifact.GetParts() {
			b.WriteString(part.GetText().GetText())
		}
		return b.String()
	}
	return fmt.Sprintf("(the artifact %s of step %s is not on %s)", short(digest), step, s.node.GetReference())
}

// head is the first n lines of a text, with a line saying what was left out.
// A gate's body travels: it is read in skift, and carried to a person by
// whatever the deployment configured (internal/notify). Quoting a whole plan
// there is quoting it into a chat message.
func head(n int, text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if n <= 0 || len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n\n… %d more lines; the whole of it is the artifact on this node.", len(lines)-n)
}

// render expands one gate template.
func render(text string, data map[string]any) (string, error) {
	return renderWith(text, data, nil)
}

// renderWith expands a template that may call the ask's own functions.
func renderWith(text string, data map[string]any, funcs template.FuncMap) (string, error) {
	t, err := template.New("ask").Option("missingkey=zero").Funcs(funcs).Parse(text)
	if err != nil {
		return "", fmt.Errorf("gate ask: %w", err)
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("gate ask: %w", err)
	}
	return b.String(), nil
}

// gates adapts the run's own gate lookup to the `gate` verifier's seam. The
// verifier is handed an id and asks for that node; finding it among the
// node's children is [Runner.gateByID]'s business and not the verifier's.
type gates struct {
	runner *Runner
	state  *state
}

func (g gates) Node(ctx context.Context, id string) (evidence.GateNode, error) {
	node, err := g.runner.gateByID(ctx, g.state, id)
	if err != nil {
		return evidence.GateNode{}, err
	}
	gate := evidence.GateNode{ID: node.GetId(), Status: skiftStatus(node.GetStatus())}
	if gate.Status != "done" {
		return gate, nil
	}
	// The gate's result is the evidence. A node message carries none, so
	// the one node skift is asked about twice is the one whose answer the
	// ledger is about to record.
	result, err := g.state.skift.Result(ctx, node.GetReference())
	if err != nil {
		return evidence.GateNode{}, err
	}
	gate.Result = result.GetBody()
	return gate, nil
}

// skiftStatus is a node status as the `gate` verifier reads it.
func skiftStatus(status skiftv1.Status) string {
	switch status {
	case skiftv1.Status_STATUS_OPEN:
		return "open"
	case skiftv1.Status_STATUS_DONE:
		return "done"
	case skiftv1.Status_STATUS_DROPPED:
		return "dropped"
	default:
		return ""
	}
}

// latestStepRun is the newest attempt at a step in an inspect response.
func latestStepRun(detail *millv1.InspectResponse, name string) *millv1.StepRun {
	var latest *millv1.StepRun
	for _, d := range detail.GetSteps() {
		sr := d.GetStepRun()
		if sr.GetStepName() != name {
			continue
		}
		if latest == nil || sr.GetAttempt() > latest.GetAttempt() {
			latest = sr
		}
	}
	return latest
}

// lastSuperseded is the number of the newest superseded attempt at a step,
// or 0 when none is.
func lastSuperseded(detail *millv1.InspectResponse, name string) int64 {
	var last int64
	for _, d := range detail.GetSteps() {
		sr := d.GetStepRun()
		if sr.GetStepName() == name && sr.GetStatus() == millv1.StepRunStatus_STEP_RUN_STATUS_SUPERSEDED {
			last = max(last, sr.GetAttempt())
		}
	}
	return last
}

// decision renders an answer for the run's output.
func decision(approved bool) string {
	if approved {
		return "approved"
	}
	return "denied"
}
