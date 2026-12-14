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
	"gopkg.in/yaml.v3"

	"github.com/steading-ai/mill/internal/testsupport"
)

// contrib/docker-compose.yaml and the env template beside it, read as
// data: what the stack runs, what it reads from the env file, and where
// its credentials come from.
var _ = Describe("The compose file", Label("unit"), func() {
	const (
		composePath = "contrib/docker-compose.yaml"
		envPath     = "contrib/mill.env.example"
	)

	var (
		text     string
		doc      map[string]any
		services map[string]any
	)

	BeforeEach(func() {
		body, err := os.ReadFile(composePath)
		Expect(err).NotTo(HaveOccurred())
		text = string(body)
		Expect(yaml.Unmarshal(body, &doc)).To(Succeed())
		services = doc["services"].(map[string]any)
	})

	service := func(name string) map[string]any {
		GinkgoHelper()
		Expect(services).To(HaveKey(name))
		return services[name].(map[string]any)
	}

	It("runs mill, the skift it works from, and a PostgreSQL for each", func() {
		Expect(services).To(HaveLen(4))
		for _, name := range []string{"mill", "mill-postgres", "skift", "skift-postgres"} {
			Expect(services).To(HaveKey(name))
		}
	})

	It("pins every image but mill's by digest, and reads mill's from the env file", func() {
		for name, raw := range services {
			image := raw.(map[string]any)["image"].(string)
			if name == "mill" {
				Expect(image).To(HavePrefix("${MILL_IMAGE:?"))
				continue
			}
			Expect(image).To(MatchRegexp(`^\S+:\S+@sha256:[0-9a-f]{64}$`), name)
		}
	})

	It("names in the template every variable it reads, and no value in the template is a secret", func() {
		body, err := os.ReadFile(envPath)
		Expect(err).NotTo(HaveOccurred())
		template := map[string]string{}
		for _, line := range strings.Split(string(body), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			name, value, ok := strings.Cut(line, "=")
			Expect(ok).To(BeTrue(), line)
			template[name] = value
		}

		read := map[string]bool{}
		for _, m := range regexp.MustCompile(`\$\{([A-Z_]+)`).FindAllStringSubmatch(text, -1) {
			read[m[1]] = true
		}
		for _, secret := range doc["secrets"].(map[string]any) {
			read[secret.(map[string]any)["environment"].(string)] = true
		}
		for name := range read {
			Expect(template).To(HaveKey(name))
		}
		for name, value := range template {
			Expect(read).To(HaveKey(name), "the template sets %s, which nothing reads", name)
			if name != "MILL_FORGE" {
				Expect(value).To(BeEmpty(), name)
			}
		}
	})

	It("hands mill its credentials as files only its uid can read, never as its environment", func() {
		mill := service("mill")
		for _, raw := range mill["secrets"].([]any) {
			secret := raw.(map[string]any)
			Expect(secret["uid"]).To(Equal("65532"))
			Expect(secret["gid"]).To(Equal("65532"))
			Expect(secret["mode"]).To(Equal(0o400))
			Expect(secret["target"]).To(HavePrefix("/run/mill-secrets/"))
		}
		environment := mill["environment"].(map[string]any)
		Expect(environment).To(HaveKeyWithValue("CREDENTIALS_DIRECTORY", "/run/mill-secrets"))
		Expect(environment).NotTo(HaveKey("MILL_FORGE_TOKEN"))
		Expect(environment).NotTo(HaveKey("CLAUDE_CODE_OAUTH_TOKEN"))
		for _, secret := range doc["secrets"].(map[string]any) {
			Expect(secret).NotTo(HaveKey("file"))
		}
	})

	It("gives every mill command in the container the service's settings, skift's socket among them", func() {
		mill := service("mill")
		Expect(mill["command"]).To(Equal([]any{"mill", "serve", "--work"}))
		Expect(mill["configs"]).To(ContainElement(HaveKeyWithValue("target", "/etc/mill/config.yaml")))

		content := doc["configs"].(map[string]any)["mill-config"].(map[string]any)["content"].(string)
		// Compose interpolates before the content is YAML.
		content = regexp.MustCompile(`\$\{[^}]*\}`).ReplaceAllString(content, "interpolated")
		var config map[string]any
		Expect(yaml.Unmarshal([]byte(content), &config)).To(Succeed())
		Expect(config).To(HaveKeyWithValue("skift-socket", "/run/skift/skift.sock"))
		Expect(config).To(HaveKeyWithValue("env_mode", "strict"))
		Expect(config).To(HaveKeyWithValue("gateway", true))
		Expect(config).To(HaveKeyWithValue("model-credential-file", "/run/mill-secrets/claude-oauth"))

		Expect(service("skift")["volumes"]).To(ContainElement("skift-run:/run/skift"))
		Expect(mill["volumes"]).To(ContainElement("skift-run:/run/skift"))
	})
})

// `make dist/release/docker-compose.yaml` renders the copy a release
// attaches: the repository's file with mill's image pinned.
var _ = Describe("The compose file a release carries", Label("unit"), func() {
	var dir string

	BeforeEach(func() {
		dir = GinkgoT().TempDir()
		for _, path := range []string{"Makefile", "contrib/docker-compose.yaml"} {
			body, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.MkdirAll(filepath.Join(dir, filepath.Dir(path)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, path), body, 0o644)).To(Succeed())
		}
	})

	render := func(image string) *gexec.Session {
		GinkgoHelper()
		cmd := exec.Command("make", "-s", "dist/release/docker-compose.yaml", "IMAGE="+image, "VERSION=0.0.0")
		cmd.Dir = dir
		cmd.Env = testsupport.ScratchEnv()
		session, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		return session.Wait(time.Minute)
	}

	It("pins mill's image line to the released digest and changes nothing else", func() {
		image := "ghcr.io/steading-ai/mill:0.2.0@sha256:" + strings.Repeat("ab", 32)
		Expect(render(image)).To(gexec.Exit(0))

		source, err := os.ReadFile(filepath.Join(dir, "contrib/docker-compose.yaml"))
		Expect(err).NotTo(HaveOccurred())
		rendered, err := os.ReadFile(filepath.Join(dir, "dist/release/docker-compose.yaml"))
		Expect(err).NotTo(HaveOccurred())

		before := strings.Split(string(source), "\n")
		after := strings.Split(string(rendered), "\n")
		Expect(after).To(HaveLen(len(before)))
		var changed []string
		for i := range before {
			if before[i] != after[i] {
				changed = append(changed, strings.TrimSpace(after[i]))
			}
		}
		Expect(changed).To(Equal([]string{"image: " + image}))
	})

	It("refuses an image that is not a released version pinned by digest", func() {
		for _, image := range []string{"", "ghcr.io/steading-ai/mill:main", "ghcr.io/steading-ai/mill:0.2.0"} {
			session := render(image)
			Expect(session).To(gexec.Exit(2), image)
			Expect(filepath.Join(dir, "dist/release/docker-compose.yaml")).NotTo(BeAnExistingFile())
		}
	})
})
