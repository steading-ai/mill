package verbs_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // git's object names
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/forge"
	"github.com/steading-ai/mill/internal/workspace"
	"github.com/steading-ai/mill/internal/workspace/redact"
	"github.com/steading-ai/mill/internal/workspace/signing"
	"github.com/steading-ai/mill/internal/workspace/verbs"
)

// interposer spawns for real, and lets a spec act as the session between the
// mill deciding on a command and git running it.
type interposer struct {
	recorder
	before func(args []string)
}

func (i *interposer) Exec(ctx context.Context, command workspace.Command) (*workspace.Process, error) {
	if i.before != nil {
		i.before(command.Args)
	}
	return i.recorder.Exec(ctx, command)
}

// looseObject is a git object as a file under .git/objects holds it, and the
// name its content gives it.
func looseObject(kind, content string) (name string, file []byte) {
	GinkgoHelper()
	body := fmt.Sprintf("%s %d\x00%s", kind, len(content), content)
	var out bytes.Buffer
	z := zlib.NewWriter(&out)
	_, err := z.Write([]byte(body))
	Expect(err).NotTo(HaveOccurred())
	Expect(z.Close()).To(Succeed())
	sum := sha1.Sum([]byte(body)) //nolint:gosec // git's object names
	return hex.EncodeToString(sum[:]), out.Bytes()
}

// indexNaming is a git index of one file, at a path git would not write there
// itself.
func indexNaming(path, blob string) []byte {
	GinkgoHelper()
	id, err := hex.DecodeString(blob)
	Expect(err).NotTo(HaveOccurred())
	var out bytes.Buffer
	out.WriteString("DIRC")
	for _, word := range []uint32{2, 1} {
		Expect(binary.Write(&out, binary.BigEndian, word)).To(Succeed())
	}
	entry := make([]byte, 40)
	binary.BigEndian.PutUint32(entry[24:], 0o100644)
	entry = append(entry, id...)
	entry = binary.BigEndian.AppendUint16(entry, uint16(len(path))) //nolint:gosec // a short path
	entry = append(entry, path...)
	entry = append(entry, make([]byte, 8-len(entry)%8)...)
	out.Write(entry)
	sum := sha1.Sum(out.Bytes()) //nolint:gosec // git's own checksum
	out.Write(sum[:])
	return out.Bytes()
}

// elsewhereForge names a repository other than the one it pushes to.
type elsewhereForge struct {
	*catchUpForge
	named string
}

func (f elsewhereForge) Repo() forge.Repo { return forge.Repo{CloneURL: f.named} }

