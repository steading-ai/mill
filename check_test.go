package mill_test

import (
	"os"
	"regexp"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
)

// The check workflow (.github/workflows/check.yml) is the gate a pull
// request and main pass. Like the publish workflow's specs, these read it
// as data: what they hold is its shape, which decides whether a green check
// means anything.
var _ = Describe("The check workflow", Label("unit"), func() {
	const path = ".github/workflows/check.yml"

	var (
		text string
		doc  map[string]any
		jobs map[string]any
	)

	BeforeEach(func() {
		body, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		text = string(body)
		Expect(yaml.Unmarshal(body, &doc)).To(Succeed())
		var ok bool
		jobs, ok = doc["jobs"].(map[string]any)
		Expect(ok).To(BeTrue(), "the workflow has jobs")
	})

	It("runs on every pull request and on push to main", func() {
		on, ok := doc["on"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(on).To(HaveKey("pull_request"))
		push, ok := on["push"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(push["branches"]).To(ConsistOf("main"))
	})

	It("reads the repository and nothing else, and names no secret", func() {
		Expect(doc["permissions"]).To(Equal(map[string]any{"contents": "read"}))
		Expect(regexp.MustCompile(`secrets\.`).FindAllString(text, -1)).To(BeEmpty())
	})

	It("cancels a superseded run of the same pull request or branch", func() {
		concurrency, ok := doc["concurrency"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(concurrency["cancel-in-progress"]).To(BeTrue())
	})

	It("bounds every job and leaves no credential in any checkout", func() {
		for name, raw := range jobs {
			job, ok := raw.(map[string]any)
			Expect(ok).To(BeTrue(), name)
			Expect(job).To(HaveKey("timeout-minutes"), name)

			steps, ok := job["steps"].([]any)
			Expect(ok).To(BeTrue(), name)
			for _, raw := range steps {
				step, _ := raw.(map[string]any)
				uses, _ := step["uses"].(string)
				if regexp.MustCompile(`/checkout@`).MatchString(uses) {
					with, _ := step["with"].(map[string]any)
					Expect(with["persist-credentials"]).To(BeFalse(), "%s: %s", name, uses)
				}
			}
		}
	})

	It("runs the commit gate and every spec, and fails a spec whose fixture cannot start", func() {
		Expect(text).To(MatchRegexp(`(?m)^\s+- run: make lint$`))
		Expect(text).To(MatchRegexp(`(?m)^\s+run: (env -u DBUS_SESSION_BUS_ADDRESS -u XDG_RUNTIME_DIR )?make test$`))
		env, ok := doc["env"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(env).To(HaveKeyWithValue("MILL_REQUIRE_FIXTURES", "1"))
	})

	It("builds the skift go.mod pins for the run loop's specs", func() {
		Expect(text).To(ContainSubstring("go list -m -f '{{.Version}}' github.com/steading-ai/skift"))
		Expect(text).To(ContainSubstring("MILL_SKIFT_REPO:"))
	})

	It("reports the contract without gating on it", func() {
		var report map[string]any
		for _, raw := range jobs["check"].(map[string]any)["steps"].([]any) {
			step, _ := raw.(map[string]any)
			if run, _ := step["run"].(string); regexp.MustCompile(`make lint-contract`).MatchString(run) {
				report = step
			}
		}
		Expect(report).NotTo(BeNil(), "a step runs make lint-contract")
		Expect(report["continue-on-error"]).To(BeTrue())
	})
})
