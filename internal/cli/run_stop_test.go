package cli_test

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/testsupport"
)

// What a signal does to `mill run`, specified against the real thing: the
// built binary as a process of its own, real signals, a real skift, the
// ledger behind a real socket, and steps that are real processes. Only the
// model is not real — the scripted harness stands in for it. The two stops
// themselves are specified in work_internal_test.go; what is under test
// here is that this command has them.
var _ = Describe("Stopping mill run", Label(testsupport.DBLabel), func() {
	It("a first SIGTERM lets the command step finish, then releases the lease and exits zero", func(ctx SpecContext) {
		r := signallable(ctx)
		mill := r.start(ctx, "command")
		r.reaches("command")

		mill.Signal(syscall.SIGTERM)
		Consistently(mill, time.Second).ShouldNot(gexec.Exit(), "nothing in flight is cut short")
		r.letGo("command")

		Eventually(mill, time.Minute).Should(gexec.Exit(0))
		Expect(r.claimed(ctx)).To(BeFalse(), "the lease went back rather than waiting out its TTL")
		Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(r.attempts(ctx)).To(Equal([]string{"command CLOSED"}), "the next step was never started")

		By("and mill run on the same node carries on from the next step")
		again := r.start(ctx, "command")
		Eventually(again, time.Minute).Should(gexec.Exit(0))
		Expect(r.attempts(ctx)).To(Equal([]string{"command CLOSED", "after CLOSED"}))
		Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
	})

	DescribeTable("a second signal ends the command step's processes, releases the lease, and exits non-zero",
		func(ctx SpecContext, sig syscall.Signal) {
			r := signallable(ctx)
			mill := r.start(ctx, "command")
			child := r.reaches("command")

			mill.Signal(sig)
			Eventually(mill.Err, time.Minute).Should(gbytes.Say("stopping"))
			mill.Signal(sig)

			Eventually(mill, time.Minute).Should(gexec.Exit(1))
			Expect(mill.Err).To(gbytes.Say("killing the step"), "it says what the wait is for")
			Expect(mill.Err).To(gbytes.Say("killed"))
			Expect(alive(child)).To(BeFalse(), "what the step spawned went with it")
			Expect(r.claimed(ctx)).To(BeFalse())
			Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
			Expect(r.attempts(ctx)).To(Equal([]string{"command ABORTED"}))

			By("and mill run on the same node runs the step again")
			again := r.start(ctx, "command")
			r.letGo("command")
			Eventually(again, time.Minute).Should(gexec.Exit(0))
			Expect(r.attempts(ctx)).To(Equal([]string{"command ABORTED", "command CLOSED", "after CLOSED"}))
		},
		Entry("SIGTERM", syscall.SIGTERM),
		Entry("SIGINT", syscall.SIGINT),
		Entry("SIGHUP, which a closed terminal sends", syscall.SIGHUP),
	)

	It("a second signal is not held up by a process that left the step's group with its output", func(ctx SpecContext) {
		r := signallable(ctx)
		mill := r.start(ctx, "detached")
		r.reaches("detached")

		mill.Signal(syscall.SIGTERM)
		Eventually(mill.Err, time.Minute).Should(gbytes.Say("stopping"))
		mill.Signal(syscall.SIGTERM)

		Eventually(mill, 30*time.Second).Should(gexec.Exit(1))
		Expect(r.claimed(ctx)).To(BeFalse())
		Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(r.attempts(ctx)).To(Equal([]string{"detached ABORTED"}))
	})

	It("a stop outlives the pipe its output went down", func(ctx SpecContext) {
		r := signallable(ctx)
		read, write, err := os.Pipe()
		Expect(err).NotTo(HaveOccurred())
		cmd := r.command(ctx, "command")
		stderr := gbytes.NewBuffer()
		cmd.Stdout, cmd.Stderr = write, stderr
		Expect(cmd.Start()).To(Succeed())
		Expect(write.Close()).To(Succeed())
		exited := make(chan int, 1)
		go func() { _ = cmd.Wait(); exited <- cmd.ProcessState.ExitCode() }()
		DeferCleanup(func() { _ = cmd.Process.Kill() })
		child := r.reaches("command")

		Expect(read.Close()).To(Succeed(), "what Ctrl-C does to the tee in `mill run | tee`")
		Expect(cmd.Process.Signal(syscall.SIGINT)).To(Succeed())
		Eventually(stderr, time.Minute).Should(gbytes.Say("stopping"))
		Expect(cmd.Process.Signal(syscall.SIGINT)).To(Succeed())

		Eventually(exited, time.Minute).Should(Receive(Equal(1)))
		Expect(alive(child)).To(BeFalse())
		Expect(r.claimed(ctx)).To(BeFalse())
	})

	It("a skift that stops answering holds a second signal up, but not forever", func(ctx SpecContext) {
		r := signallable(ctx)
		hang := r.through(&r.skift)
		mill := r.start(ctx, "command")
		child := r.reaches("command")

		hang()
		mill.Signal(syscall.SIGTERM)
		Eventually(mill.Err, time.Minute).Should(gbytes.Say("stopping"))
		mill.Signal(syscall.SIGTERM)

		Eventually(mill, time.Minute).Should(gexec.Exit(1))
		Expect(alive(child)).To(BeFalse())
		Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED), "the ledger still answers")
	})

	It("a ledger that stops answering does not keep the lease from going back", func(ctx SpecContext) {
		r := signallable(ctx)
		hang := r.through(&r.store)
		mill := r.start(ctx, "command")
		child := r.reaches("command")

		hang()
		mill.Signal(syscall.SIGTERM)
		Eventually(mill.Err, time.Minute).Should(gbytes.Say("stopping"))
		mill.Signal(syscall.SIGTERM)

		Eventually(mill, time.Minute).Should(gexec.Exit(1))
		Expect(alive(child)).To(BeFalse())
		Expect(r.claimed(ctx)).To(BeFalse())
	})

	It("a third signal ends mill without waiting for the clean-up", func(ctx SpecContext) {
		r := signallable(ctx)
		hang := r.through(&r.skift)
		mill := r.start(ctx, "command")
		child := r.reaches("command")

		hang()
		mill.Signal(syscall.SIGTERM)
		Eventually(mill.Err, time.Minute).Should(gbytes.Say("stopping"))
		mill.Signal(syscall.SIGTERM)
		Eventually(func() bool { return alive(child) }, time.Minute).Should(BeFalse())
		Consistently(mill, time.Second).ShouldNot(gexec.Exit(), "the clean-up is still asking skift")
		mill.Signal(syscall.SIGTERM)

		Eventually(mill, 5*time.Second).Should(gexec.Exit(1))
		Expect(mill.Err).To(gbytes.Say("without waiting"))
	})

	It("the grace window elapsing is the second signal", func(ctx SpecContext) {
		r := signallable(ctx)
		mill := r.start(ctx, "command", "--grace", "1s")
		child := r.reaches("command")

		mill.Signal(syscall.SIGTERM)

		Eventually(mill, time.Minute).Should(gexec.Exit(1))
		Expect(alive(child)).To(BeFalse())
		Expect(r.claimed(ctx)).To(BeFalse())
		Expect(r.attempts(ctx)).To(Equal([]string{"command ABORTED"}))
	})

	It("a model step is stopped the same way", func(ctx SpecContext) {
		r := signallable(ctx)
		mill := r.start(ctx, "model")
		Eventually(mill.Out, time.Minute).Should(gbytes.Say("step model attempt 1"))

		mill.Signal(syscall.SIGTERM)
		Consistently(mill, time.Second).ShouldNot(gexec.Exit(), "the session is not cut short")
		mill.Signal(syscall.SIGTERM)

		Eventually(mill, time.Minute).Should(gexec.Exit(1))
		Expect(r.claimed(ctx)).To(BeFalse())
		Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(r.attempts(ctx)).To(Equal([]string{"model ABORTED"}))
	})

	It("a first SIGINT at a gate's question leaves the gate unanswered, for whoever answers it in skift", func(ctx SpecContext) {
		r := signallable(ctx)
		mill := r.start(ctx, "gate")
		Eventually(mill.Out, time.Minute).Should(gbytes.Say("Approve "))

		mill.Signal(syscall.SIGINT)

		Eventually(mill, 20*time.Second).Should(gexec.Exit(0), "nobody has to answer for the process to go")
		Expect(r.claimed(ctx)).To(BeFalse())
		Expect(r.status(ctx)).To(Equal(millv1.RunStatus_RUN_STATUS_WAITING), "what --no-ask would have left")
		Expect(r.attempts(ctx)).To(Equal([]string{"gate RUNNING"}), "the attempt that asked stays open for its answer")
		Expect(r.gateStatus(ctx)).To(Equal(skiftv1.Status_STATUS_OPEN), "an interrupt is not a denial")
	})
})

