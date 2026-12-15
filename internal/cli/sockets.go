package cli

import (
	"fmt"
	"os"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steading-ai/mill/internal/skift"
)

// Where a face finds the service and skift.
//
// Every command that dials the service's socket or skift's resolves each
// path the same way, in one order: the flag, then the variable ($MILL_SOCKET,
// $SKIFT_SOCKET), then the configuration file's `socket` and `skift-socket`,
// then the default. The file sits below the environment on purpose: a
// deployment that sets $MILL_SOCKET on a unit or a plugin registration keeps
// reaching the service it named, whatever a file on the host says, and a
// person on a host with no environment at all — the Mac-side CLI reaching a
// daemon through forwarded sockets — types nothing.
//
// The flags' declared defaults already carry the first two rungs, so the
// resolver has one job: fill the file's value in below them.

// skift is reached one of two ways, the ones skift's own CLI has: a unix
// socket, or the http(s) address of a service on another host over a
// tailnet (--skift-socket and --skift-address, $SKIFT_SOCKET and
// $SKIFT_ADDRESS, the file's skift-socket and skift-address). Mill sends no
// credential over an address: skift identifies a remote caller by its
// tailnet node.
//
// Setting both is how skift's issue #199 happened: a file's address beat an
// explicit --socket. Here the two are one setting spelled two ways, so
// whichever is set at the higher rung (flag, variable, file, default) wins
// and clears the other. Two pairs are refused instead, because a worker that
// guessed wrong would claim from another backlog: both at one rung, and
// $SKIFT_ADDRESS over the file's skift-socket. That variable is skift's own,
// exported for skift's CLI on hosts whose file pinned mill's socket before
// mill read it. $SKIFT_SOCKET over the file's address keeps the ordinary
// order, and has to: it is how a session's dead socket (workspace.DeadSockets)
// keeps a mill run inside it from the file's skift.

// socketKeys are the configuration keys the resolver reads, each with the
// flag it fills and the variable that outranks it. skift's address is the
// third, and is settled against skift-socket (resolveSkift) rather than
// filled on its own.
var socketKeys = []struct{ flag, env string }{
	{"socket", socketEnv},
	{"skift-socket", skiftSocketEnv},
}

// skiftAddressFlag is the flag, and the file key, for skift's address.
const skiftAddressFlag = "skift-address"

// skiftTarget is where skift is: an address, or else a socket. The resolver
// leaves at most one of them set.
type skiftTarget struct{ socket, address string }

// bind declares both flags, the socket's default being the environment's
// or, failing that, skift's system socket, and the address having none.
func (t *skiftTarget) bind(f *pflag.FlagSet) {
	f.StringVar(&t.socket, "skift-socket", envOr(skiftSocketEnv, defaultSkiftSocket), "path of skift's unix socket (default: $"+skiftSocketEnv+")")
	f.StringVar(&t.address, skiftAddressFlag, os.Getenv(skiftAddressEnv), "http(s) address of skift on another host, over a tailnet; replaces --skift-socket (default: $"+skiftAddressEnv+")")
	// --help prints a flag's default, and this one is not yet checked for a
	// password (skift.DialAddress refuses one).
	f.Lookup(skiftAddressFlag).DefValue = ""
}

// String is the address or the socket, whichever the target dials.
func (t skiftTarget) String() string {
	if t.address != "" {
		return t.address
	}
	return t.socket
}

// dial is the one place a resolved setting becomes a client.
func (t skiftTarget) dial(project string, opts ...skift.Option) (*skift.Client, error) {
	if t.address != "" {
		return skift.DialAddress(t.address, project, opts...)
	}
	return skift.Dial(t.socket, project, opts...), nil
}

// fix says what to do about a call skift failed: by what skift said when it
// answered, and by how it was reached when it did not.
func (t skiftTarget) fix(err error) string {
	if connect.IsWireError(err) {
		switch connect.CodeOf(err) {
		case connect.CodeUnauthenticated:
			if t.address == "" {
				return "skift does not know this account: ask whoever runs it to bind this account to a principal"
			}
			return "skift does not know this machine: ask whoever runs it to bind this tailnet node to a principal"
		case connect.CodeNotFound, connect.CodePermissionDenied:
			return "check that --project names a project this account may read"
		}
		return "skift was reached, so look in its log"
	}
	if t.address == "" {
		return "check that skift is running and that --skift-socket or $" + skiftSocketEnv + " names its socket"
	}
	return "check that the address is right, that `tailscale status` shows the host, and that the tailnet's access rules let this machine reach it"
}

// rung is where a setting came from, in rising order.
type rung int

const (
	rungNone rung = iota
	rungFile
	rungEnv
	rungFlag
)

func (r rung) String() string {
	return [...]string{"nowhere", "the configuration file", "the environment", "the command line"}[r]
}

