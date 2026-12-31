package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	"connectrpc.com/connect"
	connectv2 "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/gen/skift/v1/skiftv1connect"
)

// The socket resolver: one order for every face that dials — the flag,
// then the variable, then the configuration file, then the default — and
// the file never above the environment, because every deployment that sets
// $MILL_SOCKET on a unit or a plugin registration relies on that.
var _ = Describe("The socket resolver", Label("unit"), func() {
	var config string

	BeforeEach(func() {
		config = filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(config, []byte("socket: /from/the/file.sock\nskift-socket: /from/the/file/skift.sock\n"), 0o600)).To(Succeed())
	})

	// dialing is a command declaring the two flags the way every face
	// does, with the file applied the way the root applies it.
	dialing := func(args ...string) (socket, skiftSocket string) {
		GinkgoHelper()
		cmd := &cobra.Command{Use: "dials"}
		cmd.Flags().StringVar(&socket, "socket", defaultSocketPath(), "")
		var target skiftTarget
		target.bind(cmd.Flags())
		defer func() { skiftSocket = target.socket }()
		Expect(cmd.ParseFlags(args)).To(Succeed())
		GinkgoT().Setenv(configEnv, config)
		Expect(applySocketConfig(cmd, nil)).To(Succeed())
		return socket, skiftSocket
	}

	It("reads both sockets from the file when the command line and the environment say nothing", func() {
		socket, skiftSocket := dialing()
		Expect(socket).To(Equal("/from/the/file.sock"))
		Expect(skiftSocket).To(Equal("/from/the/file/skift.sock"))
	})

	It("lets --socket and --skift-socket win over the file", func() {
		socket, skiftSocket := dialing("--socket", "/from/the/flag.sock", "--skift-socket", "/from/the/flag/skift.sock")
		Expect(socket).To(Equal("/from/the/flag.sock"))
		Expect(skiftSocket).To(Equal("/from/the/flag/skift.sock"))
	})

	It("lets $MILL_SOCKET and $SKIFT_SOCKET win over the file", func() {
		GinkgoT().Setenv(socketEnv, "/from/the/environment.sock")
		GinkgoT().Setenv(skiftSocketEnv, "/from/the/environment/skift.sock")
		socket, skiftSocket := dialing()
		Expect(socket).To(Equal("/from/the/environment.sock"))
		Expect(skiftSocket).To(Equal("/from/the/environment/skift.sock"))
	})

	It("lets a flag win over the environment", func() {
		GinkgoT().Setenv(socketEnv, "/from/the/environment.sock")
		socket, _ := dialing("--socket", "/from/the/flag.sock")
		Expect(socket).To(Equal("/from/the/flag.sock"))
	})

	It("leaves the default alone when the file names no socket", func() {
		Expect(os.WriteFile(config, []byte("concurrency: 1\n"), 0o600)).To(Succeed())
		socket, skiftSocket := dialing()
		Expect(socket).To(Equal(defaultSocketPath()))
		Expect(skiftSocket).To(Equal(defaultSkiftSocket))
	})

	It("reads the file --config names when the command declares one", func() {
		cmd := &cobra.Command{Use: "dials"}
		var socket, path string
		cmd.Flags().StringVar(&socket, "socket", defaultSocketPath(), "")
		cmd.Flags().StringVar(&path, "config", "", "")
		Expect(cmd.ParseFlags([]string{"--config", config})).To(Succeed())
		Expect(applySocketConfig(cmd, nil)).To(Succeed())
		Expect(socket).To(Equal("/from/the/file.sock"))
	})

	It("says nothing from a file that is not there, and refuses one that does not parse", func() {
		cmd := &cobra.Command{Use: "dials"}
		var socket string
		cmd.Flags().StringVar(&socket, "socket", defaultSocketPath(), "")
		GinkgoT().Setenv(configEnv, filepath.Join(GinkgoT().TempDir(), "absent.yaml"))
		Expect(applySocketConfig(cmd, nil)).To(Succeed())
		Expect(socket).To(Equal(defaultSocketPath()))

		Expect(os.WriteFile(config, []byte("socket: [unclosed\n"), 0o600)).To(Succeed())
		GinkgoT().Setenv(configEnv, config)
		Expect(applySocketConfig(cmd, nil)).To(MatchError(ContainSubstring(config)))
	})

	// The resolver is the root's pre-run, so a reader with no --config of
	// its own reaches the file's socket: the error a `status` fails with
	// when nothing listens there names the file's path.
	It("reaches every face through the root: mill status dials the file's socket", func() {
		GinkgoT().Setenv(configEnv, config)
		var stdout, stderr bytes.Buffer
		root := NewRootCommand(&stdout, &stderr)
		root.SetArgs([]string{"status"})
		err := root.Execute()
		Expect(err).To(MatchError(ContainSubstring("/from/the/file.sock")))
	})

	It("keeps work on the same resolver: the file's socket, unless $MILL_SOCKET says otherwise", func() {
		GinkgoT().Setenv(socketEnv, "/from/the/environment.sock")
		opts := workOptions{}
		cmd := workCommand(&opts)
		Expect(cmd.ParseFlags([]string{"--config", config})).To(Succeed())
		Expect(applyConfig(cmd, &opts)).To(Succeed())
		Expect(opts.run.socket).To(Equal("/from/the/environment.sock"))
		Expect(opts.run.skiftAt.socket).To(Equal("/from/the/file/skift.sock"), "the file fills what the environment left alone")
	})
})