// signalled is one node and the workflows its runs can follow.
type signalled struct {
	mill mill
	g    *gateFixture
	// dir is a short directory: a workspace's socket lives under it.
	dir    string
	origin string
	binary string
	// skift and store are the sockets a started mill reaches the two
	// services at.
	skift, store string
}

// stopWorkflows are the workflows these specs run, each starting with the
// step the signal lands in. The command step leaves a grandchild's pid
// behind and waits for the spec to let it go.
var stopWorkflows = map[string]string{
	"command": `
name: command
scope: org
steps:
  - name: command
    kind: check
    check:
      command: [sh, -c, "sleep 600 & echo $! > ${DIR}/command.pid.tmp; mv ${DIR}/command.pid.tmp ${DIR}/command.pid; until [ -e ${DIR}/command.go ]; do sleep 0.1; done; kill $!"]
    evidence: exit
    capabilities: [exec]
    timeout: 10m
  - name: after
    kind: check
    check:
      command: ["true"]
    evidence: exit
    capabilities: [exec]
    timeout: 1m
`,
	"detached": `
name: detached
scope: org
steps:
  - name: detached
    kind: check
    check:
      command: [sh, -c, "perl -e 'setpgrp; exec qw(sleep 600)' & echo $! > ${DIR}/detached.pid.tmp; mv ${DIR}/detached.pid.tmp ${DIR}/detached.pid; wait"]
    evidence: exit
    capabilities: [exec]
    timeout: 10m
`,
	"model": `
name: model
scope: org
steps:
  - name: model
    kind: skill
    session: model
    skill: work
    evidence: artifact
    capabilities: [read]
    harness:
      scripted:
        script: scripts/model.yaml
    timeout: 10m
`,
	"gate": `
name: gate
scope: org
steps:
  - name: gate
    kind: gate
    evidence: gate
    gate:
      ask:
        title: "Go on?"
        body: "The spec is asking."
    timeout: 1m
`,
}

