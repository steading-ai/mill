package mill_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
	"gopkg.in/yaml.v3"

	"github.com/steading-ai/mill/internal/testsupport"
)

// The release image's workflow (.github/workflows/release-image.yml),
// read as data: what it pushes, and what it may do.
var _ = Describe("The release image workflow", Label("unit"), func() {
	const path = ".github/workflows/release-image.yml"

	var (
		text string
		doc  map[string]any
		job  map[string]any
	)

	BeforeEach(func() {
		body, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		text = string(body)
		Expect(yaml.Unmarshal(body, &doc)).To(Succeed())
		job = doc["jobs"].(map[string]any)["image"].(map[string]any)
	})

	It("is only ever called by another workflow, and grants nothing by default", func() {
		on := doc["on"].(map[string]any)
		Expect(on).To(HaveLen(1))
		Expect(on).To(HaveKey("workflow_call"))
		Expect(doc["permissions"]).To(Equal(map[string]any{}))
	})

	It("holds the least it needs to push and attest", func() {
		Expect(job["permissions"]).To(Equal(map[string]any{
			"contents":     "read",
			"packages":     "write",
			"id-token":     "write",
			"attestations": "write",
		}))
	})

	It("builds from the release's own linux archives, and pushes by digest with no tag", func() {
		Expect(text).To(ContainSubstring("make release-image-tree-amd64 release-image-tree-arm64"))
		Expect(text).To(ContainSubstring("push-by-digest=true"))
		Expect(text).NotTo(MatchRegexp(`(?m)^\s+tags:`))
		Expect(text).To(ContainSubstring("digest: ${{ steps.push.outputs.digest }}"))
	})

	It("refuses an image that does not report the version being released", func() {
		Expect(text).To(ContainSubstring(`docker run --rm "$IMAGE@$DIGEST" mill version`))
	})

	It("attests the image's provenance and its SBOM in the registry", func() {
		Expect(strings.Count(text, "uses: actions/attest@")).To(Equal(2))
		Expect(text).To(ContainSubstring("sbom-path: image.cdx.json"))
		Expect(strings.Count(text, "push-to-registry: true")).To(Equal(2))
	})

	It("keeps buildkit on the image pinned for CVE-2026-111943", func() {
		Expect(text).To(MatchRegexp(`driver-opts: image=moby/buildkit:\S+@sha256:[0-9a-f]{64}`))
	})
})

// `make image-tags` decides which tags a release moves, from the v* tags
// in the repository (Makefile). It runs here in a repository of its own
// whose tags the spec chooses.
var _ = Describe("The image tags a release sets", Label("unit"), func() {
	var dir string

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		body, err := os.ReadFile("Makefile")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(dir, "Makefile"), body, 0o644)).To(Succeed())
		for _, args := range [][]string{
			{"init", "-q"},
			{"add", "Makefile"},
			{"commit", "-q", "-m", "a commit"},
			{"tag", "v0.1.0"},
			{"tag", "v0.3.0"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(testsupport.ScratchEnv(),
				"GIT_AUTHOR_NAME=mill", "GIT_AUTHOR_EMAIL=mill@example.invalid",
				"GIT_COMMITTER_NAME=mill", "GIT_COMMITTER_EMAIL=mill@example.invalid")
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
	})

	tags := func(version string) (*gexec.Session, string) {
		GinkgoHelper()
		cmd := exec.Command("make", "-s", "image-tags", "VERSION="+version)
		cmd.Dir = dir
		cmd.Env = testsupport.ScratchEnv()
		session, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		session.Wait(time.Minute)
		return session, strings.TrimSpace(string(session.Out.Contents()))
	}

	It("moves edge to the newest release", func() {
		session, out := tags("0.3.1")
		Expect(session).To(gexec.Exit(0))
		Expect(strings.Fields(out)).To(Equal([]string{"0.3.1", "edge"}))
	})

	It("never moves edge back to a release older than one already tagged", func() {
		session, out := tags("0.2.0")
		Expect(session).To(gexec.Exit(0))
		Expect(strings.Fields(out)).To(Equal([]string{"0.2.0"}))
	})

	It("tags nothing for a version that is not a plain X.Y.Z", func() {
		for _, version := range []string{"0.4.0-rc.1", "0.4.0+dev.1.abc1234", "0.4"} {
			session, out := tags(version)
			Expect(session).To(gexec.Exit(2), version)
			Expect(out).To(BeEmpty(), version)
		}
	})
})
