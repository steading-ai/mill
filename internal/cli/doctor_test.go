package cli_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/cli"
	"github.com/steading-ai/mill/internal/testsupport"
	"github.com/steading-ai/mill/internal/workflow"
)

var _ = Describe("mill doctor", Label(testsupport.DBLabel), func() {
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
	})

	// probe is one line of doctor's report: the verdict, the probe, and the
	// reason.
	probe := func(output, name string) (verdict, reason string) {
		for _, line := range lines(output) {
			fields := strings.Fields(line)
			if len(fields) > 2 && fields[1] == name {
				return fields[0], strings.Join(fields[2:], " ")
			}
		}
		return "", ""
	}

	// linesFor is every line reported under name — workflows and mcp can
	// report more than one.
	linesFor := func(output, name string) []string {
		var reported []string
		for _, line := range lines(output) {
			if fields := strings.Fields(line); len(fields) > 1 && fields[1] == name {
				reported = append(reported, line)
			}
		}
		return reported
	}

	It("reports every probe as pass or fail with one line of reason", func() {
		m := serving(ctx)

		out, err := runCLI(ctx, m.socket, "doctor",
			// Nothing else on this host is configured, so every probe but
			// the two the service answers fails — and says why, which is
			// what the report is for.
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
			"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
			"--project", "")
		Expect(err).To(HaveOccurred(), "a failed probe is a non-zero exit")

		// The table is every line but the refusal cli.Run adds after it.
		var reported []string
		for _, line := range lines(out) {
			if fields := strings.Fields(line); fields[0] == "pass" || fields[0] == "fail" || fields[0] == "warn" {
				reported = append(reported, fields[1])
			}
		}
		Expect(reported).To(Equal(cli.ProbeNames), "the probes reported are ProbeNames, in order")
		for _, name := range cli.ProbeNames {
			verdict, reason := probe(out, name)
			Expect(verdict).To(BeElementOf("pass", "fail"), "probe %s: %s", name, out)
			Expect(reason).NotTo(BeEmpty(), "probe %s carries no reason", name)
		}

		socket, reason := probe(out, "socket")
		Expect(socket).To(Equal("pass"))
		Expect(reason).To(ContainSubstring(m.socket))

		schema, reason := probe(out, "schema")
		Expect(schema).To(Equal("pass"))
		Expect(reason).To(ContainSubstring("current"))

		skift, reason := probe(out, "skift")
		Expect(skift).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("no project to probe"))

		sidecar, reason := probe(out, "sidecar")
		Expect(sidecar).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("no-sidecar.js"))
		// The mode is on the line whether the probe passed or not: a
		// sidecar that starts under one mode and not the other is the
		// difference this probe exists to surface.
		Expect(reason).To(ContainSubstring("environment mode inherit"))

		signing, reason := probe(out, "signing")
		Expect(signing).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("no signing key"))

		forge, reason := probe(out, "forge")
		Expect(forge).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("no project to read the repository from"))
	})

	It("prints what the worker claims from, reading the same configuration a worker would", func() {
		m := serving(ctx)

		By("with no configuration file, the worker claims from every project")
		out, _ := runCLI(ctx, m.socket, "doctor",
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
			"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
			"--project", "")
		Expect(lines(out)[0]).To(Equal("claims from: every project"))

		By("with project: [mill] configured, the worker claims only from mill")
		config := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(config, []byte("project: [mill]\n"), 0o600)).To(Succeed())
		out, _ = runCLI(ctx, m.socket, "doctor",
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
			"--config", config,
			"--project", "")
		Expect(lines(out)[0]).To(Equal("claims from: mill"))
	})

	It("when a worker shares this process, its own claim is what's printed, not a client's local --config", func(ctx SpecContext) {
		g := skiftNodeWith(ctx, "https://forge.test/mill/mill.git")
		databaseURL := pg.Database(ctx).Config().ConnString()
		socket := filepath.Join(GinkgoT().TempDir(), "mill.sock")
		workerConfig := filepath.Join(GinkgoT().TempDir(), "empty.yaml")
		Expect(os.WriteFile(workerConfig, []byte("{}\n"), 0o600)).To(Succeed())

		var stdout, stderr bytes.Buffer
		root := cli.NewRootCommand(&stdout, &stderr)
		root.SetArgs([]string{
			"serve", "--work",
			"--socket", socket,
			"--database-url", databaseURL,
			"--config", workerConfig,
			"--project", skiftProject,
			"--label", "worker-only-label",
			"--skift-socket", g.service.Socket,
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
			"--log-dir", filepath.Join(GinkgoT().TempDir(), "logs"),
		})

		serveCtx, stop := context.WithCancel(ctx)
		served := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			served <- root.ExecuteContext(serveCtx)
		}()
		DeferCleanup(func() {
			stop()
			Eventually(served, time.Minute).Should(Receive(BeNil()), stderr.String())
		})
		Eventually(func() error {
			_, err := os.Stat(socket)
			return err
		}, time.Minute, 50*time.Millisecond).Should(Succeed(), stderr.String())

		// A client dials the same socket with a --config naming a project
		// the worker never heard of: what it reads back has to be the
		// worker's own claim, not this file.
		localConfig := filepath.Join(GinkgoT().TempDir(), "local.yaml")
		Expect(os.WriteFile(localConfig, []byte("project: [not-the-workers-project]\n"), 0o600)).To(Succeed())

		var out string
		Eventually(func() string {
			out, _ = runCLI(ctx, socket, "doctor",
				"--skift-socket", g.service.Socket,
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", localConfig)
			return out
		}, time.Minute, 100*time.Millisecond).Should(ContainSubstring("claims from:"), out)
		Expect(lines(out)[0]).To(Equal("claims from: " + skiftProject + ", label worker-only-label"))
	})

	It("the forge probe reads the repository from the project", func() {
		m := serving(ctx)
		g := skiftNode(ctx)

		out, _ := runCLI(ctx, m.socket, "doctor",
			"--skift-socket", g.service.Socket, "--project", skiftProject,
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"))

		verdict, reason := probe(out, "forge")
		Expect(verdict).To(Equal("fail"), out)
		Expect(reason).To(ContainSubstring("skift project update "+skiftProject+" --vcs-url"),
			"a project with no repository is told how to get one")
	})

	Describe("the notify probe", func() {
		// The probe runs the deployment's own notify command with a probe
		// notice, which is the only way to find out that a filed gate would
		// reach nobody before a gate is filed.
		notifyCommand := func(body string) string {
			GinkgoHelper()
			path := filepath.Join(GinkgoT().TempDir(), "notify.sh")
			Expect(os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700)).To(Succeed()) //nolint:gosec // a spec's own scratch script
			return path
		}

		doctorWith := func(command string) string {
			GinkgoHelper()
			m := serving(ctx)
			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
				"--notify-command", command,
				"--project", "")
			return out
		}

		It("passes when the command accepts a probe notice", func() {
			out := doctorWith(notifyCommand(`grep -q '"kind":"probe"'`))

			verdict, reason := probe(out, "notify")
			Expect(verdict).To(Equal("pass"), out)
			Expect(reason).To(ContainSubstring("accepts a probe notice"))
		})

		It("fails when the command refuses it, and says what it said", func() {
			out := doctorWith(notifyCommand("echo 'no agent named ops' >&2; exit 3"))

			verdict, reason := probe(out, "notify")
			Expect(verdict).To(Equal("fail"), out)
			Expect(reason).To(ContainSubstring("exit 3"))
			Expect(reason).To(ContainSubstring("no agent named ops"))
		})

		It("passes and says so when no notify command is configured", func() {
			out := doctorWith("")

			verdict, reason := probe(out, "notify")
			Expect(verdict).To(Equal("pass"), out)
			Expect(reason).To(ContainSubstring("no notify command is configured"))
		})
	})

	Describe("the claim probe", func() {
		doctorWith := func(ctx context.Context, body string) string {
			GinkgoHelper()
			command := ""
			if body != "" {
				command = filepath.Join(GinkgoT().TempDir(), "may-claim")
				Expect(os.WriteFile(command, []byte("#!/bin/sh\n"+body), 0o700)).To(Succeed()) //nolint:gosec // a spec's own scratch script
			}
			config := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			Expect(os.WriteFile(config, []byte("claim_command: \""+command+"\"\n"), 0o600)).To(Succeed())
			m := serving(ctx)
			out, _ := runCLI(ctx, m.socket, "doctor", "--project", "", "--config", config)
			return out
		}

		DescribeTable("reads the file's claim_command and runs it once",
			func(ctx SpecContext, body, wantVerdict, wantReason string) {
				out := doctorWith(ctx, body)

				verdict, reason := probe(out, "claim")
				Expect(verdict).To(Equal(wantVerdict), out)
				Expect(reason).To(ContainSubstring(wantReason))
			},
			Entry("go", "exit 0", "pass", "says to claim"),
			Entry("not now", "echo busy; exit 75", "pass", "says not now: busy"),
			Entry("broken", "echo 'no config file' >&2; exit 3", "fail", "exit 3: no config file"),
			Entry("none configured", "", "pass", "no claim command is configured"),
		)
	})

	It("reports the workspace kind in effect: local by default, machine when configured, with its sandbox root", func() {
		m := serving(ctx)

		out, _ := runCLI(ctx, m.socket, "doctor", "--project", "",
			"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"))
		verdict, reason := probe(out, "workspace")
		Expect(verdict).To(Equal("pass"))
		Expect(reason).To(HavePrefix("local:"))

		root := GinkgoT().TempDir()
		out, _ = runCLI(ctx, m.socket, "doctor", "--project", "",
			"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
			"--workspace", "machine", "--sandbox-root", root)
		_, reason = probe(out, "workspace")
		Expect(reason).To(HavePrefix("machine: sandbox root " + root + " is "))

		// The file is where a deployment says which backend it runs, so
		// the doctor reads it there too.
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte("workspace: machine\nsandbox-root: "+root+"\n"), 0o600)).To(Succeed())
		out, _ = runCLI(ctx, m.socket, "doctor", "--project", "", "--config", path)
		_, reason = probe(out, "workspace")
		Expect(reason).To(HavePrefix("machine: sandbox root " + root + " is "))
	})

	It("probes the sidecar, the environment mode and the workspace directory the file names", func() {
		m := serving(ctx)

		// A packaged host names its installed sidecar and its state
		// directory in the file and nowhere else, so the file is what the
		// doctor reads them from when the command line does not.
		sidecar := filepath.Join(GinkgoT().TempDir(), "installed", "dist", "main.js")
		workspaces := filepath.Join(GinkgoT().TempDir(), "state", "workspaces")
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte("sidecar: "+sidecar+"\nenv_mode: strict\nworkspace-dir: "+workspaces+"\n"), 0o600)).To(Succeed())

		out, _ := runCLI(ctx, m.socket, "doctor", "--project", "", "--config", path,
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"))
		verdict, reason := probe(out, "sidecar")
		Expect(verdict).To(Equal("fail"), out)
		Expect(reason).To(ContainSubstring(sidecar), "the file's sidecar is the one probed")
		Expect(reason).To(ContainSubstring("environment mode strict"), "the file's environment mode is the one probed under")
		_, reason = probe(out, "signing")
		Expect(reason).To(ContainSubstring(workspaces), "the signing key is looked for under the file's workspace directory")

		// A flag still wins over the file.
		flagged := filepath.Join(GinkgoT().TempDir(), "flagged.js")
		out, _ = runCLI(ctx, m.socket, "doctor", "--project", "", "--config", path,
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
			"--sidecar", flagged)
		_, reason = probe(out, "sidecar")
		Expect(reason).To(ContainSubstring(flagged))
	})

	Describe("the gateway probe", func() {
		// One cheap request through the credential gateway a run would put
		// its sessions behind: a token count, which bills nothing. The
		// upstream is a stand-in here; on a deployment it is the API.
		doctorWith := func(args ...string) string {
			GinkgoHelper()
			m := serving(ctx)
			out, _ := runCLI(ctx, m.socket, append([]string{"doctor",
				"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--project", ""}, args...)...)
			return out
		}
		credentialFile := func(value string) string {
			GinkgoHelper()
			path := filepath.Join(GinkgoT().TempDir(), "claude-oauth")
			Expect(os.WriteFile(path, []byte(value+"\n"), 0o600)).To(Succeed())
			return path
		}
		noConfig := func() string { return filepath.Join(GinkgoT().TempDir(), "no-config.yaml") }

		It("passes and says so when no gateway is configured", func() {
			out := doctorWith("--config", noConfig())
			verdict, reason := probe(out, "gateway")
			Expect(verdict).To(Equal("pass"))
			Expect(reason).To(ContainSubstring("no gateway is configured"))
		})

		It("fails the probe when the credential file is absent", func() {
			out := doctorWith("--config", noConfig(), "--gateway",
				"--model-credential-file", filepath.Join(GinkgoT().TempDir(), "claude-oauth"))
			verdict, reason := probe(out, "gateway")
			Expect(verdict).To(Equal("fail"))
			Expect(reason).To(ContainSubstring("no upstream credential"))
			Expect(reason).To(ContainSubstring("claude-oauth"))
		})

		It("passes when the upstream answers, and never prints the credential", func() {
			const credential = "sk-ant-oat01-doctor-spec-credential"
			var saw string
			upstream := countTokensUpstream(func(authorization string) { saw = authorization })
			out := doctorWith("--config", noConfig(), "--gateway",
				"--gateway-upstream", upstream, "--model-credential-file", credentialFile(credential))
			verdict, reason := probe(out, "gateway")
			// The upstream answered, so the probe passed; with no minted
			// date to age the credential from it says so, as a warning
			// rather than a failure.
			Expect(verdict).To(Equal("warn"), out)
			Expect(reason).To(ContainSubstring("answers a token count through the gateway"))
			Expect(reason).To(ContainSubstring("model_credential_minted is not set"))
			Expect(saw).To(Equal("Bearer " + credential))
			Expect(out).NotTo(ContainSubstring(credential))
		})

		It("fails when the upstream refuses the credential", func() {
			upstream := refusingUpstream()
			out := doctorWith("--config", noConfig(), "--gateway",
				"--gateway-upstream", upstream, "--model-credential-file", credentialFile("stale"))
			verdict, reason := probe(out, "gateway")
			Expect(verdict).To(Equal("fail"))
			Expect(reason).To(ContainSubstring("answered 401"))
		})

		It("warns at eleven months from model_credential_minted, read from the configuration file", func() {
			upstream := countTokensUpstream(func(string) {})
			config := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			minted := time.Now().AddDate(0, -11, -1).Format(time.DateOnly)
			Expect(os.WriteFile(config, []byte("gateway: true\ngateway-upstream: "+upstream+
				"\nmodel-credential-file: "+credentialFile("sk-ant-oat01-old")+
				"\nmodel_credential_minted: "+minted+"\n"), 0o600)).To(Succeed())

			out := doctorWith("--config", config)
			verdict, reason := probe(out, "gateway")
			Expect(verdict).To(Equal("warn"), out)
			Expect(reason).To(ContainSubstring("minted " + minted))
			Expect(reason).To(ContainSubstring("more than 11 months ago"))

			By("and does not warn on a credential minted this month")
			Expect(os.WriteFile(config, []byte("gateway: true\ngateway-upstream: "+upstream+
				"\nmodel-credential-file: "+credentialFile("sk-ant-oat01-fresh")+
				"\nmodel_credential_minted: "+time.Now().Format(time.DateOnly)+"\n"), 0o600)).To(Succeed())
			out = doctorWith("--config", config)
			verdict, _ = probe(out, "gateway")
			Expect(verdict).To(Equal("pass"), out)
		})
	})

	It("reports the environment mode a run would spawn the sidecar under", func() {
		m := serving(ctx)

		out, _ := runCLI(ctx, m.socket, "doctor",
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
			"--env-mode", "strict",
			"--project", "")

		_, reason := probe(out, "sidecar")
		Expect(reason).To(ContainSubstring("environment mode strict"))
	})

	It("refuses an environment mode it has never heard of", func() {
		m := serving(ctx)

		out, err := runCLI(ctx, m.socket, "doctor",
			"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
			"--env-mode", "relaxed",
			"--project", "")
		Expect(err).To(HaveOccurred())

		verdict, reason := probe(out, "sidecar")
		Expect(verdict).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("relaxed"))
	})

	It("says the socket did not answer when no service is listening", func() {
		out, err := runCLI(ctx, filepath.Join(GinkgoT().TempDir(), "absent.sock"), "doctor")
		Expect(err).To(HaveOccurred())

		socket, reason := probe(out, "socket")
		Expect(socket).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("did not answer"))

		schema, reason := probe(out, "schema")
		Expect(schema).To(Equal("fail"))
		Expect(reason).To(ContainSubstring("the service did not answer"))
	})

	Describe("the workflows probe", func() {
		It("passes and says so when no workflows-root is configured", func() {
			m := serving(ctx)
			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
				"--project", "")

			verdict, reason := probe(out, "workflows")
			Expect(verdict).To(Equal("pass"))
			Expect(reason).To(ContainSubstring("no workflows-root is configured"))
		})

		It("passes each workflow whose directory matches what the store holds", func() {
			m := serving(ctx)
			m.run(ctx, "workflow", "push", quickFix)

			// A root carrying only quick-fix, so every reported line is one
			// this spec pushed and can expect to match.
			root := GinkgoT().TempDir()
			definition, skills, err := workflow.Load(quickFix)
			Expect(err).NotTo(HaveOccurred())
			Expect(workflow.Write(filepath.Join(root, "quick-fix"), definition, skills)).To(Succeed())

			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
				"--project", "", "--workflows-root", root)

			reported := linesFor(out, "workflows")
			Expect(reported).NotTo(BeEmpty())
			for _, line := range reported {
				Expect(line).To(HavePrefix("pass"), line)
			}
			Expect(strings.Join(reported, "\n")).To(ContainSubstring("quick-fix: store matches disk"))
		})

		It("fails naming a directory the store holds nothing for, and one the store disagrees with", func() {
			m := serving(ctx)
			m.run(ctx, "workflow", "push", quickFix)

			root := GinkgoT().TempDir()

			// A copy of quick-fix with one byte changed, so the store's
			// version and the disk's disagree.
			definition, skills, err := workflow.Load(quickFix)
			Expect(err).NotTo(HaveOccurred())
			for _, skill := range skills {
				if skill.GetName() == "implement" {
					skill.Body += "!"
				}
			}
			Expect(workflow.Write(filepath.Join(root, "quick-fix"), definition, skills)).To(Succeed())

			// build-workflow, unpushed: the store holds nothing for it.
			definition, skills, err = workflow.Load(buildWorkflow)
			Expect(err).NotTo(HaveOccurred())
			Expect(workflow.Write(filepath.Join(root, "build-workflow"), definition, skills)).To(Succeed())

			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", filepath.Join(GinkgoT().TempDir(), "nothing.sock"),
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", filepath.Join(GinkgoT().TempDir(), "no-config.yaml"),
				"--project", "", "--workflows-root", root)

			joined := strings.Join(linesFor(out, "workflows"), "\n")
			Expect(joined).To(ContainSubstring("push required"), "quick-fix: %s", joined)
			Expect(joined).To(ContainSubstring("not stored"), "build-workflow: %s", joined)
		})
	})

	It("reports skift as reachable when it answers this account", func() {
		m := serving(ctx)
		g := skiftNode(ctx)

		out, _ := runCLI(ctx, m.socket, "doctor",
			"--skift-socket", g.service.Socket, "--project", skiftProject,
			"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
			"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"))

		verdict, reason := probe(out, "skift")
		Expect(verdict).To(Equal("pass"), out)
		Expect(reason).To(ContainSubstring("this account is a principal on " + skiftProject))
	})

	Describe("the project setting", func() {
		// The file's `project` key is a list, since `work` claims from
		// several; doctor probes one project, so it reads the first entry —
		// same precedence as the sockets (flag, then $SKIFT_PROJECT, then the
		// file), applied to a single value instead of a set.
		It("reads the file's project when neither the flag nor $SKIFT_PROJECT names one", func() {
			m := serving(ctx)
			g := skiftNode(ctx)
			scrubEnvironment()

			config := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			Expect(os.WriteFile(config, []byte("project: ["+skiftProject+"]\n"), 0o600)).To(Succeed())

			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", g.service.Socket,
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", config)

			verdict, reason := probe(out, "skift")
			Expect(verdict).To(Equal("pass"), out)
			Expect(reason).To(ContainSubstring("this account is a principal on " + skiftProject))
		})

		It("--project still wins over the file", func() {
			m := serving(ctx)
			g := skiftNode(ctx)
			scrubEnvironment()

			config := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			Expect(os.WriteFile(config, []byte("project: [not-the-project]\n"), 0o600)).To(Succeed())

			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", g.service.Socket, "--project", skiftProject,
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", config)

			verdict, reason := probe(out, "skift")
			Expect(verdict).To(Equal("pass"), out)
			Expect(reason).To(ContainSubstring("this account is a principal on " + skiftProject))
		})

		It("$SKIFT_PROJECT still wins over the file", func() {
			m := serving(ctx)
			g := skiftNode(ctx)
			scrubEnvironment()
			GinkgoT().Setenv("SKIFT_PROJECT", skiftProject)

			config := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			Expect(os.WriteFile(config, []byte("project: [not-the-project]\n"), 0o600)).To(Succeed())

			out, _ := runCLI(ctx, m.socket, "doctor",
				"--skift-socket", g.service.Socket,
				"--sidecar", filepath.Join(GinkgoT().TempDir(), "no-sidecar.js"),
				"--workspace-dir", filepath.Join(GinkgoT().TempDir(), "workspaces"),
				"--config", config)

			verdict, reason := probe(out, "skift")
			Expect(verdict).To(Equal("pass"), out)
			Expect(reason).To(ContainSubstring("this account is a principal on " + skiftProject))
		})
	})
})

// countTokensUpstream is a stand-in for the API that answers a token count,
// reporting the bearer it was handed.
func countTokensUpstream(saw func(authorization string)) string {
	GinkgoHelper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		saw(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"input_tokens":8}`))
	}))
	DeferCleanup(server.Close)
	return server.URL
}

// refusingUpstream is a stand-in that refuses every bearer.
func refusingUpstream() string {
	GinkgoHelper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid bearer token"}}`))
	}))
	DeferCleanup(server.Close)
	return server.URL
}