func signallable(ctx context.Context) *signalled {
	GinkgoHelper()
	// The service shares this process's environment, and it is what reads a
	// pushed workflow's harness names.
	GinkgoT().Setenv("MILL_ACCEPTANCE", "1")
	dir, err := os.MkdirTemp("/tmp", "ms")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(os.RemoveAll, dir)

	r := &signalled{
		mill:   serving(ctx),
		g:      skiftNodeWith(ctx, "https://gitlab.example.test/group/thing.git"),
		dir:    dir,
		origin: filepath.Join(dir, "origin"),
	}
	r.skift, r.store = r.g.service.Socket, r.mill.socket
	r.binary, err = gexec.Build("github.com/steading-ai/mill/cmd/mill")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(gexec.CleanupBuildArtifacts)

	for _, args := range [][]string{
		{"init", "--quiet", "--initial-branch=main", r.origin},
		{"-C", r.origin, "-c", "user.name=spec", "-c", "user.email=spec@example.test", "-c", "commit.gpgsign=false",
			"commit", "--quiet", "--allow-empty", "--message", "the first commit"},
	} {
		out, err := exec.Command("git", args...).CombinedOutput() //nolint:gosec // the arguments are this spec's own
		Expect(err).NotTo(HaveOccurred(), string(out))
	}
	for name, definition := range stopWorkflows {
		r.write(filepath.Join(name, "workflow.yaml"), strings.ReplaceAll(definition, "${DIR}", dir))
	}
	r.write("model/skills/work/SKILL.md", "---\nname: work\ndescription: The work a spec's model pretends to do.\n---\n\nWork.\n")
	r.write("model/scripts/model.yaml", "- terminal:\n    final_message: done\n    after: 10m\n")
	return r
}

func (r *signalled) write(name, content string) {
	GinkgoHelper()
	path := filepath.Join(r.dir, name)
	Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
}

// command is `mill run` on the node, following one workflow.
func (r *signalled) command(ctx context.Context, workflow string, extra ...string) *exec.Cmd {
	GinkgoHelper()
	dir := filepath.Join(r.dir, workflow)
	r.mill.run(ctx, "workflow", "push", dir)
	cmd := exec.Command(r.binary, append([]string{ //nolint:gosec // the arguments are this spec's own
		"run", r.g.nodeRef,
		"--project", skiftProject, "--workflow", workflow, "--workflow-dir", dir,
		"--socket", r.store, "--skift-socket", r.skift,
		"--origin", r.origin,
		"--workspace-dir", filepath.Join(r.dir, "ws"), "--log-dir", filepath.Join(r.dir, "logs"),
	}, extra...)...)
	// A terminal nobody types at: end of input would be an answer.
	stdin, err := cmd.StdinPipe()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { _ = stdin.Close() })
	return cmd
}