// skift is reached by a socket or by an http(s) address, and the two are one
// setting spelled two ways: whichever is set at the higher rung wins. Both at
// one rung is refused, and so is $SKIFT_ADDRESS over a socket the file names.
// A file's address must never outrank an explicit --skift-socket
// (steading-ai/skift#199).
var _ = Describe("Where skift is, socket or address", Label("unit"), func() {
	const (
		fileSocket  = "/from/the/file/skift.sock"
		fileAddress = "http://file.example.ts.net"
		envSocket   = "/from/the/environment/skift.sock"
		envAddress  = "http://environment.example.ts.net"
		flagSocket  = "/from/the/flag/skift.sock"
		flagAddress = "http://flag.example.ts.net"
	)

	// setting is what one rung says: a socket, an address, both, or nothing.
	type setting struct{ socket, address string }

	resolve := func(flag, env, file setting) (skiftTarget, error) {
		GinkgoHelper()
		// The variables are read when the flags are declared.
		GinkgoT().Setenv(skiftSocketEnv, env.socket)
		GinkgoT().Setenv(skiftAddressEnv, env.address)
		var lines string
		if file.socket != "" {
			lines += "skift-socket: " + file.socket + "\n"
		}
		if file.address != "" {
			lines += "skift-address: " + file.address + "\n"
		}
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		Expect(os.WriteFile(path, []byte(lines+"concurrency: 1\n"), 0o600)).To(Succeed())
		GinkgoT().Setenv(configEnv, path)

		var target skiftTarget
		cmd := &cobra.Command{Use: "dials"}
		target.bind(cmd.Flags())
		var args []string
		if flag.socket != "" {
			args = append(args, "--skift-socket", flag.socket)
		}
		if flag.address != "" {
			args = append(args, "--skift-address", flag.address)
		}
		Expect(cmd.ParseFlags(args)).To(Succeed())
		err := applySocketConfig(cmd, nil)
		if err == nil {
			// A second pass, as `work` makes after the root, changes nothing.
			config, loadErr := LoadConfig(path)
			Expect(loadErr).NotTo(HaveOccurred())
			Expect(resolveSockets(cmd, config)).To(Succeed())
		}
		return target, err
	}

	none := setting{}
	DescribeTable("the higher rung wins",
		func(flag, env, file setting, want skiftTarget) {
			got, err := resolve(flag, env, file)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("nothing set: skift's system socket", none, none, none, skiftTarget{socket: defaultSkiftSocket}),
		Entry("the file's socket", none, none, setting{socket: fileSocket}, skiftTarget{socket: fileSocket}),
		Entry("the file's address replaces the default socket", none, none, setting{address: fileAddress}, skiftTarget{address: fileAddress}),
		Entry("$SKIFT_SOCKET", none, setting{socket: envSocket}, none, skiftTarget{socket: envSocket}),
		Entry("$SKIFT_ADDRESS", none, setting{address: envAddress}, none, skiftTarget{address: envAddress}),
		Entry("--skift-socket", setting{socket: flagSocket}, none, none, skiftTarget{socket: flagSocket}),
		Entry("--skift-address", setting{address: flagAddress}, none, none, skiftTarget{address: flagAddress}),

		Entry("--skift-socket beats the file's address, the way skift#199 got it wrong",
			setting{socket: flagSocket}, none, setting{address: fileAddress}, skiftTarget{socket: flagSocket}),
		Entry("--skift-address beats the file's socket",
			setting{address: flagAddress}, none, setting{socket: fileSocket}, skiftTarget{address: flagAddress}),
		Entry("--skift-socket beats $SKIFT_ADDRESS",
			setting{socket: flagSocket}, setting{address: envAddress}, none, skiftTarget{socket: flagSocket}),
		Entry("--skift-address beats $SKIFT_SOCKET",
			setting{address: flagAddress}, setting{socket: envSocket}, none, skiftTarget{address: flagAddress}),
		Entry("$SKIFT_SOCKET beats the file's address",
			none, setting{socket: envSocket}, setting{address: fileAddress}, skiftTarget{socket: envSocket}),
		Entry("$SKIFT_ADDRESS beats the file's address",
			none, setting{address: envAddress}, setting{address: fileAddress}, skiftTarget{address: envAddress}),
		Entry("--skift-socket settles $SKIFT_ADDRESS against the file's socket",
			setting{socket: flagSocket}, setting{address: envAddress}, setting{socket: fileSocket}, skiftTarget{socket: flagSocket}),
		Entry("--skift-address settles both variables",
			setting{address: flagAddress}, setting{socket: envSocket, address: envAddress}, none, skiftTarget{address: flagAddress}),
		Entry("a file naming both is settled by a flag above it",
			setting{address: flagAddress}, none, setting{socket: fileSocket, address: fileAddress}, skiftTarget{address: flagAddress}),
		Entry("the flag beats the variable beats the file, address on top",
			setting{address: flagAddress}, setting{socket: envSocket}, setting{socket: fileSocket}, skiftTarget{address: flagAddress}),
	)

	// Before mill read $SKIFT_ADDRESS, a file's socket or $SKIFT_SOCKET beside
	// it was what mill dialled, so neither may now quietly give way to it.
	DescribeTable("is refused, naming both, when mill cannot tell which was meant",
		func(flag, env, file setting, names ...string) {
			_, err := resolve(flag, env, file)
			Expect(err).To(HaveOccurred())
			for _, name := range names {
				Expect(err.Error()).To(ContainSubstring(name))
			}
		},
		Entry("on the command line",
			setting{socket: flagSocket, address: flagAddress}, none, none, "--skift-socket", "--skift-address"),
		Entry("in the environment",
			none, setting{socket: envSocket, address: envAddress}, none, "$SKIFT_SOCKET", "$SKIFT_ADDRESS"),
		Entry("$SKIFT_ADDRESS over a socket pinned in the file",
			none, setting{address: envAddress}, setting{socket: fileSocket}, "$SKIFT_ADDRESS", "skift-socket", "configuration file"),
		Entry("$SKIFT_ADDRESS over a file naming both",
			none, setting{address: envAddress}, setting{socket: fileSocket, address: fileAddress}, "$SKIFT_ADDRESS", "skift-socket"),
		Entry("in the file",
			none, none, setting{socket: fileSocket, address: fileAddress}, "skift-socket", "skift-address"),
	)

	// given is a deployment with $SKIFT_ADDRESS exported and, when socket is
	// not empty, a file pinning one.
	given := func(socket string) {
		GinkgoHelper()
		path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		text := "concurrency: 1\n"
		if socket != "" {
			text += "skift-socket: " + socket + "\n"
		}
		Expect(os.WriteFile(path, []byte(text), 0o600)).To(Succeed())
		GinkgoT().Setenv(configEnv, path)
		GinkgoT().Setenv(skiftSocketEnv, "")
		GinkgoT().Setenv(skiftAddressEnv, envAddress)
	}

	DescribeTable("an empty flag unsets that way of naming skift, whatever is below it",
		func(file, flag string, want skiftTarget) {
			given(file)
			var target skiftTarget
			cmd := &cobra.Command{Use: "dials"}
			target.bind(cmd.Flags())
			Expect(cmd.ParseFlags([]string{flag})).To(Succeed())
			Expect(applySocketConfig(cmd, nil)).To(Succeed())
			Expect(applySocketConfig(cmd, nil)).To(Succeed(), "a second pass changes nothing")
			Expect(target).To(Equal(want))
		},
		Entry("--skift-address= leaves the default socket", "", "--skift-address=", skiftTarget{socket: defaultSkiftSocket}),
		Entry("--skift-address= leaves the file's socket", fileSocket, "--skift-address=", skiftTarget{socket: fileSocket}),
		Entry("--skift-socket= leaves the address", fileSocket, "--skift-socket=", skiftTarget{address: envAddress}),
	)

	DescribeTable("an empty --skift-socket with no address leaves the default socket, never an empty one",
		func(env, file string, args ...string) {
			given(file)
			GinkgoT().Setenv(skiftSocketEnv, env)
			GinkgoT().Setenv(skiftAddressEnv, "")
			var target skiftTarget
			cmd := &cobra.Command{Use: "dials"}
			target.bind(cmd.Flags())
			Expect(cmd.ParseFlags(append(args, "--skift-socket="))).To(Succeed())
			Expect(applySocketConfig(cmd, nil)).To(Succeed())
			Expect(applySocketConfig(cmd, nil)).To(Succeed(), "a second pass changes nothing")
			Expect(target).To(Equal(skiftTarget{socket: defaultSkiftSocket}))
		},
		Entry("with nothing else set", "", ""),
		Entry("over $SKIFT_SOCKET", envSocket, ""),
		Entry("over the file's socket", "", fileSocket),
		Entry("beside an empty --skift-address", "", "", "--skift-address="),
	)

	DescribeTable("every command that dials skift refuses an upgrade that would move it",
		func(args ...string) {
			given(fileSocket)
			var stdout, stderr bytes.Buffer
			root := NewRootCommand(&stdout, &stderr)
			root.SetArgs(args)
			Expect(root.Execute()).To(MatchError(And(ContainSubstring("$SKIFT_ADDRESS"), ContainSubstring("skift-socket"))))
		},
		Entry("work", "work"),
		Entry("serve --work", "serve", "--work"),
		Entry("run", "run", "#1"),
		Entry("restart", "restart", "#1"),
		Entry("sweep", "sweep"),
		Entry("explain", "explain", "#1"),
		Entry("rerun", "rerun", "#1", "--from", "implement"),
		Entry("doctor", "doctor"),
		Entry("mcp", "mcp"),
	)

	It("does not stop mcp --describe, which connects to nothing", func() {
		given(fileSocket)
		var stdout, stderr bytes.Buffer
		root := NewRootCommand(&stdout, &stderr)
		root.SetArgs([]string{"mcp", "--describe"})
		Expect(root.Execute()).To(Succeed())
		Expect(stdout.String()).To(ContainSubstring(`"tools"`))
	})

	// --help prints a flag's default before anything has checked the address.
	DescribeTable("keeps $SKIFT_ADDRESS out of --help",
		func(name string) {
			given("")
			GinkgoT().Setenv(skiftAddressEnv, "http://operator:hunter2@skift.example.ts.net")
			var stdout, stderr bytes.Buffer
			root := NewRootCommand(&stdout, &stderr)
			root.SetArgs([]string{name, "--help"})
			Expect(root.Execute()).To(Succeed())
			Expect(stdout.String()).To(ContainSubstring("--skift-address"))
			Expect(stdout.String() + stderr.String()).NotTo(ContainSubstring("hunter2"))
		},
		Entry("work", "work"), Entry("serve", "serve"), Entry("run", "run"), Entry("restart", "restart"),
		Entry("sweep", "sweep"), Entry("explain", "explain"), Entry("rerun", "rerun"), Entry("doctor", "doctor"), Entry("mcp", "mcp"),
	)

	It("says which skift a restart is on", func() {
		given("")
		var stdout, stderr bytes.Buffer
		root := NewRootCommand(&stdout, &stderr)
		root.SetArgs([]string{"restart", "#1", "--project", "mill", "--workspace-dir", GinkgoT().TempDir(),
			"--socket", filepath.Join(GinkgoT().TempDir(), "absent.sock")})
		Expect(root.Execute()).NotTo(Succeed(), "no service is listening")
		Expect(stderr.String()).To(ContainSubstring("restarting on skift at " + envAddress))
	})

	It("says which skift a sweep is on", func() {
		given("")
		var stdout, stderr bytes.Buffer
		root := NewRootCommand(&stdout, &stderr)
		root.SetArgs([]string{"sweep", "--workspace-dir", GinkgoT().TempDir(),
			"--socket", filepath.Join(GinkgoT().TempDir(), "absent.sock")})
		Expect(root.Execute()).NotTo(Succeed(), "no service is listening")
		Expect(stderr.String()).To(ContainSubstring("sweeping against skift at " + envAddress))
	})

	It("does not stop a bare serve, which never dials skift", func() {
		given(fileSocket)
		GinkgoT().Setenv(databaseURLEnv, "")
		var stdout, stderr bytes.Buffer
		root := NewRootCommand(&stdout, &stderr)
		root.SetArgs([]string{"serve"})
		Expect(root.Execute()).To(MatchError(ContainSubstring("a database URL is required")))
	})

	// With no socket named anywhere the address replaces the default one,
	// which is the feature. What is about to claim says so first.
	It("says which skift a worker claims from before it claims", func() {
		given("")
		opts := workOptions{}
		cmd := workCommand(&opts)
		var stderr bytes.Buffer
		cmd.SetErr(&stderr)
		Expect(cmd.ParseFlags([]string{"--workspace-dir", GinkgoT().TempDir(), "--log-dir", GinkgoT().TempDir()})).To(Succeed())
		Expect(applyConfig(cmd, &opts)).To(Succeed())
		_, err := newWorker(cmd, &opts, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(stderr.String()).To(ContainSubstring("skift=" + envAddress))
	})
})

var _ = Describe("Resolving a gate through a skift that never answers", Label("unit"), func() {
	It("gives up and yields the gate's id, so explain still answers", func(ctx context.Context) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		DeferCleanup(server.Close)
		DeferCleanup(func() { close(release) })

		reference, title := skiftFor(readOptions{skiftAt: skiftTarget{address: server.URL}, project: "mill"}).filed(ctx, "mill#1", "run", "gate-id")
		Expect(reference).To(Equal("gate-id"))
		Expect(title).To(BeEmpty())
	}, SpecTimeout(2*gateLookupTimeout))
})

var _ = Describe("The doctor's isolation probe", Label("unit"), func() {
	isolation := func(at skiftTarget) probe {
		return probeIsolation(context.Background(), doctorOptions{
			workspaceDir: GinkgoT().TempDir(), socket: "/run/mill/mill.sock", skiftAt: at,
		})
	}

	It("passes over a socket, with nothing left unchecked", func() {
		result := isolation(skiftTarget{socket: "/run/skift/skift.sock"})
		Expect(result.OK).To(BeTrue(), result.Reason)
		Expect(result.Warning).To(BeEmpty())
		Expect(result.Reason).To(ContainSubstring("/run/skift/skift.sock"))
	})

	It("warns over an address, which a dead socket path keeps nobody from", func() {
		result := isolation(skiftTarget{address: "http://skift.example.ts.net"})
		Expect(result.OK).To(BeTrue(), result.Reason)
		Expect(result.Reason).NotTo(ContainSubstring("skift.example.ts.net"), "the address was not checked")
		Expect(result.Warning).To(And(ContainSubstring("not checked"), ContainSubstring("principal")))
	})

	It("never prints a password an address carried", func() {
		at := skiftTarget{address: "http://operator:hunter2@skift.example.ts.net"}
		for _, result := range []probe{isolation(at), probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: at})} {
			Expect(result.Reason + result.Warning).NotTo(ContainSubstring("hunter2"))
		}
	})
})

