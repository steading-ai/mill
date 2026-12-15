package cli_test

import (
	"context"
	"os"
	"os/user"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/server"
	"github.com/steading-ai/mill/internal/testsupport"
)

// A host that only ever runs `mill run` has no worker to sweep for it
// (docs/ledger.md §Sweep), so a run whose node is closed stays live there
// until someone runs `mill sweep`.
var _ = Describe("mill sweep", Label(testsupport.DBLabel), func() {
	var (
		ctx  context.Context
		m    mill
		g    *gateFixture
		r    *runs
		host string
	)

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)

		var err error
		host, err = os.Hostname()
		Expect(err).NotTo(HaveOccurred())
		who, err := user.Current()
		Expect(err).NotTo(HaveOccurred())

		// A run as `mill run` on this host leaves one it stopped driving:
		// under this account's worker ref, holding no lease, last written
		// longer than a lease TTL ago. Its node is then dropped.
		m = serving(ctx)
		g = skiftNodeWith(ctx, "")
		r = openRunOn(ctx, m, g.nodeRef, g.nodeID)
		_, err = r.store.ReleaseLease(ctx, connect.NewRequest(&millv1.ReleaseLeaseRequest{
			LeaseId: r.lease, RunId: r.run.GetId(),
		}))
		Expect(err).NotTo(HaveOccurred())
		db, err := pgxpool.New(ctx, m.databaseURL)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)
		// The table's own trigger stamps updated_at on every update, so the
		// age is written with triggers off, for this transaction alone.
		tx, err := db.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		Expect(err).NotTo(HaveOccurred())
		_, err = tx.Exec(ctx, `UPDATE runs SET worker_ref = $2, updated_at = now() - interval '1 hour' WHERE id = $1`,
			r.run.GetId(), who.Username+"@"+host)
		Expect(err).NotTo(HaveOccurred())
		Expect(tx.Commit(ctx)).To(Succeed())
		_, err = g.graph.ApplyPatch(ctx, connect.NewRequest(&skiftv1.ApplyPatchRequest{
			RequestId: "cli-spec-drop", Project: skiftProject,
			Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_DropNode{DropNode: &skiftv1.DropNodeOp{
				Node: g.nodeRef, Reason: skiftv1.DropReason_DROP_REASON_SUPERSEDED, Detail: "the spec dropped it",
			}}}},
		}))
		Expect(err).NotTo(HaveOccurred())
	})

	sweep := func(at mill) (string, error) {
		return at.try(ctx, "sweep", "--skift-socket", g.service.Socket, "--workspace-dir", GinkgoT().TempDir())
	}
	status := func() millv1.RunStatus {
		GinkgoHelper()
		res, err := r.store.Inspect(ctx, connect.NewRequest(&millv1.InspectRequest{Id: r.run.GetId()}))
		Expect(err).NotTo(HaveOccurred())
		return res.Msg.GetSummary().GetRun().GetStatus()
	}

	It("ends a run whose node was dropped, on a host with no worker", func() {
		out, err := sweep(m)

		Expect(err).NotTo(HaveOccurred(), out)
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(out).To(ContainSubstring("sweep: stranded " + r.run.GetId() + ": failed"))

		By("and a second pass finds nothing")
		out, err = sweep(m)
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("sweep: 0 findings recorded"))
	})

	It("refuses while a worker on this host holds the ledger", func() {
		w := workerSocket(ctx, m, server.WorkerServiceConfig{Host: host})

		_, err := sweep(w)

		Expect(err).To(MatchError(ContainSubstring("a worker on " + host + " answers ")))
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED), "nothing was swept")
	})

	It("sweeps this host's runs when the worker behind the socket is on another host", func() {
		w := workerSocket(ctx, m, server.WorkerServiceConfig{Host: "elsewhere"})

		out, err := sweep(w)

		Expect(err).NotTo(HaveOccurred(), out)
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
	})

	It("exits non-zero and leaves the run when it holds no forge credential to close the branch with", func() {
		GinkgoT().Setenv("CREDENTIALS_DIRECTORY", "")
		GinkgoT().Setenv("MILL_FORGE_TOKEN", "")
		_, err := g.graph.UpdateProject(ctx, connect.NewRequest(&skiftv1.UpdateProjectRequest{
			RequestId: "cli-spec-vcs-url", Project: skiftProject, VcsUrl: new("https://github.com/octo-org/thing"),
		}))
		Expect(err).NotTo(HaveOccurred())

		out, err := sweep(m)

		Expect(err).To(MatchError(ContainSubstring("1 of this host's runs could not be swept")), out)
		Expect(out).To(ContainSubstring("holds no credential for this repository"))
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED), "a later sweep can still end it")
	})

	It("exits non-zero when a run could not be decided", func() {
		out, err := m.try(ctx, "sweep", "--skift-socket", "/nonexistent/skift.sock", "--workspace-dir", GinkgoT().TempDir())

		Expect(err).To(MatchError(ContainSubstring("1 of this host's runs could not be swept")), out)
		Expect(out).To(ContainSubstring("sweep: failure " + r.run.GetId()))
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
	})
})