// start runs that command as a process.
func (r *signalled) start(ctx context.Context, workflow string, extra ...string) *gexec.Session {
	GinkgoHelper()
	session, err := gexec.Start(r.command(ctx, workflow, extra...), GinkgoWriter, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() {
		session.Kill()
		Eventually(session, time.Minute).Should(gexec.Exit())
	})
	return session
}

// through puts a proxy in front of a service's socket, for the mill started
// next, and returns what makes the service stop answering: connections still
// open, and nothing comes back, as from a process that was stopped.
func (r *signalled) through(socket *string) (hang func()) {
	GinkgoHelper()
	service, front := *socket, filepath.Join(r.dir, filepath.Base(*socket)+".proxy")
	listener, err := net.Listen("unix", front)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(listener.Close)
	var hung atomic.Bool
	pass := func(to, from net.Conn) {
		defer func() { _ = to.Close() }()
		buf := make([]byte, 32*1024)
		for {
			n, err := from.Read(buf)
			if err != nil {
				return
			}
			if hung.Load() {
				continue
			}
			if _, err := to.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("unix", service)
			if err != nil {
				_ = client.Close()
				continue
			}
			go pass(upstream, client)
			go pass(client, upstream)
		}
	}()
	*socket = front
	return func() { hung.Store(true) }
}

// reaches waits for a command step to be running and returns the pid of the
// process it left in the background.
func (r *signalled) reaches(step string) int {
	GinkgoHelper()
	var pid int
	Eventually(func() error {
		raw, err := os.ReadFile(filepath.Join(r.dir, step+".pid"))
		if err != nil {
			return err
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err
	}, time.Minute, 50*time.Millisecond).Should(Succeed())
	DeferCleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	Expect(alive(pid)).To(BeTrue())
	return pid
}

// letGo lets a command step finish.
func (r *signalled) letGo(step string) { r.write(step+".go", "") }

// alive reports whether a process is still there.
func alive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// claimed reports whether skift still has a live lease on the node.
func (r *signalled) claimed(ctx context.Context) bool {
	GinkgoHelper()
	res, err := r.g.graph.GetNode(ctx, connect.NewRequest(&skiftv1.GetNodeRequest{Project: skiftProject, Node: r.g.nodeRef}))
	Expect(err).NotTo(HaveOccurred())
	return res.Msg.GetNode().GetClaimed()
}

// gateStatus is what skift says of the gate the run filed, which is the only
// node in the project beside the run's own.
func (r *signalled) gateStatus(ctx context.Context) skiftv1.Status {
	GinkgoHelper()
	res, err := r.g.graph.GetNode(ctx, connect.NewRequest(&skiftv1.GetNodeRequest{Project: skiftProject, Node: skiftProject + "#2"}))
	Expect(err).NotTo(HaveOccurred())
	Expect(res.Msg.GetNode().GetAssigneeKind()).To(Equal(skiftv1.AssigneeKind_ASSIGNEE_KIND_USER))
	return res.Msg.GetNode().GetStatus()
}

func (r *signalled) inspect(ctx context.Context) *millv1.InspectResponse {
	GinkgoHelper()
	store := ledger(r.mill)
	run, err := store.GetRunByNode(ctx, connect.NewRequest(&millv1.GetRunByNodeRequest{NodeId: r.g.nodeID}))
	Expect(err).NotTo(HaveOccurred())
	detail, err := store.Inspect(ctx, connect.NewRequest(&millv1.InspectRequest{Id: run.Msg.GetRun().GetId()}))
	Expect(err).NotTo(HaveOccurred())
	return detail.Msg
}

// status is the ledger's word on the run.
func (r *signalled) status(ctx context.Context) millv1.RunStatus {
	GinkgoHelper()
	return r.inspect(ctx).GetSummary().GetRun().GetStatus()
}

// attempts is every attempt the ledger has past selection, in order, as
// "step STATUS".
func (r *signalled) attempts(ctx context.Context) []string {
	GinkgoHelper()
	var all []string
	for _, d := range r.inspect(ctx).GetSteps() {
		sr := d.GetStepRun()
		if sr.GetStepName() == "select" {
			continue
		}
		all = append(all, sr.GetStepName()+" "+strings.TrimPrefix(sr.GetStatus().String(), "STEP_RUN_STATUS_"))
	}
	return all
}
