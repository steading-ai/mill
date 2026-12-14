package mill_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/steading-ai/mill/internal/testsupport"
)

// What `make release` builds (Makefile, .goreleaser.yaml), in a copy of the
// tree made into a commit of its own, built twice. docs/adrs/019-releases.md
// says what a release carries and why each archive holds a sidecar.
var _ = Describe("The release build", Label("unit", "slow"), Ordered, func() {
	// The platforms a release builds, and the SDK package each one's
	// sidecar must carry.
	native := map[string]string{
		"linux_amd64":  "linux-x64",
		"linux_arm64":  "linux-arm64",
		"darwin_amd64": "darwin-x64",
		"darwin_arm64": "darwin-arm64",
	}
	rpmArch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}

	var (
		dir, version string
		first        map[string][]byte // file name → contents, of the first build
	)

	run := func(timeout time.Duration, name string, args ...string) string {
		GinkgoHelper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Env = append(testsupport.ScratchEnv(),
			"GIT_AUTHOR_NAME=mill", "GIT_AUTHOR_EMAIL=mill@example.invalid",
			"GIT_COMMITTER_NAME=mill", "GIT_COMMITTER_EMAIL=mill@example.invalid",
			"GIT_AUTHOR_DATE=2026-12-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-12-01T00:00:00Z")
		out := runOut(cmd, timeout)
		return strings.TrimSpace(out)
	}

	release := func() map[string][]byte {
		GinkgoHelper()
		run(20*time.Minute, "make", "release")
		entries, err := os.ReadDir(filepath.Join(dir, "dist", "release"))
		Expect(err).NotTo(HaveOccurred())
		files := map[string][]byte{}
		for _, entry := range entries {
			body, err := os.ReadFile(filepath.Join(dir, "dist", "release", entry.Name()))
			Expect(err).NotTo(HaveOccurred())
			files[entry.Name()] = body
		}
		return files
	}

	archive := func(platform string) string {
		return filepath.Join(dir, "dist", "release", "mill_"+version+"_"+platform+".tar.gz")
	}

	BeforeAll(func() {
		dir = checkout()
		By("given a copy of the tree committed as one commit")
		run(time.Minute, "git", "init", "-q")
		run(time.Minute, "git", "add", "-A")
		run(time.Minute, "git", "commit", "-q", "-m", "the tree as it stands")
		version = run(time.Minute, "make", "--no-print-directory", "version")

		By("when make release runs")
		first = release()
	})

	It("writes an archive and an SBOM for every platform, an rpm for each linux architecture, and the sums of them all", func() {
		var want []string
		for platform := range native {
			want = append(want, "mill_"+version+"_"+platform+".tar.gz", "mill_"+version+"_"+platform+".cdx.json")
		}
		for _, arch := range rpmArch {
			want = append(want, "mill-"+version+"-1."+arch+".rpm")
		}
		var got []string
		for name := range first {
			got = append(got, name)
		}
		Expect(got).To(ConsistOf(append(want, "SHA256SUMS")))

		sums := string(first["SHA256SUMS"])
		for _, name := range want {
			Expect(sums).To(MatchRegexp(`(?m)^[0-9a-f]{64}  `+regexp.QuoteMeta(name)+`$`), "SHA256SUMS covers %s", name)
		}
		cmd := exec.Command("sha256sum", "--check", "--strict", "SHA256SUMS")
		cmd.Dir = filepath.Join(dir, "dist", "release")
		runOut(cmd, time.Minute)
	})

	It("carries the binary, the sidecar for its own platform alone, the workflows and the rate table in every archive", func() {
		for platform, sdk := range native {
			files := strings.Split(run(time.Minute, "tar", "-tzf", archive(platform)), "\n")
			Expect(files).To(ContainElements(
				"mill",
				"sidecar/package.json",
				"sidecar/dist/main.js",
				"sidecar/node_modules/@anthropic-ai/claude-agent-sdk/package.json",
				"sidecar/node_modules/@anthropic-ai/claude-agent-sdk-"+sdk+"/claude",
				"workflows/quick-fix/workflow.yaml",
				"workflows/quick-fix/scripts/clean-tree",
				"rates.yaml",
				"README.md",
				"LICENSE.md",
			), platform)
			for _, file := range files {
				Expect(file).NotTo(ContainSubstring("-musl/"), "%s carries no musl variant", platform)
				if strings.Contains(file, "claude-agent-sdk-") {
					Expect(file).To(ContainSubstring("claude-agent-sdk-"+sdk+"/"), "%s carries no other platform's SDK", platform)
				}
				Expect(file).NotTo(MatchRegexp(`pnpm-(lock|workspace)\.yaml$|\.modules\.yaml$|\.pnpm-workspace-state|/\.pnpm/`),
					"%s carries none of pnpm's records", platform)
			}
		}
	})

	It("catalogues each archive's Go modules and its sidecar's npm packages, its own platform's alone", func() {
		for platform, sdk := range native {
			body, err := os.ReadFile(filepath.Join(dir, "dist", "release", "mill_"+version+"_"+platform+".cdx.json"))
			Expect(err).NotTo(HaveOccurred())
			var sbom struct {
				Components []struct {
					Name string `json:"name"`
					Purl string `json:"purl"`
				} `json:"components"`
			}
			Expect(json.Unmarshal(body, &sbom)).To(Succeed(), platform)

			var npm, golang []string
			for _, component := range sbom.Components {
				switch {
				case strings.HasPrefix(component.Purl, "pkg:npm/"):
					npm = append(npm, component.Name)
				case strings.HasPrefix(component.Purl, "pkg:golang/"):
					golang = append(golang, component.Name)
				}
			}
			Expect(golang).To(ContainElement("github.com/steading-ai/skift"), platform)
			Expect(npm).To(ContainElements("@anthropic-ai/claude-agent-sdk", "@anthropic-ai/claude-agent-sdk-"+sdk), platform)
			for _, name := range npm {
				if strings.HasPrefix(name, "@anthropic-ai/claude-agent-sdk-") {
					Expect(name).To(Equal("@anthropic-ai/claude-agent-sdk-"+sdk), platform)
				}
			}
		}
	})

	It("wraps each rpm around the binary and sidecar of the matching linux archive", func() {
		for goarch, arch := range rpmArch {
			rpm := filepath.Join(dir, "dist", "release", "mill-"+version+"-1."+arch+".rpm")
			for archived, packaged := range map[string]string{
				"mill":                 "/usr/bin/mill",
				"sidecar/dist/main.js": "/usr/lib/mill/sidecar/dist/main.js",
			} {
				fromArchive := runBytes(exec.Command("tar", "-xzOf", archive("linux_"+goarch), archived))
				fromRPM := runBytes(exec.Command("bsdtar", "-xOf", rpm, packaged))
				Expect(bytes.Equal(fromArchive, fromRPM)).To(BeTrue(), "%s's %s is the linux_%s archive's %s", arch, packaged, goarch, archived)
			}
		}
	})

	It("stamps the version make version prints into the binary", func() {
		platform := runtime.GOOS + "_" + runtime.GOARCH
		if _, ok := native[platform]; !ok {
			Skip("no release binary runs on " + platform)
		}
		unpacked := GinkgoT().TempDir()
		runBytes(exec.Command("tar", "-xzf", archive(platform), "-C", unpacked, "mill"))
		Expect(string(runBytes(exec.Command(filepath.Join(unpacked, "mill"), "version")))).To(ContainSubstring(version))
	})

	It("builds the same archives and rpms from the same commit", func() {
		By("when make release runs a second time")
		second := release()
		for name, body := range first {
			if strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".rpm") {
				Expect(bytes.Equal(body, second[name])).To(BeTrue(), "%s differs between two builds of one commit", name)
			}
		}
	})
})

// runOut runs cmd to completion within timeout and returns its stdout,
// failing the spec on a non-zero exit.
func runOut(cmd *exec.Cmd, timeout time.Duration) string {
	GinkgoHelper()
	var stdout bytes.Buffer
	session, err := gexec.Start(cmd, &stdout, GinkgoWriter)
	Expect(err).NotTo(HaveOccurred())
	Expect(session.Wait(timeout)).To(gexec.Exit(0), "%s", strings.Join(cmd.Args, " "))
	return stdout.String()
}

func runBytes(cmd *exec.Cmd) []byte {
	GinkgoHelper()
	out, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred(), "%s", strings.Join(cmd.Args, " "))
	return out
}
