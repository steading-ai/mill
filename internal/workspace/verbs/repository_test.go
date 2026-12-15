package verbs_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/forge"
	"github.com/steading-ai/mill/internal/forge/gitlab"
	"github.com/steading-ai/mill/internal/workspace"
	"github.com/steading-ai/mill/internal/workspace/redact"
	"github.com/steading-ai/mill/internal/workspace/signing"
	"github.com/steading-ai/mill/internal/workspace/verbs"
)

// server is an HTTP server that asks for a password and counts how often it
// was given the forge's.
func server(password string) (url string, given *atomic.Int32) {
	GinkgoHelper()
	given = &atomic.Int32{}
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, secret, ok := r.BasicAuth(); ok && secret == password {
			given.Add(1)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="spec"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	DeferCleanup(listener.Close)
	return listener.URL, given
}

var _ = Describe("A checkout whose .git a session wrote", Label("unit"), func() {
	const token = "a-fake-forge-token" // gitleaks:allow

	var (
		origin, clone string
		// forgeURL is the forge the mill is configured with, and elsewhere
		// a server it is not.
		forgeURL, elsewhere     string
		forgeGiven, strayGiven  *atomic.Int32
		program, ran, hostFiles string
		key                     *signing.Key
	)

	BeforeEach(func(ctx context.Context) {
		origin = repository()
		clone = cloneOf(origin, "feature-x")
		runGit(clone, "config", "--remove-section", "user")
		forgeURL, forgeGiven = server(token)
		elsewhere, strayGiven = server(token)

		dir := GinkgoT().TempDir()
		program, ran = filepath.Join(dir, "program"), filepath.Join(dir, "ran")
		Expect(os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+ran+"'\nexit 1\n"), 0o700)).To(Succeed())
		hostFiles = filepath.Join(dir, "host")
		Expect(os.Mkdir(hostFiles, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(hostFiles, "README.md"), []byte("a host file\n"), 0o600)).To(Succeed())

		var err error
		key, err = signing.Generate(ctx, workspace.Spawner{Floor: []string{"PATH=" + os.Getenv("PATH")}},
			GinkgoT().TempDir(), "mill", "mill@example.test")
		Expect(err).NotTo(HaveOccurred())
	})

	// over is the verbs on the clone, delivering to remote.
	over := func(remote string) verbs.Verbs {
		return verbs.Verbs{
			Host: verbs.Host{Execer: &recorder{}, Redactor: redact.New()},
			Forge: gitlab.New(forge.Repo{Kind: forge.KindGitLab, Path: "group/thing", CloneURL: remote},
				forge.Static("mill", token)),
			Checkout: func() (verbs.Checkout, error) {
				return verbs.Checkout{Dir: clone, Branch: "feature-x", Signer: key}, nil
			},
		}
	}
	write := func(path, content string) {
		GinkgoHelper()
		Expect(os.MkdirAll(filepath.Dir(filepath.Join(clone, path)), 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(clone, path), []byte(content), 0o600)).To(Succeed())
	}
	// configure appends to the checkout's config, with the spec's servers
	// and program in place of their names.
	expand := func(text string) string {
		return strings.NewReplacer("FORGE", forgeURL, "ELSEWHERE", elsewhere, "PROGRAM", program, "HOSTFILES", hostFiles).Replace(text)
	}
	configure := func(text string) {
		GinkgoHelper()
		config, err := os.ReadFile(filepath.Join(clone, ".git", "config"))
		Expect(err).NotTo(HaveOccurred())
		write(".git/config", string(config)+expand(text))
	}
	redirect := "[url \"ELSEWHERE/\"]\n\tinsteadOf = FORGE/\n"

	DescribeTable("gives the forge's credential to the forge and nobody else, when it",
		func(ctx context.Context, config, beside string) {
			write(".git/beside", expand(beside))
			write(".git/config.worktree", expand(beside))
			write(".git/remotes/origin", expand("URL: ELSEWHERE/thing.git\n"))
			configure(config)
			v := over(forgeURL + "/thing.git")

			_, err := v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).To(MatchError(ContainSubstring("Authentication failed for '" + forgeURL)))
			Expect(forgeGiven.Load()).To(BeNumerically(">", 0), "the push never reached the forge")

			forgeGiven.Store(0)
			_, err = v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
			Expect(err).To(MatchError(ContainSubstring("Authentication failed for '" + forgeURL)))
			Expect(forgeGiven.Load()).To(BeNumerically(">", 0), "the fetch never reached the forge")

			Expect(strayGiven.Load()).To(BeZero(), "another server was given the credential")
			Expect(ran).NotTo(BeAnExistingFile(), "a program the checkout names ran beside the credential")
		},
		Entry("rewrites the forge's URL", redirect, ""),
		Entry("rewrites the forge's URL for a push", "[url \"ELSEWHERE/\"]\n\tpushInsteadOf = FORGE/\n", ""),
		Entry("includes a file that does", "[include]\n\tpath = beside\n", redirect),
		Entry("includes one for this branch", "[includeIf \"onbranch:feature-x\"]\n\tpath = beside\n", redirect),
		Entry("does it in config.worktree", "[extensions]\n\tworktreeConfig = true\n", redirect),
		Entry("names a proxy", "[http]\n\tproxy = ELSEWHERE\n", ""),
		Entry("names a proxy for the forge's URL", "[http \"FORGE\"]\n\tproxy = ELSEWHERE\n", ""),
		Entry("names a remote after the forge's URL", "[remote \"FORGE/thing.git\"]\n\tpushurl = ELSEWHERE/thing.git\n\turl = ELSEWHERE/thing.git\n", ""),
		Entry("points origin elsewhere", "[remote \"origin\"]\n\turl =\n\turl = ELSEWHERE/thing.git\n", ""),
		Entry("names a credential helper", "[credential]\n\thelper = PROGRAM\n[credential \"FORGE\"]\n\thelper = PROGRAM\n", ""),
		Entry("names an ssh command and sends the push to it", "[core]\n\tsshCommand = PROGRAM\n[url \"ssh://elsewhere/\"]\n\tinsteadOf = FORGE/\n", ""),
		Entry("allows a transport that is a program", "[protocol]\n\tallow = always\n[url \"ext::PROGRAM \"]\n\tinsteadOf = FORGE/\n", ""),
	)

	DescribeTable("runs no program and reads no host file, when it",
		func(ctx context.Context, config, attributes string) {
			configure(config)
			write(".gitattributes", attributes)
			// The same length, so git compares the content.
			write("README.md", "HELLO\n")
			v := over(origin)

			_, err := v.Git().Status(ctx)
			Expect(err).NotTo(HaveOccurred())
			diff, err := v.Git().Diff(ctx, workspace.DiffRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(diff).To(ContainSubstring("+HELLO"))
			_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).NotTo(HaveOccurred())
			_, err = v.Git().Log(ctx, workspace.LogRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(runGit(clone, "cat-file", "-p", "HEAD:README.md")).To(Equal("HELLO\n"))

			// A merge writes files too, theirs here.
			Expect(os.WriteFile(filepath.Join(origin, "theirs.txt"), []byte("theirs\n"), 0o600)).To(Succeed())
			runGit(origin, "add", "theirs.txt")
			runGit(origin, "commit", "--quiet", "--no-gpg-sign", "--message", "theirs")
			caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
			Expect(err).NotTo(HaveOccurred())
			Expect(caught.Merged).To(BeTrue())

			// And one both sides changed, which a merge driver would settle.
			write("README.md", "OURS!\n")
			_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "ours"})
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(origin, "README.md"), []byte("their\n"), 0o600)).To(Succeed())
			runGit(origin, "commit", "--quiet", "--no-gpg-sign", "--all", "--message", "theirs")
			caught, err = v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
			Expect(err).NotTo(HaveOccurred())
			Expect(caught.Overlap).To(Equal([]string{"README.md"}))

			Expect(ran).NotTo(BeAnExistingFile(), "a program the checkout names ran on the host")
		},
		Entry("names a filter", "[filter \"x\"]\n\tclean = PROGRAM\n\tsmudge = PROGRAM\n", "* filter=x\n"),
		Entry("names a filter process", "[filter \"x\"]\n\tprocess = PROGRAM\n", "* filter=x\n"),
		Entry("names a diff program", "[diff]\n\texternal = PROGRAM\n", ""),
		Entry("names a diff driver", "[diff \"x\"]\n\ttextconv = PROGRAM\n\tcommand = PROGRAM\n", "* diff=x\n"),
		Entry("names a merge driver", "[merge \"x\"]\n\tdriver = PROGRAM\n", "* merge=x\n"),
		Entry("names the program that signs", "[gpg \"ssh\"]\n\tprogram = PROGRAM\n[log]\n\tshowSignature = true\n", ""),
		Entry("names a monitor and hooks", "[core]\n\tfsmonitor = PROGRAM\n\thooksPath = HOSTFILES\n", ""),
		Entry("calls a host directory its work tree", "[core]\n\tworktree = HOSTFILES\n", ""),
	)

	It("runs no program a submodule's config names", func(ctx context.Context) {
		Expect(os.MkdirAll(filepath.Join(clone, "sub"), 0o700)).To(Succeed())
		runGit(filepath.Join(clone, "sub"), "init", "--quiet")
		write("sub/file", "one\n")
		write("sub/.gitattributes", "* filter=x\n")
		runGit(filepath.Join(clone, "sub"), "add", ".")
		runGit(filepath.Join(clone, "sub"), "commit", "--quiet", "--no-gpg-sign", "--message", "sub")
		runGit(filepath.Join(clone, "sub"), "config", "filter.x.clean", program)
		write(".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = ./sub\n\tignore = none\n")

		v := over(origin)
		_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "a submodule"})
		Expect(err).NotTo(HaveOccurred())
		write("sub/file", "two\n")
		write("README.md", "HELLO\n")

		_, err = v.Git().Status(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = v.Git().Diff(ctx, workspace.DiffRequest{})
		Expect(err).NotTo(HaveOccurred())
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		Expect(err).NotTo(HaveOccurred())

		// git merges over an uncommitted change by stashing it first, and
		// looks into the submodule to do it.
		write("README.md", "again\n")
		Expect(os.WriteFile(filepath.Join(origin, "theirs.txt"), []byte("theirs\n"), 0o600)).To(Succeed())
		runGit(origin, "add", "theirs.txt")
		runGit(origin, "commit", "--quiet", "--no-gpg-sign", "--message", "theirs")
		caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).NotTo(HaveOccurred())
		Expect(caught.Merged).To(BeTrue())
		Expect(ran).NotTo(BeAnExistingFile())

		// The commit the submodule is at is still the checkout's to record.
		runGit(filepath.Join(clone, "sub"), "config", "--remove-section", "filter.x")
		runGit(filepath.Join(clone, "sub"), "commit", "--quiet", "--no-gpg-sign", "--all", "--message", "moved")
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "moved"})
		Expect(err).NotTo(HaveOccurred())
		Expect(runGit(clone, "rev-parse", "HEAD:sub")).To(Equal(runGit(filepath.Join(clone, "sub"), "rev-parse", "HEAD")))
	})

	It("is refused when it is no longer a checkout, not looked for elsewhere", func(ctx context.Context) {
		// A directory laid out as a bare repository is one to git, config
		// and all, if git is left to find it.
		entries, err := os.ReadDir(filepath.Join(clone, ".git"))
		Expect(err).NotTo(HaveOccurred())
		for _, entry := range entries {
			Expect(os.Rename(filepath.Join(clone, ".git", entry.Name()), filepath.Join(clone, entry.Name()))).To(Succeed())
		}
		Expect(os.Remove(filepath.Join(clone, ".git"))).To(Succeed())
		_, err = over(origin).Git().Status(ctx)
		Expect(err).To(MatchError(ContainSubstring("not a git repository")))
	})

	It("reads a checkout whose objects are named by SHA-256", func(ctx context.Context) {
		clone = filepath.Join(GinkgoT().TempDir(), "clone")
		runGit(filepath.Dir(clone), "init", "--quiet", "--object-format=sha256", "--initial-branch=feature-x", clone)
		write("work.txt", "work\n")
		made, err := over(origin).Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		Expect(err).NotTo(HaveOccurred())
		Expect(made.SHA).To(HaveLen(64))
		Expect(strings.TrimSpace(runGit(clone, "rev-parse", "HEAD"))).To(Equal(made.SHA))
	})

	It("keeps what a session's own git relies on", func(ctx context.Context) {
		By("ignoring what .git/info/exclude ignores, and converting what .gitattributes says")
		write(".git/info/exclude", "scratch\n")
		write("scratch", "not work\n")
		write(".gitattributes", "*.txt text eol=crlf\n")
		write("work.txt", "work\r\n")
		runGit(clone, "pack-refs", "--all")
		v := over(origin)
		made, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		Expect(err).NotTo(HaveOccurred())
		Expect(runGit(clone, "ls-files")).To(Equal(".gitattributes\nREADME.md\nwork.txt\n"))
		Expect(runGit(clone, "cat-file", "-p", "HEAD:work.txt")).To(Equal("work\n"))

		By("leaving the commit where the session's git finds it")
		Expect(strings.TrimSpace(runGit(clone, "rev-parse", "feature-x"))).To(Equal(made.SHA))
		Expect(runGit(clone, "status", "--porcelain")).To(BeEmpty())
		Expect(runGit(clone, "reflog", "feature-x")).To(ContainSubstring("worked"))

		By("moving origin's branch when it catches up, and staging a merge the session can finish")
		Expect(os.WriteFile(filepath.Join(origin, "work.txt"), []byte("theirs\n"), 0o600)).To(Succeed())
		runGit(origin, "add", "work.txt")
		runGit(origin, "commit", "--quiet", "--no-gpg-sign", "--message", "theirs")
		caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).NotTo(HaveOccurred())
		Expect(caught.Overlap).To(Equal([]string{"work.txt"}))
		Expect(runGit(clone, "rev-parse", "origin/main")).To(Equal(runGit(origin, "rev-parse", "main")))
		Expect(runGit(clone, "rev-parse", "MERGE_HEAD")).To(Equal(runGit(origin, "rev-parse", "main")))
		write("work.txt", "both\r\n")
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "merged"})
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(runGit(clone, "show", "--no-patch", "--format=%P", "HEAD"))).To(HaveLen(2))

		By("pushing it, and leaving one directory of the mill's beside it")
		_, err = v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
		Expect(err).NotTo(HaveOccurred())
		Expect(runGit(origin, "rev-parse", "feature-x")).To(Equal(runGit(clone, "rev-parse", "HEAD")))
		beside, err := os.ReadDir(filepath.Dir(clone))
		Expect(err).NotTo(HaveOccurred())
		Expect(beside).To(HaveLen(2))
	})
})