// rungOf is the rung a skift setting is set at. A flag the file filled
// reads as set on the command line, so a second pass finds what the first
// left. A flag set to nothing is set nowhere, whatever is below it: it is how
// settle clears the loser, and how `--skift-address=` says to ignore
// $SKIFT_ADDRESS.
func rungOf(cmd *cobra.Command, flag, env, file string) rung {
	f := cmd.Flags().Lookup(flag)
	switch {
	case f.Changed && f.Value.String() == "":
		return rungNone
	case f.Changed:
		return rungFlag
	case os.Getenv(env) != "":
		return rungEnv
	case file != "":
		return rungFile
	}
	return rungNone
}

// resolveSkift settles the socket against the address for a command that
// declares both, filling the file's value below the environment as every
// other socket is.
func resolveSkift(cmd *cobra.Command, config Config) error {
	if cmd.Flags().Lookup("skift-socket") == nil || cmd.Flags().Lookup(skiftAddressFlag) == nil {
		return nil
	}
	// `serve` declares the worker's flags and dials skift only with --work,
	// so a skift it will not use is no reason to refuse to serve the store.
	if work := cmd.Flags().Lookup("work"); work != nil && work.Value.String() != "true" {
		return nil
	}
	// `mcp --describe` connects to nothing, so the same goes for it.
	if describe := cmd.Flags().Lookup("describe"); describe != nil && describe.Value.String() == "true" {
		return nil
	}
	socket := rungOf(cmd, "skift-socket", skiftSocketEnv, config.SkiftSocket)
	address := rungOf(cmd, skiftAddressFlag, skiftAddressEnv, config.SkiftAddress)
	switch {
	case socket != rungNone && socket == address:
		return ambiguousSkift(bothNamed[socket])
	case socket == rungFile && address == rungEnv:
		return ambiguousSkift("$" + skiftAddressEnv + " is set and the configuration file names skift-socket")
	case address > socket:
		return settle(cmd, skiftAddressFlag, config.SkiftAddress, address, "skift-socket")
	case socket > address:
		return settle(cmd, "skift-socket", config.SkiftSocket, socket, skiftAddressFlag)
	}
	// Set nowhere. `--skift-socket=` emptied the flag, and what that unsets
	// down to is the default, not a socket with no path.
	if cmd.Flags().Lookup("skift-socket").Value.String() == "" {
		return cmd.Flags().Set("skift-socket", defaultSkiftSocket)
	}
	return nil
}

// ambiguousSkift is the refusal for a socket and an address mill will not
// choose between.
func ambiguousSkift(named string) error {
	return fmt.Errorf("skift is named as a socket and as an address, which may be two different skifts: %s; "+
		"keep one, or pass one of --skift-socket and --skift-address", named)
}

// bothNamed is how each rung says it set both, for the error.
var bothNamed = map[rung]string{
	rungFlag: "--skift-socket and --skift-address are both on the command line",
	rungEnv:  "$" + skiftSocketEnv + " and $" + skiftAddressEnv + " are both set",
	rungFile: "skift-socket and skift-address are both in the configuration file",
}

// settle makes keep the setting, taking the file's value when that is the
// rung it won at, and empties drop.
func settle(cmd *cobra.Command, keep, file string, at rung, drop string) error {
	if at == rungFile {
		if err := cmd.Flags().Set(keep, file); err != nil {
			return err
		}
	}
	return cmd.Flags().Set(drop, "")
}

// dialsSockets reports whether a command declares either socket flag, which
// is what makes it one the resolver applies to.
func dialsSockets(cmd *cobra.Command) bool {
	for _, key := range socketKeys {
		if cmd.Flags().Lookup(key.flag) != nil {
			return true
		}
	}
	return false
}

// resolveSockets fills in, from the configuration file, each socket flag the
// command declares, the command line left alone, and the environment says
// nothing about. It writes through the flag, so whatever variable the flag
// is bound to sees the value, and marks it set, so a second pass — `work`
// applies its file after the root has — changes nothing.
func resolveSockets(cmd *cobra.Command, config Config) error {
	if err := resolveSkift(cmd, config); err != nil {
		return err
	}
	for _, key := range socketKeys {
		value := config.Socket
		if key.flag != "socket" || value == "" || !unset(cmd, key.flag) || os.Getenv(key.env) != "" {
			continue
		}
		if err := cmd.Flags().Set(key.flag, value); err != nil {
			return err
		}
	}
	return nil
}

// applySocketConfig is the root's pre-run: for a command that dials, read
// the configuration file — the one --config names when the command declares
// it, else the default location — and resolve its sockets from it. A file
// that is not there says nothing, here as everywhere the file is read;
// whether a named file that is missing is refused stays each command's own
// decision (checkNamedConfig), because `doctor` is run against a file that
// is not there on purpose and a worker is not.
func applySocketConfig(cmd *cobra.Command, _ []string) error {
	if !dialsSockets(cmd) {
		return nil
	}
	path := defaultConfigPath()
	if flag := cmd.Flags().Lookup("config"); flag != nil {
		path = flag.Value.String()
	}
	config, err := LoadConfig(path)
	if err != nil {
		return err
	}
	return resolveSockets(cmd, config)
}
