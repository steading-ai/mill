package run

// What a heartbeat does when skift cannot be reached, specified against a
// skift that answers Heartbeat however the spec says. The rule under test is
// the lease's: an outage is ridden out only while the lease has time left,
// and the step is stopped before another worker could be handed the node.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	connectv2 "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/steading-ai/mill/gen/mill/v1/millv1connect"
	"github.com/steading-ai/mill/internal/skift"
)

var _ = Describe("A heartbeat through a skift outage", Label("unit"), func() {
	const ttl = 3 * time.Second

	var (
		work    *heartbeatScript
		r       *Runner
		s       *state
		claimed time.Time
	)

	down := func(context.Context) error {
		return connectv2.NewError(connectv2.CodeUnavailable, "connection refused")
	}
	fenced := func(context.Context) error {
		return connectv2.NewError(connectv2.CodeFailedPrecondition, "lease lease-1: not live")
	}

	BeforeEach(func() {
		work = &heartbeatScript{ttl: ttl}
		mux := http.NewServeMux()
		served := connectv2.NewServer()
		skiftv1connect.RegisterWorkServiceHandler(served, work)
		connecthttp.Mount(mux, served)
		server := httptest.NewServer(mux)
		DeferCleanup(server.Close)

		client := skift.New(server.Client(), server.URL, "millspec")
		r = New(Options{
			Store:    millv1connect.NewStoreServiceClient(server.Client(), server.URL),
			Skift:    client,
			TTL:      ttl,
			Interval: 100 * time.Millisecond,
			Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		claimed = time.Now()
		s = &state{skift: client, held: holdOf(&skift.Claimed{
			Asked: claimed,
			Lease: &skiftv1.Lease{ExpiresAt: timestamppb.New(claimed.Add(ttl))},
		})}
		s.setLease("lease-1")
	})

	start := func() *heartbeat {
		h := r.startHeartbeat(context.Background(), s)
		DeferCleanup(h.stop)
		return h
	}

	It("keeps the step running when skift comes back while the lease has time left", func() {
		work.answer = func(ctx context.Context) error {
			if work.calls.Load() <= 3 {
				return down(ctx)
			}
			return nil
		}
		h := start()

		Eventually(work.calls.Load, ttl).Should(BeNumerically(">", 5))
		Expect(h.ctx.Err()).NotTo(HaveOccurred())
		Expect(h.err()).NotTo(HaveOccurred())
	})

	It("stops the step before the lease can expire when skift stays down", func() {
		work.answer = down
		h := start()

		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(time.Since(claimed)).To(BeNumerically("<", ttl))
		Expect(connect.CodeOf(h.err())).To(Equal(connect.CodeUnavailable))
		Expect(work.calls.Load()).To(BeNumerically(">", 1), "one failure is not an outage the lease cannot survive")
	})

	It("stops the step before the lease can expire when skift accepts the call and never answers", func() {
		work.answer = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		h := start()

		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(time.Since(claimed)).To(BeNumerically("<", ttl))
		Expect(connect.CodeOf(h.err())).To(Equal(connect.CodeDeadlineExceeded))
	})

	It("counts the lease from the last renewal skift confirmed", func() {
		const renewals = 10
		work.answer = func(ctx context.Context) error {
			if work.calls.Load() <= renewals {
				return nil
			}
			return down(ctx)
		}
		h := start()

		Eventually(work.calls.Load, ttl).Should(BeNumerically(">=", renewals))
		renewed := time.Now()
		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(time.Since(renewed)).To(BeNumerically("<", ttl))
		Expect(time.Since(claimed)).To(BeNumerically(">", ttl*5/6), "later than the claim alone would have allowed")
	})

	It("stops the step at the first failure after the host slept past the lease", func() {
		work.answer = down
		r.options.Now = func() time.Time { return time.Now().Add(time.Hour) }
		h := start()

		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(work.calls.Load()).To(BeEquivalentTo(1))
	})

	It("stops the step at the first failure when skift granted less than was asked for", func() {
		work.answer = down
		s.held.expires = time.Now()
		h := start()

		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(work.calls.Load()).To(BeEquivalentTo(1))
	})

	It("stops the step at once when the lease turns out fenced after an outage", func() {
		work.answer = func(ctx context.Context) error {
			if work.calls.Load() == 1 {
				return down(ctx)
			}
			return fenced(ctx)
		}
		h := start()

		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(h.err()).To(MatchError(ErrFenced))
		Expect(work.calls.Load()).To(BeEquivalentTo(2))
	})

	It("stops the step at once when skift answers and refuses", func() {
		work.answer = func(context.Context) error {
			return connectv2.NewError(connectv2.CodePermissionDenied, "not yours")
		}
		h := start()

		Eventually(h.ctx.Done(), ttl).Should(BeClosed())
		Expect(connect.CodeOf(h.err())).To(Equal(connect.CodePermissionDenied))
		Expect(work.calls.Load()).To(BeEquivalentTo(1))
	})
})

// heartbeatScript is a skift work service that answers Heartbeat alone, with
// whatever the spec's answer returns.
type heartbeatScript struct {
	skiftv1connect.UnimplementedWorkServiceHandler

	ttl    time.Duration
	answer func(context.Context) error
	calls  atomic.Int64
}

func (w *heartbeatScript) Heartbeat(ctx context.Context, _ *skiftv1.HeartbeatRequest) (*skiftv1.HeartbeatResponse, error) {
	w.calls.Add(1)
	if err := w.answer(ctx); err != nil {
		return nil, err
	}
	return &skiftv1.HeartbeatResponse{
		Lease: &skiftv1.Lease{Id: "lease-1", ExpiresAt: timestamppb.New(time.Now().Add(w.ttl))},
	}, nil
}
