package workspace_test

import (
	"os"
	"path/filepath"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/workspace"
)

var _ = Describe("A tree a session can write to", Label("unit"), func() {
	var dir, host string

	BeforeEach(func() {
		dir, host = GinkgoT().TempDir(), GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(host, "file"), []byte("the host's"), 0o600)).To(Succeed())
		Expect(os.Mkdir(filepath.Join(dir, "sub"), 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "sub", "file"), []byte("the session's"), 0o600)).To(Succeed())
	})

	It("says a path leads out, by itself or through a link", func() {
		Expect(os.Symlink(host, filepath.Join(dir, "link"))).To(Succeed())
		for _, name := range []string{"../file", host, "link/file", "link/new", "link"} {
			_, _, err := workspace.TreeAt(dir, name)
			Expect(err).To(MatchError(workspace.ErrOutsideTree), name)
		}
	})

	It("follows a link that stays inside, its target absolute or not", func() {
		root, err := filepath.EvalSymlinks(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Symlink(filepath.Join(root, "sub"), filepath.Join(dir, "absolute"))).To(Succeed())
		Expect(os.Symlink("sub", filepath.Join(dir, "relative"))).To(Succeed())
		Expect(os.Symlink(filepath.Join(root, "sub", "file"), filepath.Join(dir, "sub", "named"))).To(Succeed())
		for _, name := range []string{"absolute/file", "relative/file", "sub/named", filepath.Join(root, "absolute", "file")} {
			tree, name, err := workspace.TreeAt(dir, name)
			Expect(err).NotTo(HaveOccurred(), name)
			Expect(tree.ReadFile(name)).To(Equal([]byte("the session's")), name)
			Expect(tree.ReadDir(filepath.Dir(name))).NotTo(BeEmpty(), name)
			Expect(tree.WriteFile(name, []byte("the session's"), 0o600)).To(Succeed(), name)
			_ = tree.Close()
		}
		tree, name, err := workspace.TreeAt(dir, "absolute/new/deeper")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = tree.Close() }()
		Expect(tree.MkdirAll(filepath.Dir(name), 0o700)).To(Succeed())
		Expect(tree.WriteFile(name, []byte("new"), 0o600)).To(Succeed())
		Expect(os.ReadFile(filepath.Join(dir, "sub", "new", "deeper"))).To(Equal([]byte("new")))
	})

	It("is not led out by a link put there after the path was looked at", func() {
		tree, name, err := workspace.TreeAt(dir, "sub/file")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = tree.Close() }()
		Expect(os.RemoveAll(filepath.Join(dir, "sub"))).To(Succeed())
		Expect(os.Symlink(host, filepath.Join(dir, "sub"))).To(Succeed())

		_, err = tree.ReadFile(name)
		Expect(err).To(HaveOccurred())
		_, err = tree.ReadDir("sub")
		Expect(err).To(HaveOccurred())
		Expect(tree.WriteFile(name, []byte("overwritten"), 0o600)).NotTo(Succeed())
		Expect(os.ReadFile(filepath.Join(host, "file"))).To(Equal([]byte("the host's")))
	})

	It("does not wait on a pipe", func() {
		Expect(syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600)).To(Succeed())
		done := make(chan error, 2)
		go func() {
			_, err := workspace.ReadIn(dir, "pipe")
			done <- err
			tree, name, _ := workspace.TreeAt(dir, "pipe")
			done <- tree.WriteFile(name, nil, 0o600)
		}()
		Eventually(done, 5*time.Second).Should(Receive(MatchError(workspace.ErrNotRegular)))
		Eventually(done, 5*time.Second).Should(Receive(HaveOccurred()))
	})
})