var _ = Describe("Dialling the resolved skift", Label("unit"), func() {
	It("dials the address when there is one", func() {
		Expect(skiftTarget{address: "http://skift.example.ts.net"}.dial("mill")).NotTo(BeNil())
	})

	It("refuses a malformed address rather than failing at the first call", func() {
		_, err := skiftTarget{address: "skift.example.ts.net"}.dial("mill")
		Expect(err).To(MatchError(ContainSubstring("skift address")))
	})

	It("says which one it is, for a message to name", func() {
		Expect(skiftTarget{socket: "/s.sock"}.String()).To(Equal("/s.sock"))
		Expect(skiftTarget{address: "http://a"}.String()).To(Equal("http://a"))
	})
})

// A doctor that cannot reach skift over an address says which address it
// asked and what to do next, by what the failure was.
var _ = Describe("The doctor's skift probe over an address", Label("unit"), func() {
	It("names the address it probed and says what to do when nothing answers", func() {
		server := httptest.NewServer(http.NotFoundHandler())
		address := server.URL
		server.Close()

		result := probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: skiftTarget{address: address}})

		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring(address))
		Expect(result.Reason).To(ContainSubstring("tailscale status"))
	})

	// refusing is the address of a skift that answers Ready with code.
	refusing := func(code connect.Code) string {
		mux := http.NewServeMux()
		served := connectv2.NewServer()
		skiftv1connect.RegisterWorkServiceHandler(served, &refusingWork{code: code})
		connecthttp.Mount(mux, served)
		server := httptest.NewServer(mux)
		DeferCleanup(server.Close)
		return server.URL
	}

	It("tells a refused machine to get its tailnet node bound", func() {
		address := refusing(connect.CodeUnauthenticated)

		result := probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: skiftTarget{address: address}})

		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring(address))
		Expect(result.Reason).To(ContainSubstring("bind this tailnet node"))
	})

	DescribeTable("gives no network advice when skift itself refused",
		func(code connect.Code, advice string) {
			result := probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: skiftTarget{address: refusing(code)}})

			Expect(result.OK).To(BeFalse())
			Expect(result.Reason).To(ContainSubstring("answered with an error"))
			Expect(result.Reason).To(ContainSubstring(advice))
			Expect(result.Reason).NotTo(ContainSubstring("did not answer"))
			Expect(result.Reason).NotTo(ContainSubstring("tailscale status"))
		},
		Entry("a project it does not have", connect.CodeNotFound, "--project"),
		Entry("a project this account may not read", connect.CodePermissionDenied, "--project"),
		Entry("a fault of its own", connect.CodeInternal, "its log"),
	)

	It("still gives network advice when what answered is not skift", func() {
		server := httptest.NewServer(http.NotFoundHandler())
		DeferCleanup(server.Close)

		result := probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: skiftTarget{address: server.URL}})

		Expect(result.Reason).To(ContainSubstring("the address is right"))
	})

	It("rejects a malformed address instead of failing a dial", func() {
		result := probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: skiftTarget{address: "skift.example.ts.net"}})

		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring("skift address"))
		Expect(result.Reason).NotTo(ContainSubstring("did not answer"))
	})

	It("still names the socket when it is a socket that did not answer", func() {
		socket := filepath.Join(GinkgoT().TempDir(), "absent.sock")

		result := probeSkift(context.Background(), doctorOptions{project: "mill", skiftAt: skiftTarget{socket: socket}})

		Expect(result.OK).To(BeFalse())
		Expect(result.Reason).To(ContainSubstring(socket))
		Expect(result.Reason).To(ContainSubstring("--skift-socket"))
	})
})

// refusingWork is a skift whose work service refuses Ready with code.
type refusingWork struct {
	skiftv1connect.UnimplementedWorkServiceHandler
	code connect.Code
}

func (r *refusingWork) Ready(context.Context, *skiftv1.ReadyRequest) (*skiftv1.ReadyResponse, error) {
	return nil, connectv2.NewError(connectv2.Code(r.code), "refused")
}
