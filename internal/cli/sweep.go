package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/doctor"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/skift"
	"github.com/steading-ai/mill/internal/workspace"
	"github.com/steading-ai/mill/internal/workspace/machine"
	"github.com/steading-ai/mill/internal/workspace/redact"
)

// newSweepCommand runs the worker's ledger sweep once, for a host that only
// ever runs `mill run` and so has no worker to do it (docs/ledger.md
// §Sweep). It takes restart's options because it finds the same things: a
// run's workspace on the configured backend, and nothing else of a run's
// settings.
func newSweepCommand() *cobra.Command {
	opts := restartOptions{}
	cmd := &cobra.Command{
		Use:   "sweep",
		Short: "End this host's runs whose node skift has closed, once",
		Long: `Run one pass of the sweep a worker makes at start and on --sweep-interval:
ask skift about the node of every live run this account left on this host,
and end each run whose node was dropped or completed underneath it. Its
workspace is destroyed, and a failed run's branch and pull request closed. A
run left running or selecting on a node that is open and unclaimed is moved to
stopped, so the next claim resumes it.

It is for a host that only runs "mill run", which has no worker to sweep for
it. A worker sweeps the runs of its own account, and the socket does not say
which account that is, so this refuses while any worker on this host answers
there. A run written to within the last lease TTL is left for the process that
may be driving it, and one whose branch the forge cannot be asked about, for
want of a credential say, is left for a sweep that can close it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSweep(cmd, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.config, "config", defaultConfigPath(), "path of the configuration file, for the workspace backend and its roots (default: $"+configEnv+", else $XDG_CONFIG_HOME/mill/config.yaml, else /etc/mill/config.yaml)")
	f.StringVar(&opts.socket, "socket", defaultSocketPath(), "path of the service's unix socket (default: $"+socketEnv+")")
	opts.skiftAt.bind(f)
	f.StringVar(&opts.run.forge, "forge", "", forgeUsage)
	f.StringVar(&opts.run.workspaceDir, "workspace-dir", defaultWorkspaceDir(), "directory run workspaces live under")
	f.StringVar(&opts.run.workspace, "workspace", string(workspace.KindLocal), workspaceUsage)
	f.StringVar(&opts.run.sandboxRoot, "sandbox-root", machine.DefaultRoot, sandboxRootUsage)
	return cmd
}

func runSweep(cmd *cobra.Command, opts restartOptions) error {
	if err := applyRestartConfig(cmd, &opts); err != nil {
		return err
	}
	kind, err := workspace.ParseKind(opts.run.workspace)
	if err != nil {
		return fmt.Errorf("mill sweep: --workspace: %w", err)
	}
	worker, err := workerRef()
	if err != nil {
		return err
	}
	if opts.run.identity == "" {
		opts.run.identity = defaultIdentity()
	}
	client, err := opts.skiftAt.dial("", skift.WithAgentRef(worker))
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "sweeping against skift at %s\n", opts.skiftAt)
	if err := refuseBesideWorker(cmd.Context(), opts.socket); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	runner := run.New(run.Options{
		Store:        storeClient(opts.socket),
		Skift:        client,
		Attach:       attachOnlyWorkspaces(kind, opts.run, redact.New()),
		Repositories: repositories(opts.run),
		WorkerRef:    worker,
		Out:          out,
		Log:          slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	// No process here drives a node, and no project is named, so the pass
	// files no healing nodes: those are a worker's, for the projects it
	// claims from.
	report, err := runner.Sweep(cmd.Context(), nil, nil)
	for _, finding := range report.Findings {
		_, _ = fmt.Fprintf(out, "sweep: %s\n", finding)
	}
	if err != nil {
		return fmt.Errorf("mill sweep: %w", err)
	}
	_, _ = fmt.Fprintf(out, "sweep: %d findings recorded\n", len(report.Findings))
	if failed := len(report.Of(machine.FindingFailure)); failed > 0 {
		return fmt.Errorf("mill sweep: %d of this host's runs could not be swept", failed)
	}
	return nil
}

// refuseBesideWorker refuses when a worker on this host answers the socket:
// two sweepers of the same runs would race (docs/ledger.md §Sweep). The
// answer names the worker's host and not its account, so a worker running as
// another user, which never sweeps this account's runs, is refused for too. A
// worker on another host sweeps only its own runs, and a service with no
// worker in it mounts no route for the question. Any other failure is
// returned, since it does not say there is no worker.
func refuseBesideWorker(ctx context.Context, socket string) error {
	ctx, cancel := context.WithTimeout(ctx, doctor.ProbeTimeout)
	defer cancel()
	res, err := workerClient(socket).Claims(ctx, connect.NewRequest(&millv1.ClaimsRequest{}))
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented, connect.CodeNotFound:
		return nil
	}
	if err != nil {
		return fmt.Errorf("mill sweep: asking %s whether a worker holds it: %w", socket, err)
	}
	host, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("mill sweep: %w", err)
	}
	if res.Msg.GetHost() == host {
		return fmt.Errorf("mill sweep: a worker on %s answers %s, and two sweeps of the same runs would race; "+
			"stop it first. If it runs as this account it sweeps these runs itself; as another, it never does", host, socket)
	}
	return nil
}