var _ = Describe("A checkout a session works in", Label("unit"), func() {
	const secret = "the-hosts-own-words"

	var (
		origin, clone, host string
		spawn               *interposer
		key                 *signing.Key
		v                   verbs.Verbs
	)

	BeforeEach(func(ctx context.Context) {
		origin = repository()
		clone = cloneOf(origin, "feature-x")
		host = filepath.Join(GinkgoT().TempDir(), "host")
		Expect(os.Mkdir(host, 0o700)).To(Succeed())
		var err error
		key, err = signing.Generate(ctx, workspace.Spawner{Floor: []string{"PATH=" + os.Getenv("PATH")}},
			GinkgoT().TempDir(), "mill", "mill@example.test")
		Expect(err).NotTo(HaveOccurred())
		spawn = &interposer{}
		v = verbs.Verbs{
			Host:  verbs.Host{Execer: spawn, Redactor: redact.New()},
			Forge: &catchUpForge{origin: origin},
			Checkout: func() (verbs.Checkout, error) {
				return verbs.Checkout{Dir: clone, Branch: "feature-x", Signer: key}, nil
			},
		}
	})

	in := func(name string) string { return filepath.Join(clone, name) }
	write := func(path, content string) {
		GinkgoHelper()
		Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
		_ = os.Remove(path)
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	}
	commitOn := func(dir, file, content string) string {
		GinkgoHelper()
		write(filepath.Join(dir, file), content)
		runGit(dir, "add", file)
		runGit(dir, "commit", "--quiet", "--no-gpg-sign", "--message", content)
		return strings.TrimSpace(runGit(dir, "rev-parse", "HEAD"))
	}
	// everyVerb has the session call each of them, whatever the one before
	// answered, and returns all it was told.
	everyVerb := func(ctx context.Context) string {
		var said strings.Builder
		tell := func(what any, err error) { _, _ = fmt.Fprintf(&said, "%+v\n%v\n", what, err) }
		status, err := v.Git().Status(ctx)
		tell(status, err)
		diff, err := v.Git().Diff(ctx, workspace.DiffRequest{})
		tell(diff, err)
		made, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		tell(made, err)
		diff, err = v.Git().Diff(ctx, workspace.DiffRequest{Staged: true})
		tell(diff, err)
		log, err := v.Git().Log(ctx, workspace.LogRequest{})
		tell(log, err)
		pushed, err := v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
		tell(pushed, err)
		caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		tell(caught, err)
		return said.String()
	}
	contents := func(dir string) map[string]string {
		GinkgoHelper()
		found := map[string]string{}
		Expect(filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				found[path] = ""
				return err
			}
			content, err := os.ReadFile(path)
			found[path] = string(content)
			return err
		})).To(Succeed())
		return found
	}

	DescribeTable("has no verb write to the host, when the session links to it from .git's",
		func(ctx context.Context, name string) {
			// What was there goes along, so git has every reason to use it.
			there := filepath.Join(host, "there")
			if err := os.Rename(in(".git/"+name), there); err != nil {
				write(there, secret)
			}
			Expect(os.MkdirAll(filepath.Dir(in(".git/"+name)), 0o700)).To(Succeed())
			Expect(os.Symlink(there, in(".git/"+name))).To(Succeed())
			before := contents(host)

			write(in("work.txt"), "work\n")
			commitOn(origin, "theirs.txt", "theirs")
			everyVerb(ctx)
			Expect(contents(host)).To(Equal(before))
		},
		func(name string) string { return name },
		Entry(nil, "COMMIT_EDITMSG"), Entry(nil, "FETCH_HEAD"), Entry(nil, "ORIG_HEAD"),
		Entry(nil, "MERGE_HEAD"), Entry(nil, "MERGE_MSG"), Entry(nil, "MERGE_MODE"), Entry(nil, "AUTO_MERGE"),
		Entry(nil, "HEAD"), Entry(nil, "index"), Entry(nil, "packed-refs"), Entry(nil, "config"),
		Entry(nil, "logs"), Entry(nil, "logs/HEAD"), Entry(nil, "logs/refs/heads/feature-x"),
		Entry(nil, "refs"), Entry(nil, "refs/heads"), Entry(nil, "refs/heads/feature-x"), Entry(nil, "refs/remotes"),
		Entry(nil, "objects"), Entry(nil, "objects/pack"), Entry(nil, "objects/info"), Entry(nil, "info"),
	)

	It("has no verb write to the host, when .git is a link to a repository there", func(ctx context.Context) {
		Expect(os.Rename(in(".git"), filepath.Join(host, "there"))).To(Succeed())
		Expect(os.Symlink(filepath.Join(host, "there"), in(".git"))).To(Succeed())
		before := contents(host)
		write(in("work.txt"), "work\n")
		everyVerb(ctx)
		Expect(contents(host)).To(Equal(before))
	})

	DescribeTable("tells a session nothing of another repository on the host, when it",
		func(ctx context.Context, point func(other, head string)) {
			other := filepath.Join(host, "other")
			runGit(host, "init", "--quiet", "--initial-branch=feature-x", other)
			head := commitOn(other, "secret.txt", secret)
			point(other, head)
			write(in("work.txt"), "work\n")
			Expect(everyVerb(ctx)).NotTo(ContainSubstring(secret))
			Expect(runGit(origin, "log", "--all", "--format=%s")).NotTo(ContainSubstring(secret))
		},
		Entry("borrows its objects", func(other, head string) {
			write(in(".git/objects/info/alternates"), filepath.Join(other, ".git", "objects")+"\n")
			write(in(".git/refs/heads/feature-x"), head+"\n")
		}),
		Entry("links to its objects and its branch", func(other, _ string) {
			Expect(os.RemoveAll(in(".git/objects"))).To(Succeed())
			Expect(os.Symlink(filepath.Join(other, ".git", "objects"), in(".git/objects"))).To(Succeed())
			Expect(os.Remove(in(".git/refs/heads/feature-x"))).To(Succeed())
			Expect(os.Symlink(filepath.Join(other, ".git", "refs", "heads", "feature-x"), in(".git/refs/heads/feature-x"))).To(Succeed())
		}),
		Entry("makes .git a file that names it", func(other, _ string) {
			Expect(os.RemoveAll(in(".git"))).To(Succeed())
			write(in(".git"), "gitdir: "+filepath.Join(other, ".git")+"\n")
		}),
		Entry("makes .git a link to it", func(other, _ string) {
			Expect(os.RemoveAll(in(".git"))).To(Succeed())
			Expect(os.Symlink(filepath.Join(other, ".git"), in(".git"))).To(Succeed())
		}),
	)

	It("has no verb read or remove a host file an index names", func(ctx context.Context) {
		write(filepath.Join(host, "secret.txt"), secret)
		up, err := filepath.Rel(clone, filepath.Join(host, "secret.txt"))
		Expect(err).NotTo(HaveOccurred())
		blob := strings.TrimSpace(runGit(clone, "rev-parse", "HEAD:README.md"))
		Expect(os.WriteFile(in(".git/index"), indexNaming(up, blob), 0o600)).To(Succeed())
		Expect(everyVerb(ctx)).NotTo(ContainSubstring(secret))
		Expect(contents(host)).To(HaveKeyWithValue(filepath.Join(host, "secret.txt"), secret))
		Expect(runGit(origin, "grep", "-c", "", "main")).NotTo(ContainSubstring("secret.txt"))
	})

	It("has no verb follow a directory the session swaps for a link to the host", func(ctx context.Context) {
		write(filepath.Join(host, "file"), secret)
		for n := range 40 {
			write(in(fmt.Sprintf("a%02d", n)), strings.Repeat("filler\n", 200))
		}
		write(in("dir/file"), "the checkout's\n")
		runGit(clone, "add", ".")
		runGit(clone, "commit", "--quiet", "--no-gpg-sign", "--message", "files")

		done, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-done:
					return
				default:
				}
				_ = os.Rename(in("dir"), in(".git/kept"))
				_ = os.Symlink(host, in("dir"))
				_ = os.Remove(in("dir"))
				_ = os.Rename(in(".git/kept"), in("dir"))
			}
		}()
		var said strings.Builder
		for range 25 {
			diff, _ := v.Git().Diff(ctx, workspace.DiffRequest{})
			said.WriteString(diff)
			_, _ = v.Git().Commit(ctx, workspace.CommitRequest{Message: "raced", AllowEmpty: true})
		}
		close(done)
		<-stopped
		said.WriteString(runGit(clone, "log", "--patch", "--all"))
		Expect(said.String()).NotTo(ContainSubstring(secret))
	})

	It("has a merge write nothing through a directory the session swaps as it starts", func(ctx context.Context) {
		write(in("dir/file"), "the checkout's\n")
		_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "files"})
		Expect(err).NotTo(HaveOccurred())
		commitOn(origin, "dir/theirs", "theirs")
		spawn.before = func(args []string) {
			if contains(args, "merge") {
				_ = os.RemoveAll(in("dir"))
				_ = os.Symlink(host, in("dir"))
			}
		}
		_, _ = v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(contents(host)).To(HaveLen(1), "only the directory itself")
	})

	Describe("pushing", func() {
		var unsigned, signed string

		BeforeEach(func(ctx context.Context) {
			write(in("work.txt"), "work\n")
			made, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).NotTo(HaveOccurred())
			signed = made.SHA
			unsigned = commitOn(clone, "sneaked.txt", "sneaked")
		})

		// commitOver is a commit by the mill on top of the unsigned one.
		commitOver := func() string {
			GinkgoHelper()
			write(in("more.txt"), "more\n")
			made, err := v.Git().Commit(context.Background(), workspace.CommitRequest{Message: "more"})
			Expect(err).NotTo(HaveOccurred())
			return made.SHA
		}
		published := func() string { return runGit(origin, "log", "--all", "--format=%s") }

		DescribeTable("publishes no commit the mill did not sign, when the session",
			func(ctx context.Context, hide func()) {
				hide()
				_, err := v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
				Expect(err).To(HaveOccurred())
				Expect(published()).NotTo(ContainSubstring("sneaked"))
			},
			Entry("hides nothing", func() {}),
			Entry("says a remote has it", func() { runGit(clone, "update-ref", "refs/remotes/x/y", "HEAD") }),
			Entry("replaces it with one that is signed", func() { runGit(clone, "replace", unsigned, signed) }),
			Entry("has HEAD somewhere else", func() { runGit(clone, "checkout", "--quiet", "--detach", signed) }),
			Entry("says the history starts after it", func() {
				write(in(".git/shallow"), commitOver()+"\n")
			}),
			Entry("says the history starts after it, and drops it", func() {
				write(in(".git/shallow"), commitOver()+"\n")
				Expect(os.Remove(in(".git/objects/" + unsigned[:2] + "/" + unsigned[2:]))).To(Succeed())
			}),
			Entry("says the history starts at it", func() { write(in(".git/shallow"), unsigned+"\n") }),
			Entry("files a signed commit under its name until the push", func() {
				commitOver()
				name := in(".git/objects/" + unsigned[:2] + "/" + unsigned[2:])
				own, err := os.ReadFile(name)
				Expect(err).NotTo(HaveOccurred())
				_, file := looseObject("commit", runGit(clone, "cat-file", "commit", signed))
				write(name, string(file))
				spawn.before = func(args []string) {
					if contains(args, "push") {
						write(name, string(own))
					}
				}
			}),
		)

		It("publishes what it checked, when the session moves the branch in between", func(ctx context.Context) {
			runGit(clone, "reset", "--quiet", "--hard", signed)
			spawn.before = func(args []string) {
				if contains(args, "push") {
					write(in(".git/refs/heads/feature-x"), unsigned+"\n")
				}
			}
			_, err := v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(runGit(origin, "rev-parse", "feature-x"))).To(Equal(signed))
			Expect(published()).NotTo(ContainSubstring("sneaked"))
		})

		It("takes the forge's word for commits the session fetched from it", func(ctx context.Context) {
			runGit(clone, "reset", "--quiet", "--hard", signed)
			theirs := commitOn(origin, "theirs.txt", "theirs")
			runGit(clone, "fetch", "--quiet", "origin")
			runGit(clone, "merge", "--quiet", "--no-commit", "--no-ff", theirs)
			merged, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "merged"})
			Expect(err).NotTo(HaveOccurred())
			_, err = v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(runGit(origin, "rev-parse", "feature-x"))).To(Equal(merged.SHA))
		})
	})

	// The forge has an unsigned commit and one the mill's key signed over it,
	// where the mill never fetches: on GitHub, a fork's pull request. The
	// session drops the unsigned one from the checkout and says history starts
	// at the signed one, so the mill's repository has the one and not the
	// other.
	Describe("pushing a history the forge has and the mill does not", func() {
		const pull = "refs/pull/1/head"
		var unsigned string

		BeforeEach(func() { unsigned = commitOn(clone, "sneaked.txt", "sneaked") })

		hide := func(signed string) {
			GinkgoHelper()
			Expect(os.Remove(in(".git/objects/" + unsigned[:2] + "/" + unsigned[2:]))).To(Succeed())
			write(in(".git/shallow"), signed+"\n")
		}
		refused := func(ctx context.Context) {
			GinkgoHelper()
			_, err := v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).To(MatchError(verbs.ErrUnsigned))
			Expect(runGit(origin, "log", "--branches", "--format=%s")).NotTo(ContainSubstring("sneaked"))
		}

		It("publishes none of it, when the mill signed over it in an earlier run", func(ctx context.Context) {
			write(in("over.txt"), "over\n")
			made, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "over"})
			Expect(err).NotTo(HaveOccurred())
			_, err = v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).To(MatchError(verbs.ErrUnsigned))
			runGit(clone, "push", "--quiet", "origin", made.SHA+":"+pull)

			clone = cloneOf(origin, "feature-y")
			v.Checkout = func() (verbs.Checkout, error) {
				return verbs.Checkout{Dir: clone, Branch: "feature-y", Signer: key}, nil
			}
			runGit(clone, "fetch", "--quiet", "origin", pull)
			runGit(clone, "reset", "--quiet", "--hard", made.SHA)
			hide(made.SHA)
			refused(ctx)
		})

		It("publishes none of it, when a mill signed over it before it kept a repository", func(ctx context.Context) {
			write(in("over.txt"), "over\n")
			runGit(clone, "add", "over.txt")
			runGit(clone, append(key.GitConfig(), "commit", "--quiet", "-S", "--message", "over")...)
			runGit(clone, "push", "--quiet", "origin", unsigned+":"+pull)
			runGit(origin, "config", "receive.shallowUpdate", "true")
			hide(strings.TrimSpace(runGit(clone, "rev-parse", "HEAD")))
			refused(ctx)
		})
	})

	It("carries back what a verb changed and leaves the rest alone", func(ctx context.Context) {
		By("a commit of an edit, an addition, a removal, a link, a program and a file that became a directory")
		write(in("gone.txt"), "gone\n")
		write(in("turned"), "a file\n")
		_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "first"})
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Remove(in("gone.txt"))).To(Succeed())
		write(in("README.md"), "HELLO\n")
		Expect(os.Remove(in("turned"))).To(Succeed())
		write(in("turned/inside"), "a directory\n")
		Expect(os.Symlink("README.md", in("link"))).To(Succeed())
		write(in("program"), "#!/bin/sh\n")
		Expect(os.Chmod(in("program"), 0o700)).To(Succeed())
		status, err := v.Git().Status(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Files).To(ConsistOf(
			workspace.FileStatus{Code: " M", Path: "README.md"}, workspace.FileStatus{Code: " D", Path: "gone.txt"},
			workspace.FileStatus{Code: " D", Path: "turned"},
			workspace.FileStatus{Code: "??", Path: "link"}, workspace.FileStatus{Code: "??", Path: "program"}))
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "second"})
		Expect(err).NotTo(HaveOccurred())
		Expect(runGit(clone, "status", "--porcelain")).To(BeEmpty())
		Expect(runGit(clone, "ls-tree", "-r", "--format=%(objectmode) %(path)", "HEAD")).To(Equal(
			"100644 README.md\n120000 link\n100755 program\n100644 turned/inside\n"))

		By("a merge that adds, edits and removes, around a file the session has not committed")
		commitOn(origin, "new/theirs.txt", "theirs")
		write(in("unfinished.txt"), "unfinished\n")
		caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).NotTo(HaveOccurred())
		Expect(caught.Merged).To(BeTrue())
		Expect(runGit(clone, "status", "--porcelain")).To(Equal("?? unfinished.txt\n"))
		Expect(os.ReadFile(in("new/theirs.txt"))).To(Equal([]byte("theirs")))
		runGit(origin, "rm", "--quiet", "new/theirs.txt")
		runGit(origin, "commit", "--quiet", "--no-gpg-sign", "--message", "removed")
		_, err = v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).NotTo(HaveOccurred())
		Expect(in("new")).NotTo(BeADirectory())
		Expect(in("unfinished.txt")).To(BeAnExistingFile())
		runGit(clone, "fsck", "--strict")
	})

	It("refuses to carry a commit back over one the session made meanwhile", func(ctx context.Context) {
		write(in("work.txt"), "work\n")
		var theirs string
		spawn.before = func(args []string) {
			if contains(args, "commit") && theirs == "" {
				theirs = "pending"
				theirs = commitOn(clone, "sessions.txt", "the session's")
			}
		}
		_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		Expect(err).To(MatchError(ContainSubstring("changed")))
		Expect(strings.TrimSpace(runGit(clone, "rev-parse", "feature-x"))).To(Equal(theirs))
		Expect(in(".git/index.lock")).NotTo(BeAnExistingFile())
	})

	// whole is what a session's own git makes of the checkout after a verb
	// that went through: every object a ref, the index or a merge names, and
	// the commit before it readable.
	whole := func() {
		GinkgoHelper()
		runGit(clone, "fsck", "--strict", "--no-dangling")
		runGit(clone, "diff", "--stat", "HEAD~1", "HEAD")
		runGit(clone, "ls-tree", "-r", "HEAD")
	}

	DescribeTable("gives the next verb's commit all it needs, after one that did not give back because",
		func(ctx context.Context, interrupt func(cancel context.CancelFunc) func(args []string)) {
			for index := range 5 {
				write(in(fmt.Sprintf("made/%d.txt", index)), fmt.Sprintf("made %d\n", index))
			}
			stopped, cancel := context.WithCancel(ctx)
			defer cancel()
			spawn.before = interrupt(cancel)
			_, err := v.Git().Commit(stopped, workspace.CommitRequest{Message: "first try"})
			Expect(err).To(HaveOccurred())
			spawn.before = nil

			_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "second try"})
			Expect(err).NotTo(HaveOccurred())
			whole()
			Expect(runGit(clone, "show", "HEAD:made/1.txt")).To(Equal("made 1\n"))
		},
		Entry("the session made a branch meanwhile", func(context.CancelFunc) func([]string) {
			return once("commit", func() { runGit(clone, "branch", "aside") })
		}),
		Entry("the session staged a file meanwhile", func(context.CancelFunc) func([]string) {
			return once("commit", func() { write(in("staged.txt"), "staged\n"); runGit(clone, "add", "staged.txt") })
		}),
		Entry("the session committed meanwhile", func(context.CancelFunc) func([]string) {
			return once("commit", func() { commitOn(clone, "sessions.txt", "the session's") })
		}),
		Entry("the mill stopped after git committed", func(cancel context.CancelFunc) func([]string) {
			return once("log", cancel)
		}),
	)

	It("keeps a commit the session made while the verb gave back, with git's plumbing", func(ctx context.Context) {
		var made string
		spawn.before = once("rev-list", func() {
			tip := strings.TrimSpace(runGit(clone, "rev-parse", "refs/heads/feature-x"))
			made = strings.TrimSpace(runGit(clone, "commit-tree", tip+"^{tree}", "-p", tip, "-m", "session"))
			runGit(clone, "update-ref", "refs/heads/feature-x", made, tip)
		})
		_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "mill", AllowEmpty: true})
		Expect(err).To(MatchError(ContainSubstring("try again")))
		Expect(runGit(clone, "rev-parse", "refs/heads/feature-x")).To(Equal(made + "\n"))
	})

	It("leaves nothing in the work tree when giving a file fails", func(ctx context.Context) {
		commitOn(origin, "theirs.txt", "theirs")
		spawn.before = once("rev-list", func() { write(in("theirs.txt/inside"), "the session's\n") })
		_, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).To(HaveOccurred())
		spawn.before = nil
		var left []string
		Expect(filepath.WalkDir(clone, func(name string, entry fs.DirEntry, err error) error {
			if entry != nil && entry.Name() == ".git" {
				return filepath.SkipDir
			}
			if entry != nil && strings.HasPrefix(entry.Name(), ".mill") {
				left = append(left, name)
			}
			return err
		})).To(Succeed())
		Expect(left).To(BeEmpty())

		Expect(os.RemoveAll(in("theirs.txt"))).To(Succeed())
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked", AllowEmpty: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(in(".git/mill-file")).NotTo(BeAnExistingFile())
		whole()
	})

	Describe("an object file the session wrote that is not what it says", func() {
		It("stops reading a loose one when the verb's time is up", func(ctx context.Context) {
			var bomb bytes.Buffer
			deflate, err := zlib.NewWriterLevel(&bomb, zlib.BestSpeed)
			Expect(err).NotTo(HaveOccurred())
			_, err = fmt.Fprintf(deflate, "blob %d\x00", 1<<30-1)
			Expect(err).NotTo(HaveOccurred())
			zeros := make([]byte, 1<<20)
			for range 4 << 10 {
				_, err = deflate.Write(zeros)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(deflate.Close()).To(Succeed())
			write(in(".git/objects/ab/"+strings.Repeat("c", 38)), bomb.String())

			short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
			defer cancel()
			started := time.Now()
			_, err = v.Git().Status(short)
			Expect(err).To(HaveOccurred())
			Expect(time.Since(started)).To(BeNumerically("<", 2*time.Second))
		})

		It("tries a pack git cannot index once, not on every verb", func(ctx context.Context) {
			garbage := make([]byte, 1<<20)
			_, _ = rand.Read(garbage)
			write(in(".git/objects/pack/pack-"+strings.Repeat("d", 40)+".pack"), string(garbage))
			for range 2 {
				_, err := v.Git().Status(ctx)
				Expect(err).NotTo(HaveOccurred())
			}
			indexed := slices.DeleteFunc(slices.Clone(spawn.commands), func(command workspace.Command) bool {
				return !contains(command.Args, "index-pack")
			})
			Expect(indexed).To(HaveLen(1))
		})
	})

	Describe("a mill stopped while it gave back", func() {
		// stopGiving leaves the checkout and the mill's directory as a mill
		// killed partway through giving back would: its lock on the
		// checkout's index still there, and its note of that lock.
		stopGiving := func(ctx context.Context) {
			GinkgoHelper()
			lock, mark := in(".git/index.lock"), filepath.Join(filepath.Dir(clone), ".mill-clone", "giving")
			kept := filepath.Join(GinkgoT().TempDir(), "lock")
			var noted []byte
			stopped, cancel := context.WithCancel(ctx)
			defer cancel()
			spawn.before = once("rev-list", func() {
				Expect(os.Link(lock, kept)).To(Succeed())
				var err error
				noted, err = os.ReadFile(mark)
				Expect(err).NotTo(HaveOccurred())
				cancel()
			})
			write(in("work.txt"), "work\n")
			_, _ = v.Git().Commit(stopped, workspace.CommitRequest{Message: "stopped"})
			spawn.before = nil
			Expect(noted).NotTo(BeEmpty())
			Expect(os.Rename(kept, lock)).To(Succeed())
			Expect(os.WriteFile(mark, noted, 0o600)).To(Succeed())
		}

		It("leaves no lock the session or the next verb trips on", func(ctx context.Context) {
			stopGiving(ctx)
			_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).NotTo(HaveOccurred())
			runGit(clone, "add", "--all")
			whole()
		})

		It("leaves no lock on a ref it was giving", func(ctx context.Context) {
			mark := filepath.Join(filepath.Dir(clone), ".mill-clone", "giving")
			write(in("work.txt"), "work\n")
			_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).NotTo(HaveOccurred())
			// What giveBack notes as it takes a ref's lock, left as a mill
			// stopped before it renamed the lock into place would leave it.
			lock := in(".git/refs/heads/feature-x.lock")
			write(lock, runGit(clone, "rev-parse", "HEAD"))
			info, err := os.Stat(lock)
			Expect(err).NotTo(HaveOccurred())
			stat := info.Sys().(*syscall.Stat_t)
			noted := fmt.Appendf(nil, "%d %d .git/refs/heads/feature-x.lock\n", stat.Dev, stat.Ino)
			Expect(os.WriteFile(mark, noted, 0o600)).To(Succeed())

			write(in("more.txt"), "more\n")
			_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "more"})
			Expect(err).NotTo(HaveOccurred())
			Expect(lock).NotTo(BeAnExistingFile())
			whole()
		})

		It("leaves alone a lock the session's own git took since", func(ctx context.Context) {
			stopGiving(ctx)
			// Made while the noted lock still exists: a file made after
			// removing it can be handed the same inode number.
			write(in(".git/theirs.lock"), "")
			Expect(os.Rename(in(".git/theirs.lock"), in(".git/index.lock"))).To(Succeed())
			_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).To(MatchError(ContainSubstring("index.lock")))
			Expect(in(".git/index.lock")).To(BeAnExistingFile())
		})
	})

	It("gives a later verb what a catch-up the session made refuse had fetched", func(ctx context.Context) {
		theirs := commitOn(origin, "theirs.txt", "theirs")
		spawn.before = once("merge", func() { commitOn(clone, "sessions.txt", "the session's") })
		_, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).To(MatchError(ContainSubstring("changed")))
		spawn.before = nil

		write(in("work.txt"), "work\n")
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		Expect(err).NotTo(HaveOccurred())
		whole()
		Expect(strings.TrimSpace(runGit(clone, "rev-parse", "refs/remotes/origin/main"))).To(Equal(theirs))
		runGit(clone, "log", "--oneline", "refs/remotes/origin/main")
	})

	It("switches a resumed checkout to the run's branch and keeps what the session left", func(ctx context.Context) {
		runGit(clone, "checkout", "--quiet", "main")
		write(in("README.md"), "unfinished\n")
		write(in("staged.txt"), "staged\n")
		runGit(clone, "add", "staged.txt")
		before := runGit(clone, "status", "--porcelain")
		Expect(v.Host.Switch(ctx, clone, "feature-x")).To(Succeed())
		Expect(runGit(clone, "symbolic-ref", "HEAD")).To(Equal("refs/heads/feature-x\n"))
		Expect(runGit(clone, "rev-parse", "feature-x")).To(Equal(runGit(clone, "rev-parse", "main")))
		Expect(runGit(clone, "status", "--porcelain")).To(Equal(before))
		Expect(runGit(clone, "reflog", "-1", "--format=%gs", "HEAD")).To(Equal("checkout: moving from main to feature-x\n"))
	})

	It("makes a run without indexing again the packs git just cloned, and still indexes a session's", func(ctx context.Context) {
		for index := range 40 {
			write(filepath.Join(origin, fmt.Sprintf("many/%d.txt", index)), fmt.Sprintf("many %d\n", index))
		}
		runGit(origin, "add", "many")
		runGit(origin, "commit", "--quiet", "--no-gpg-sign", "--message", "many")
		runGit(origin, "gc", "--quiet")
		clone = filepath.Join(GinkgoT().TempDir(), "clone")
		Expect(v.Host.Clone(ctx, forge.GitAuth{}, origin, "", clone)).To(Succeed())
		Expect(v.Host.Switch(ctx, clone, "feature-x")).To(Succeed())
		indexed := func() bool {
			return slices.ContainsFunc(spawn.commands, func(command workspace.Command) bool {
				return contains(command.Args, "index-pack")
			})
		}
		Expect(indexed()).To(BeFalse())
		Expect(spawn.commands).NotTo(ContainElement(HaveField("Args", ContainElement("ls-files"))))
		Expect(runGit(clone, "symbolic-ref", "HEAD")).To(Equal("refs/heads/feature-x\n"))
		log, err := v.Git().Log(ctx, workspace.LogRequest{})
		Expect(err).NotTo(HaveOccurred())
		Expect(log).To(HaveLen(2))

		By("giving the checkout nothing it has already, when a catch-up stages a merge")
		inPack := func() int {
			GinkgoHelper()
			for line := range strings.Lines(runGit(clone, "count-objects", "-v")) {
				if count, found := strings.CutPrefix(line, "in-pack: "); found {
					var n int
					_, err := fmt.Sscan(count, &n)
					Expect(err).NotTo(HaveOccurred())
					return n
				}
			}
			return 0
		}
		write(in("README.md"), "ours\n")
		_, err = v.Git().Commit(ctx, workspace.CommitRequest{Message: "ours"})
		Expect(err).NotTo(HaveOccurred())
		commitOn(origin, "README.md", "theirs\n")
		before := inPack()
		caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
		Expect(err).NotTo(HaveOccurred())
		Expect(caught.Overlap).To(ConsistOf("README.md"))
		Expect(inPack() - before).To(BeNumerically("<", 10))
		runGit(clone, "merge", "--abort")

		By("indexing a pack the session made")
		commitOn(clone, "sessions.txt", "the session's")
		runGit(clone, "gc", "--quiet")
		log, err = v.Git().Log(ctx, workspace.LogRequest{})
		Expect(err).NotTo(HaveOccurred())
		Expect(log).To(HaveLen(4))
		Expect(indexed()).To(BeTrue())
	})

	Describe("the reads the evidence check makes", func() {
		listings := func() int {
			count := 0
			for _, command := range spawn.commands {
				if contains(command.Args, "ls-files") {
					count++
				}
			}
			return count
		}

		It("copies no file for a command that reads only history", func(ctx context.Context) {
			head, err := v.Runner().Run(ctx, nil, "rev-parse", "HEAD")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(head)).To(Equal(strings.TrimSpace(runGit(clone, "rev-parse", "HEAD"))))
			_, err = v.Runner().Run(ctx, nil, "merge-base", "--is-ancestor", "HEAD", "feature-x")
			Expect(err).NotTo(HaveOccurred())
			Expect(listings()).To(BeZero())
			write(in("work.txt"), "work\n")
			status, err := v.Runner().Run(ctx, nil, "status", "--porcelain")
			Expect(err).NotTo(HaveOccurred())
			Expect(status).To(Equal("?? work.txt\n"))
			Expect(listings()).To(Equal(1))
		})

		It("copies the checkout once for a group of them, and lets a verb run after", func(ctx context.Context) {
			git, release := v.Runner().(interface{ Hold() (forge.Git, func()) }).Hold()
			head := strings.TrimSpace(runGit(clone, "rev-parse", "HEAD"))
			for _, args := range [][]string{
				{"cat-file", "-e", head + "^{commit}"}, {"merge-base", "--is-ancestor", head, "feature-x"},
				{"status", "--porcelain"}, {"merge-base", "--is-ancestor", head, head}, {"show", "--no-patch", "--format=%an", head},
			} {
				_, err := git.Run(ctx, nil, args...)
				Expect(err).NotTo(HaveOccurred(), "%v", args)
			}
			Expect(listings()).To(Equal(1))
			release()
			write(in("work.txt"), "work\n")
			_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("a shallow checkout", func() {
		// verifyShallow has the mill deliver to forge, which origin's main
		// reaches through deliver.
		verifyShallow := func(ctx context.Context, forge string, deliver func()) {
			GinkgoHelper()
			Expect(runGit(clone, "rev-parse", "--is-shallow-repository")).To(Equal("true\n"))
			log, err := v.Git().Log(ctx, workspace.LogRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(log).To(HaveLen(1))

			write(in("work.txt"), "work\n")
			made, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
			Expect(err).NotTo(HaveOccurred())
			log, err = v.Git().Log(ctx, workspace.LogRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(log).To(HaveLen(2))
			_, err = v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.TrimSpace(runGit(forge, "rev-parse", "feature-x"))).To(Equal(made.SHA))

			commitOn(origin, "theirs.txt", "theirs")
			deliver()
			caught, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
			Expect(err).NotTo(HaveOccurred())
			Expect(caught.Merged).To(BeTrue())
			Expect(in("theirs.txt")).To(BeAnExistingFile())
			runGit(clone, "fsck", "--no-dangling")
			runGit(clone, "log", "--oneline")
			_, err = v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
			Expect(err).NotTo(HaveOccurred())
			Expect(runGit(forge, "rev-parse", "feature-x")).To(Equal(runGit(clone, "rev-parse", "HEAD")))
		}
		BeforeEach(func() {
			for _, name := range []string{"one", "two"} {
				commitOn(origin, name+".txt", name)
			}
		})

		It("logs, commits, pushes and catches up as one cloned in full does, when the mill cloned it", func(ctx context.Context) {
			shallow := filepath.Join(GinkgoT().TempDir(), "shallow")
			runGit(origin, "clone", "--quiet", "--bare", "--depth", "1", "file://"+origin, shallow)
			v.Forge = &catchUpForge{origin: shallow}
			clone = filepath.Join(GinkgoT().TempDir(), "clone")
			Expect(v.Host.Clone(ctx, forge.GitAuth{}, shallow, "", clone)).To(Succeed())
			Expect(v.Host.Switch(ctx, clone, "feature-x")).To(Succeed())
			verifyShallow(ctx, shallow, func() { runGit(origin, "push", "--quiet", shallow, "main") })
		})

		It("logs, commits, pushes and catches up as one cloned in full does, when the run is older than the mill's repository", func(ctx context.Context) {
			clone = filepath.Join(GinkgoT().TempDir(), "clone")
			runGit(origin, "clone", "--quiet", "--depth", "1", "file://"+origin, clone)
			runGit(clone, "checkout", "--quiet", "-b", "feature-x")
			verifyShallow(ctx, origin, func() {})
		})
	})

	It("shares no file with a repository on the host it was cloned from, a linked work tree included", func(ctx context.Context) {
		linked := filepath.Join(GinkgoT().TempDir(), "linked")
		runGit(origin, "worktree", "add", "--quiet", "-b", "linked", linked)
		clone = filepath.Join(GinkgoT().TempDir(), "clone")
		Expect(v.Host.Clone(ctx, forge.GitAuth{}, linked, "", clone)).To(Succeed())
		Expect(v.Host.BranchOf(ctx, clone)).To(Equal("linked"))
		Expect(filepath.WalkDir(in(".git/objects"), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			Expect(info.Sys().(*syscall.Stat_t).Nlink).To(BeEquivalentTo(1), path)
			return err
		})).To(Succeed())

		By("knowing from the clone what the forge has, without asking it")
		Expect(v.Host.Switch(ctx, clone, "feature-x")).To(Succeed())
		Expect(strings.TrimSpace(runGit(clone, "branch", "--show-current"))).To(Equal("feature-x"))
		write(in("work.txt"), "work\n")
		_, err := v.Git().Commit(ctx, workspace.CommitRequest{Message: "worked"})
		Expect(err).NotTo(HaveOccurred())
		_, err = v.ForgeVerbs().Push(ctx, workspace.PushRequest{})
		Expect(err).NotTo(HaveOccurred())
		for _, command := range spawn.commands {
			Expect(command.Args).NotTo(ContainElement("fetch"))
		}
	})

	DescribeTable("catches up with the repository it was cloned from, whatever the checkout calls origin",
		func(ctx context.Context, names func() string) {
			v.Forge = elsewhereForge{catchUpForge: &catchUpForge{origin: origin}, named: names()}
			clone = filepath.Join(GinkgoT().TempDir(), "clone")
			Expect(v.Host.Clone(ctx, forge.GitAuth{}, origin, "", clone)).To(Succeed())
			Expect(v.Host.Switch(ctx, clone, "feature-x")).To(Succeed())
			runGit(clone, "remote", "set-url", "origin", host)
			commitOn(origin, "theirs.txt", "theirs")

			result, err := v.CatchUp(ctx, workspace.CatchUpRequest{Target: "main"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Merged).To(BeTrue())
			Expect(in("theirs.txt")).To(BeAnExistingFile())
		},
		Entry("when the forge names no repository", func() string { return "" }),
		Entry("when the forge's is another one", func() string { return filepath.Join(host, "other.git") }),
	)

	It("does not wait on a pipe the session left where a file should be", func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		Expect(os.Remove(in("README.md"))).To(Succeed())
		runGit(clone, "-c", "alias.pipe=!mkfifo README.md .git/COMMIT_EDITMSG .git/hooks/pipe", "pipe")
		status, err := v.Git().Status(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Files).To(HaveLen(1))
		Expect(status.Files[0].Path).To(Equal("README.md"))
		runGit(clone, "-c", "alias.pipe=!mkfifo .git/MERGE_MSG", "pipe")
		_, err = v.Git().Status(ctx)
		Expect(err).To(MatchError(workspace.ErrNotRegular))
	})

	// Git opens a work tree's .gitignore itself, while it lists the files a
	// verb copies, and an open of a pipe waits for a writer that never comes.
	Describe("a pipe the session left where an ignore file should be", func() {
		BeforeEach(func() {
			_ = os.Remove(in(".gitignore"))
			Expect(syscall.Mkfifo(in(".gitignore"), 0o600)).To(Succeed())
		})

		returns := func(call func() error) {
			GinkgoHelper()
			done := make(chan error, 1)
			go func() { done <- call() }()
			Eventually(done).WithTimeout(30 * time.Second).Should(Receive(HaveOccurred()))
		}

		It("holds a verb no longer than the session waits for it", func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			returns(func() error { _, err := v.Git().Status(ctx); return err })
		})

		It("holds catch-up, which nothing else bounds, only so long", func(ctx context.Context) {
			DeferCleanup(verbs.SetListLimit(2 * time.Second))
			returns(func() error {
				_, err := v.CatchUp(context.WithoutCancel(ctx), workspace.CatchUpRequest{Target: "main"})
				return err
			})
		})
	})
})

// once acts the first time git is spawned for a command with word in it.
func once(word string, act func()) func(args []string) {
	done := false
	return func(args []string) {
		if !done && contains(args, word) {
			done = true
			act()
		}
	}
}

func contains(args []string, word string) bool {
	for _, arg := range args {
		if arg == word {
			return true
		}
	}
	return false
}
