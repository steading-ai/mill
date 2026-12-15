package run_test

import (
	"context"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/gen/mill/v1/millv1connect"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/skift"
	"github.com/steading-ai/mill/internal/testsupport"
)

// The moments a stop can find `mill run` in that a signalled process cannot
// be put in reliably. The rest are in internal/cli/run_stop_test.go, with
// real signals.
var _ = Describe("Stopping a single run", Label(testsupport.DBLabel), func() {
	var (
		ctx  context.Context
		f    *fixture
		node string
		kill context.CancelFunc
		// killable is the context a kill ends.
		killable context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		f = start(ctx)
		node = f.node(ctx, "a fix somebody interrupts", "Change the README's first line.")
		killable, kill = context.WithCancel(ctx)
		DeferCleanup(func() { kill() })
	})

	quick := func(o *run.Options) { o.Workflow = "quick-fix" }

	It("gives back a claim that landed as the stop did, with no run opened", func() {
		single := run.NewSingle(f.runner(quick), node)
		single.Drain()

		Expect(single.Run(killable)).To(Succeed())

		Expect(f.releases(ctx)).To(Equal([]string{"preempted: drain"}))
		Expect(f.runOfRef(ctx, node)).To(BeNil())
	})

	It("gives the lease back when the kill lands before the run is open", func() {
		single := run.NewSingle(f.runner(quick, func(o *run.Options) {
			o.Store = killedOpening{StoreServiceClient: f.store, kill: kill}
		}), node)

		Expect(single.Run(killable)).To(MatchError(run.ErrKilled))

		Expect(f.releases(ctx)).To(Equal([]string{"preempted: shutdown"}))
		Expect(f.runOfRef(ctx, node)).To(BeNil())
	})

	It("leaves the run stopped when the kill lands after it is open and before its first step", func() {
		single := run.NewSingle(f.runner(quick, func(o *run.Options) {
			o.Repositories = func(ctx context.Context, _ *skiftv1.Project) (run.Repository, error) {
				kill()
				return run.Repository{}, ctx.Err()
			}
		}), node)

		Expect(single.Run(killable)).To(MatchError(run.ErrKilled))

		Expect(f.releases(ctx)).To(Equal([]string{"preempted: shutdown"}))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
	})

	It("hears out a claim the kill landed in, and gives it back", func() {
		var single *run.Single
		client := skift.New(&http.Client{Transport: &killedInFlight{
			next: f.skift.HTTPClient().Transport, method: "/ClaimNext",
			kill: func() { single.Drain(); kill() },
		}}, f.skift.BaseURL(), project)
		single = run.NewSingle(f.runner(quick, func(o *run.Options) { o.Skift = client }), node)

		Expect(single.Run(killable)).To(MatchError(run.ErrKilled))

		Expect(f.releases(ctx)).To(Equal([]string{"preempted: drain"}))
		Expect(f.runOfRef(ctx, node)).To(BeNil())
	})

	It("a kill landing in a drain's own release leaves the drain's release", func() {
		f.script(f.quickFixScripts()...)
		var single *run.Single
		single = run.NewSingle(f.runner(quick, func(o *run.Options) {
			o.Store = &killedWriting{StoreServiceClient: f.store, kill: kill, started: func() { single.Drain() }}
		}), node)

		Expect(single.Run(killable)).To(MatchError(run.ErrKilled))

		Expect(f.releases(ctx)).To(Equal([]string{"preempted: drain"}))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
	})

	It("a kill between skift's completion and the ledger's still marks the run done, and is not reported as one", func() {
		f.script(f.quickFixScripts()...)
		single := run.NewSingle(f.runner(quick, func(o *run.Options) {
			o.Store = &killedWriting{StoreServiceClient: f.store, kill: kill}
		}), node)

		Expect(single.Run(killable)).To(Succeed())

		Expect(f.releases(ctx)).To(Equal([]string{"complete"}))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
	})

	It("a completion the ledger never heard of is caught up by the next mill run", func() {
		f.script(f.quickFixScripts()...)
		single := run.NewSingle(f.runner(quick, func(o *run.Options) {
			o.Store = &killedWriting{StoreServiceClient: f.store, kill: kill, lost: true}
		}), node)

		Expect(single.Run(killable)).To(MatchError(run.ErrKilled))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_RUNNING), "a stopped run could not become done")

		Expect(f.runner(quick).Execute(ctx, node)).To(Succeed())
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
	})

	It("a kill ends the wait between an upstream's refusal and the next attempt", func() {
		waiting := make(chan struct{})
		f.script(refused("refused"))
		single := run.NewSingle(f.runner(quick, func(o *run.Options) {
			o.Sleep = func(ctx context.Context, _ time.Duration) {
				close(waiting)
				<-ctx.Done()
			}
		}), node)
		done := make(chan error, 1)
		go func() { done <- single.Run(killable) }()
		Eventually(waiting, time.Minute).Should(BeClosed())

		single.Drain()
		Consistently(done, 250*time.Millisecond).ShouldNot(Receive(), "the first stop asks; it ends nothing")
		kill()

		Eventually(done, time.Minute).Should(Receive(MatchError(run.ErrKilled)))
		Expect(f.releases(ctx)).To(Equal([]string{"preempted: shutdown"}))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
	})
})

// killedOpening is a ledger whose first answer to a claim is cut off by a
// kill.
type killedOpening struct {
	millv1connect.StoreServiceClient
	kill context.CancelFunc
}

func (k killedOpening) GetRunByNode(ctx context.Context, req *connect.Request[millv1.GetRunByNodeRequest]) (*connect.Response[millv1.GetRunByNodeResponse], error) {
	k.kill()
	return k.StoreServiceClient.GetRunByNode(ctx, req)
}

// killedWriting is a ledger a kill lands in: as a drain releases the run's
// lease, once the ledger has and skift has not, or as a completed run is
// marked done.
type killedWriting struct {
	millv1connect.StoreServiceClient
	kill context.CancelFunc
	// started, when set, is called as the first attempt past selection
	// starts.
	started func()
	// lost is a ledger that never hears Done.
	lost bool
}

func (k *killedWriting) StartStepRun(ctx context.Context, req *connect.Request[millv1.StartStepRunRequest]) (*connect.Response[millv1.StartStepRunResponse], error) {
	if k.started != nil && req.Msg.GetStepName() != "select" {
		k.started()
	}
	return k.StoreServiceClient.StartStepRun(ctx, req)
}

func (k *killedWriting) ReleaseLease(ctx context.Context, req *connect.Request[millv1.ReleaseLeaseRequest]) (*connect.Response[millv1.ReleaseLeaseResponse], error) {
	res, err := k.StoreServiceClient.ReleaseLease(ctx, req)
	k.kill()
	return res, err
}

func (k *killedWriting) Done(ctx context.Context, req *connect.Request[millv1.DoneRequest]) (*connect.Response[millv1.DoneResponse], error) {
	k.kill()
	if k.lost {
		return nil, connect.NewError(connect.CodeCanceled, context.Canceled)
	}
	return k.StoreServiceClient.Done(ctx, req)
}

// killedInFlight is a connection a kill lands on after the service has
// acted on one method's request and before the caller has its answer.
type killedInFlight struct {
	next   http.RoundTripper
	method string
	kill   func()
}

func (k *killedInFlight) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, k.method) {
		return k.next.RoundTrip(req)
	}
	res, err := k.next.RoundTrip(req.WithContext(context.WithoutCancel(req.Context())))
	k.kill()
	if cut := req.Context().Err(); cut != nil {
		if err == nil {
			_ = res.Body.Close()
		}
		return nil, cut
	}
	return res, err
}
