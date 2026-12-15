package doctor_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/doctor"
	"github.com/steading-ai/mill/internal/forge"
	"github.com/steading-ai/mill/internal/testsupport"
	"github.com/steading-ai/mill/internal/workspace"
	"github.com/steading-ai/mill/internal/workspace/signing"
)

// fakeContentReader is a project's repository, for the specs about the
// signing probe's fallback: it answers the two names an allowed_signers
// file might have, or the failure a real forge would answer with.
type fakeContentReader struct {
	files map[string]string
	err   error
}

func (f *fakeContentReader) ReadFile(_ context.Context, path string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	if content, ok := f.files[path]; ok {
		return content, nil
	}
	return "", forge.ErrNoSuchFile
}

var _ = Describe("The signing probe", Label("unit"), func() {
	var workspaceDir string

	generate := func(ctx context.Context) *signing.Key {
		GinkgoHelper()
		key, err := signing.Generate(ctx, workspace.Spawner{Floor: []string{"PATH=" + os.Getenv("PATH")}},
			filepath.Join(workspaceDir, "signing"), "mill", "mill@example.test")
		Expect(err).NotTo(HaveOccurred())
		return key
	}

	BeforeEach(func() { workspaceDir = GinkgoT().TempDir() })

	It("passes on a host with a key and no checkout when the project's repository trusts it", func(ctx context.Context) {
		key := generate(ctx)
		source := &fakeContentReader{files: map[string]string{"allowed_signers": key.AllowedSignersLine() + "\n"}}

		result := doctor.Signing(ctx, workspaceDir, "mill", "mill@example.test", source)
		Expect(result.OK).To(BeTrue(), result.Reason)
		Expect(result.Reason).To(ContainSubstring("trusted by the project's repository"))
	})

	It("fails when the project's repository has no such file", func(ctx context.Context) {
		generate(ctx)
		source := &fakeContentReader{files: map[string]string{}}

		result := doctor.Signing(ctx, workspaceDir, "mill", "mill@example.test", source)
		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring("no project's allowed_signers names it"))
	})

	It("fails the same way when the forge has no way to read a file at all", func(ctx context.Context) {
		generate(ctx)

		result := doctor.Signing(ctx, workspaceDir, "mill", "mill@example.test", nil)
		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring("no project's allowed_signers names it"))
	})

	It("surfaces a repository read failure rather than reporting it as untrusted", func(ctx context.Context) {
		generate(ctx)
		source := &fakeContentReader{err: forge.ErrNoPullRequest}

		result := doctor.Signing(ctx, workspaceDir, "mill", "mill@example.test", source)
		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).NotTo(ContainSubstring("no project's allowed_signers names it"))
	})

	It("is neither held up by a pipe a session left in a checkout nor led out of one by a link", func(ctx context.Context) {
		key := generate(ctx)
		checkout := filepath.Join(workspaceDir, "run", "checkout")
		Expect(os.MkdirAll(checkout, 0o700)).To(Succeed())
		Expect(syscall.Mkfifo(filepath.Join(checkout, "allowed_signers"), 0o600)).To(Succeed())
		Expect(os.Symlink(key.AllowedSigners, filepath.Join(checkout, ".allowed_signers"))).To(Succeed())

		answered := make(chan doctor.Result, 1)
		go func() { answered <- doctor.Signing(ctx, workspaceDir, "mill", "mill@example.test", nil) }()
		var result doctor.Result
		Eventually(answered, "10s").Should(Receive(&result))
		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring("no project's allowed_signers names it"))
	})
})

var _ = Describe("The isolation probe", Label("unit"), func() {
	It("SessionSockets provisions a throwaway workspace, checks it, and cleans up after itself", func(ctx context.Context) {
		workspaceDir := GinkgoT().TempDir()

		result := doctor.SessionSockets(ctx, workspaceDir, "/run/mill/ws.sock", "/run/skift/skift.sock")
		Expect(result.OK).To(BeTrue(), result.Reason)

		matches, err := filepath.Glob(filepath.Join(workspaceDir, "doctor-isolation-*"))
		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(BeEmpty(), "the throwaway workspace's own directory is gone")
	})

	It("SessionSockets makes its own repository when the mill runs under a git hook", func(ctx context.Context) {
		// git exports GIT_DIR and GIT_INDEX_FILE into a hook, and `make
		// test-unit` runs from one: a git init that inherits them
		// reinitialises the hook's repository instead of the probe's.
		hooked := GinkgoT().TempDir()
		initialise := exec.Command("git", "init", "--quiet", hooked)
		initialise.Env = testsupport.ScratchEnv()
		Expect(initialise.CombinedOutput()).Error().NotTo(HaveOccurred())
		config := filepath.Join(hooked, ".git", "config")
		before, err := os.ReadFile(config)
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Setenv("GIT_DIR", filepath.Join(hooked, ".git"))
		GinkgoT().Setenv("GIT_INDEX_FILE", filepath.Join(hooked, ".git", "index"))

		result := doctor.SessionSockets(ctx, GinkgoT().TempDir(), "/run/mill/ws.sock", "/run/skift/skift.sock")
		Expect(result.OK).To(BeTrue(), result.Reason)

		after, err := os.ReadFile(config)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(after)).To(Equal(string(before)), "the hook's repository is untouched")
	})
})
