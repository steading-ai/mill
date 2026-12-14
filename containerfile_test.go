package mill_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/steading-ai/mill/internal/testsupport"
)

// The image packaging/Containerfile describes runs a worker: the binary,
// the sidecar and the workflows on a base with node and git, as uid 65532
// (docs/adrs/019-releases.md). Each spec below inspects one built image,
// from inside where a shell answers best and from outside where the paths
// a consumer copies are what matter.
var _ = Describe("The container image", Label("unit", "slow"), Ordered, func() {
	var (
		dir string
		tag string
	)

	// output runs cmd to completion within timeout, requires it to succeed,
	// and returns its trimmed stdout — the one place every podman/make
	// invocation below asserts success, instead of each repeating the same
	// gexec.Start/Wait/Exit(0) triple.
	output := func(cmd *exec.Cmd, timeout time.Duration) string {
		GinkgoHelper()
		session, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		Expect(session.Wait(timeout)).To(gexec.Exit(0))
		return strings.TrimSpace(string(session.Out.Contents()))
	}

	BeforeAll(func() {
		dir = checkout()
		tag = "mill-ci-test-" + strings.ToLower(filepath.Base(dir))

		By("when make image-tree-amd64 runs")
		Expect(makeTarget(dir, "image-tree-amd64")).To(gexec.Exit(0))

		By("and podman builds packaging/Containerfile from that tree")
		cmd := exec.Command("podman", "build",
			"--platform", "linux/amd64",
			"--file", "packaging/Containerfile",
			"--build-arg", "REVISION=test",
			"--tag", tag,
			".")
		cmd.Dir = dir
		cmd.Env = testsupport.ScratchEnv()
		output(cmd, 3*time.Minute)
	})

	AfterAll(func() {
		output(exec.Command("podman", "rmi", "--force", tag), 30*time.Second)
	})

	It("reports the version the checkout was staged from", func() {
		got := output(exec.Command("podman", "run", "--rm", tag, "mill", "version"), 30*time.Second)

		// The same source of truth Makefile:1-20 stamps a local build with,
		// so the image's own report is checked against it rather than
		// against a hardcoded string.
		versionCmd := exec.Command("make", "-s", "version")
		versionCmd.Dir = dir
		versionCmd.Env = testsupport.ScratchEnv()
		want := "mill version " + output(versionCmd, 30*time.Second)

		Expect(got).To(Equal(want))
	})

	It("carries the binary, the sidecar bundle and the workflows at the paths a consumer's mill is told to find them", func() {
		container := output(exec.Command("podman", "create", tag), 30*time.Second)
		DeferCleanup(func() {
			output(exec.Command("podman", "rm", "--force", container), 30*time.Second)
		})

		By("then podman export lists the flattened filesystem, as a consumer copying files out sees it")
		listing := output(exec.Command("sh", "-euc", `podman export "$0" | tar -tf -`, container), 30*time.Second)
		files := strings.Split(listing, "\n")
		Expect(files).To(ContainElement("usr/local/bin/mill"))
		Expect(files).To(ContainElement("usr/local/libexec/mill/sidecar/dist/main.js"))
		Expect(files).To(ContainElement("usr/local/share/mill/workflows/feature/workflow.yaml"))
	})

	It("runs a worker's tools as uid 65532, with the node mise.toml pins and the installed sidecar named for every session", func() {
		pins, err := os.ReadFile("mise.toml")
		Expect(err).NotTo(HaveOccurred())
		node := regexp.MustCompile(`(?m)^node = "([^"]+)"$`).FindSubmatch(pins)
		Expect(node).NotTo(BeNil(), "mise.toml pins node")

		got := output(exec.Command("podman", "run", "--rm", tag, "sh", "-euc",
			`id -u; node --version; git --version >/dev/null && echo git; test -f "$MILL_SIDECAR" && echo "$MILL_SIDECAR"`), 30*time.Second)
		Expect(strings.Split(got, "\n")).To(Equal([]string{
			"65532",
			"v" + string(node[1]),
			"git",
			"/usr/local/libexec/mill/sidecar/dist/main.js",
		}))
	})

	It("gives the worker's state and socket directories to its uid", func() {
		got := output(exec.Command("podman", "run", "--rm", tag, "stat", "-c", "%u %n", "/var/lib/mill", "/run/mill"), 30*time.Second)
		Expect(strings.Split(got, "\n")).To(Equal([]string{"65532 /var/lib/mill", "65532 /run/mill"}))
	})

	It("names its base by digest", func() {
		body, err := os.ReadFile("packaging/Containerfile")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(body)).To(MatchRegexp(`(?m)^FROM \S+:\S+@sha256:[0-9a-f]{64}$`))
	})
})
