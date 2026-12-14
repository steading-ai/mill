package mill_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
)

// actionsWorkflow is the part of a GitHub Actions workflow these specs
// reason about: what starts it, what each job may do, and what each step
// runs.
type actionsWorkflow struct {
	On          map[string]actionsTrigger `yaml:"on"`
	Permissions map[string]string         `yaml:"permissions"`
	Jobs        map[string]actionsJob     `yaml:"jobs"`

	// source is the file as written, for what the fields above leave out.
	source string
}

type actionsTrigger struct {
	Tags []string `yaml:"tags"`
}

type actionsJob struct {
	RunsOn      any               `yaml:"runs-on"`
	If          string            `yaml:"if"`
	Needs       stringOrList      `yaml:"needs"`
	Uses        string            `yaml:"uses"`
	Environment string            `yaml:"environment"`
	Permissions map[string]string `yaml:"permissions"`
	Timeout     int               `yaml:"timeout-minutes"`
	Container   struct {
		Image string `yaml:"image"`
	} `yaml:"container"`
	Strategy struct {
		Matrix struct {
			Include []map[string]string `yaml:"include"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []actionsStep `yaml:"steps"`
}

type actionsStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

// stringOrList reads a field GitHub lets be one name or a list of them.
type stringOrList []string

func (s *stringOrList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*s = []string{node.Value}
		return nil
	}
	var list []string
	if err := node.Decode(&list); err != nil {
		return err
	}
	*s = list
	return nil
}

func loadActionsWorkflow(name string) actionsWorkflow {
	GinkgoHelper()
	raw, err := os.ReadFile(filepath.Join(".github", "workflows", name))
	Expect(err).NotTo(HaveOccurred())
	var w actionsWorkflow
	Expect(yaml.Unmarshal(raw, &w)).To(Succeed(), name)
	w.source = string(raw)
	return w
}

func (w actionsWorkflow) triggers() []string {
	names := make([]string, 0, len(w.On))
	for name := range w.On {
		names = append(names, name)
	}
	return names
}

// scripts returns every step's run script, in no particular order.
func (w actionsWorkflow) scripts() []string {
	var scripts []string
	for _, job := range w.Jobs {
		for _, step := range job.Steps {
			if step.Run != "" {
				scripts = append(scripts, step.Run)
			}
		}
	}
	return scripts
}

// step returns the one step of a job whose name begins with prefix.
func (w actionsWorkflow) step(job, prefix string) actionsStep {
	GinkgoHelper()
	var found []actionsStep
	for _, step := range w.Jobs[job].Steps {
		if strings.HasPrefix(step.Name, prefix) {
			found = append(found, step)
		}
	}
	Expect(found).To(HaveLen(1), "%s has one step named %q…", job, prefix)
	return found[0]
}

// The platforms a release builds an archive for (docs/adrs/019-releases.md).
var archivePlatforms = []string{"linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"}

// .github/workflows/release.yml turns a tag into a published release. The
// order of its jobs and what each may write are the properties
// docs/adrs/019-releases.md holds mill to, so they are held here rather
// than left to review.
var _ = Describe("The release workflow", Label("unit"), func() {
	var w actionsWorkflow

	BeforeEach(func() {
		w = loadActionsWorkflow("release.yml")
	})

	It("is started by a pushed version tag and nothing else", func() {
		Expect(w.triggers()).To(ConsistOf("push"))
		Expect(w.On["push"].Tags).To(ConsistOf("v*"))
	})

	It("refuses a draft missing any platform's archive", func() {
		check := w.step("draft", "Every archive has its SBOM").Run
		Expect(check).To(ContainSubstring(fmt.Sprintf(`test "$archives" -eq %d`, len(archivePlatforms))))
	})

	// pkgs.stead.ing signs an rpm only once it has checked the rpm's
	// attestation, as the draft's check does here.
	It("attests the rpms, and refuses a draft without one for each architecture", func() {
		var attested []string
		for _, step := range w.Jobs["build"].Steps {
			if strings.HasPrefix(step.Uses, "actions/attest@") {
				subject, _ := step.With["subject-path"].(string)
				attested = append(attested, subject)
			}
		}
		Expect(attested).To(ContainElement("dist/release/*.rpm"))
		for _, platform := range archivePlatforms {
			Expect(attested).To(ContainElement(HaveSuffix("_"+platform+".tar.gz")), platform)
		}

		check := w.step("draft", "Each architecture has its rpm").Run
		Expect(check).To(ContainSubstring(`want="mill-$VERSION-1.aarch64.rpm mill-$VERSION-1.x86_64.rpm"`))
		Expect(check).To(ContainSubstring(`grep -q "  $rpm\$" SHA256SUMS`))
		Expect(check).To(ContainSubstring("--deny-self-hosted-runners"))
	})

	It("publishes nothing before it is signed", func() {
		Expect(w.Jobs["draft"].Needs).To(ContainElement("build"))
		Expect(w.Jobs["sign"].Needs).To(ContainElement("draft"))
		Expect(w.Jobs["publish"].Needs).To(ContainElement("sign"))
	})

	It("puts the compose file in the draft before it is signed", func() {
		Expect(w.Jobs["image"].Needs).To(ContainElement("build"))
		Expect(w.Jobs["compose"].Needs).To(ContainElement("image"))
		Expect(w.Jobs["draft"].Needs).To(ContainElements("image", "compose"))
	})

	It("tags the image only after the release is published, and verifies only after that", func() {
		Expect(w.Jobs["tag-image"].Needs).To(ContainElements("publish", "image"))
		Expect(w.Jobs["verify"].Needs).To(ContainElement("tag-image"))
	})

	It("moves no tag that promotion owns, and marks nothing a prerelease", func() {
		for _, script := range w.scripts() {
			Expect(script).NotTo(MatchRegexp(`\b(latest|stable)\b`))
			Expect(script).NotTo(ContainSubstring("--prerelease"))
		}
	})

	It("lets nothing wait on the notes or the dispatch", func() {
		Expect(w.Jobs["notes"].Needs).To(ContainElement("publish"))
		for name, job := range w.Jobs {
			Expect(job.Needs).NotTo(ContainElement("notes"), name)
			Expect(job.Needs).NotTo(ContainElement("dispatch"), name)
		}
	})

	It("confines write access to the jobs that need it", func() {
		Expect(w.Permissions).To(BeEmpty(), "top-level permissions are empty; each job states its own")

		var releaseWriters, packageWriters []string
		for name, job := range w.Jobs {
			Expect(job.Permissions).NotTo(BeNil(), "%s states its own permissions, even when that is none", name)
			if job.Permissions["contents"] == "write" {
				releaseWriters = append(releaseWriters, name)
			}
			if job.Permissions["packages"] == "write" {
				packageWriters = append(packageWriters, name)
			}
		}
		Expect(releaseWriters).To(ConsistOf("draft", "publish", "notes"))
		Expect(packageWriters).To(ConsistOf("image", "tag-image"))
	})

	// pkgs.stead.ing signs what it has verified, so the dispatch only says
	// "look now", and a repository without the App's credentials skips it.
	It("starts pkgs.stead.ing's publish once the release is published, holding nothing of this repository", func() {
		job := w.Jobs["dispatch"]
		Expect(job.Needs).To(ConsistOf("publish"))
		Expect(job.If).To(Equal("vars.PKGS_DISPATCH_CLIENT_ID != ''"))
		Expect(job.Permissions).NotTo(BeNil())
		Expect(job.Permissions).To(BeEmpty(), "the App's token does the work; the job needs no GITHUB_TOKEN permission")

		Expect(job.Steps).To(HaveLen(2))
		mint, start := job.Steps[0], job.Steps[1]
		Expect(mint.Uses).To(HavePrefix("actions/create-github-app-token@"))
		Expect(mint.With).To(HaveKeyWithValue("repositories", "pkgs.stead.ing"))
		Expect(mint.With).To(HaveKeyWithValue("permission-actions", "write"))
		Expect(start.Env).To(HaveKeyWithValue("GH_TOKEN", "${{ steps."+mint.ID+".outputs.token }}"))
		Expect(start.Run).To(Equal("gh workflow run publish.yml -R steading-ai/pkgs.stead.ing -f action=sync"))
	})

	It("lets the jobs that can write the release run nothing but gh", func() {
		for _, name := range []string{"draft", "publish"} {
			for _, step := range w.Jobs[name].Steps {
				if step.Uses != "" {
					Expect(step.Uses).To(HavePrefix("actions/download-artifact@"), name)
				}
			}
		}
	})

	It("passes nothing into a shell by interpolation", func() {
		for _, script := range w.scripts() {
			Expect(script).NotTo(ContainSubstring("${{"))
		}
	})

	It("builds from no cache another run could have written", func() {
		for name, job := range w.Jobs {
			for _, step := range job.Steps {
				Expect(step.Uses).NotTo(HavePrefix("actions/cache@"), name)
				if strings.HasPrefix(step.Uses, "jdx/mise-action@") {
					Expect(step.With).To(HaveKeyWithValue("cache", false), name)
				}
			}
		}
	})

	It("builds from the tree as tagged, and refuses a build that changed it", func() {
		build := w.step("build", "Build what the release uploads").Run
		Expect(strings.Count(build, `test -z "$(git status --porcelain)"`)).To(Equal(2))
		Expect(build).To(ContainSubstring(`make release VERSION="$VERSION"`))
	})

	It("declares mill's binary and every SBOM in the manifest it signs", func() {
		var with map[string]any
		for _, step := range w.Jobs["sign"].Steps {
			if strings.HasPrefix(step.Uses, "jdx/packslip@") {
				with = step.With
			}
		}
		Expect(with).To(HaveKeyWithValue("bin", "mill"))
		Expect(with).To(HaveKeyWithValue("upload", false), "the signing job cannot write the release")
		Expect(with).To(HaveKeyWithValue("attest", "link"), "the archives were attested where they were built")

		resources, _ := with["resources"].(string)
		declared := strings.Split(strings.TrimSpace(resources), "\n")
		for _, platform := range archivePlatforms {
			Expect(declared).To(ContainElement(SatisfyAll(
				HavePrefix("sbom/cyclonedx@"),
				HaveSuffix("_"+platform+".cdx.json"),
			)), platform)
		}
	})
})

var _ = Describe("The verify-release workflow", Label("unit"), func() {
	var w actionsWorkflow

	BeforeEach(func() {
		w = loadActionsWorkflow("verify-release.yml")
	})

	It("is called or dispatched with a tag, and started by nothing else", func() {
		Expect(w.triggers()).To(ConsistOf("workflow_call", "workflow_dispatch"))
	})

	It("holds no write permission", func() {
		Expect(w.Permissions).To(BeEmpty())
		for name, job := range w.Jobs {
			for scope, level := range job.Permissions {
				Expect(level).NotTo(Equal("write"), "%s: %s", name, scope)
			}
		}
	})

	It("passes nothing into a shell by interpolation", func() {
		for _, script := range w.scripts() {
			Expect(script).NotTo(ContainSubstring("${{"))
		}
	})

	It("pins the signer and the tag on every attestation check", func() {
		joined := strings.ReplaceAll(w.source, "\\\n", " ")
		checks := regexp.MustCompile(`gh attestation verify [^\n]*`).FindAllString(joined, -1)
		Expect(checks).NotTo(BeEmpty())
		for _, check := range checks {
			Expect(check).To(MatchRegexp(`--signer-workflow "\$(IMAGE_)?SIGNER"`), check)
			Expect(check).To(ContainSubstring(`--source-ref "refs/tags/$TAG"`), check)
		}
	})

	It("installs the x86_64 rpm on a Fedora pinned by digest", func() {
		job := w.Jobs["rpm"]
		Expect(job.Container.Image).To(MatchRegexp(`^registry\.fedoraproject\.org/fedora:\d+@sha256:[0-9a-f]{64}$`))
		Expect(w.step("rpm", "Install it with dnf").Run).To(ContainSubstring("dnf -y install"))
	})

	// docs/adrs/019-releases.md, decision 5: only Linux is verified.
	It("installs with mise on each Linux architecture, and claims no macOS", func() {
		var platforms []string
		for _, leg := range w.Jobs["install"].Strategy.Matrix.Include {
			platforms = append(platforms, leg["platform"])
			Expect(leg["runner"]).NotTo(ContainSubstring("macos"))
		}
		Expect(platforms).To(ConsistOf("linux_amd64", "linux_arm64"))
	})
})

var _ = Describe("The release-notes workflow", Label("unit"), func() {
	It("exchanges the job's identity for a model token, and holds no model key", func() {
		w := loadActionsWorkflow("release-notes.yml")
		job := w.Jobs["notes"]
		Expect(job.Environment).To(Equal("release"))
		Expect(job.Permissions).To(HaveKeyWithValue("id-token", "write"))
		for _, use := range regexp.MustCompile(`secrets\.(\w+)`).FindAllStringSubmatch(w.source, -1) {
			Expect(use[1]).To(Equal("GITHUB_TOKEN"))
		}
	})
})

// The workflows whose output is published run on GitHub's own runners:
// their builds read no cache another run could have written, and
// pkgs.stead.ing refuses an rpm attested on any other kind. check.yml is
// the one that publishes nothing and runs elsewhere.
var _ = Describe("The workflows that publish", Label("unit"), func() {
	for _, name := range []string{"release.yml", "release-image.yml", "verify-release.yml", "release-notes.yml", "publish.yml"} {
		It("run "+name+" on GitHub-hosted runners, each job with a timeout", func() {
			for job, definition := range loadActionsWorkflow(name).Jobs {
				if definition.Uses != "" {
					continue
				}
				Expect(fmt.Sprint(definition.RunsOn)).NotTo(ContainSubstring("blacksmith"), job)
				Expect(definition.Timeout).To(BeNumerically(">", 0), job)
			}
		})
	}
})
