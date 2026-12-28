package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// The configuration file.
//
// A worker's settings are the long tail of a systemd ExecStart line: which
// projects, which labels, where skift's socket is, where workspaces go.
// Putting them in a file keeps the unit one line and lets an operator change
// what the mill works on without editing a unit and reloading systemd.
//
// A flag always wins. The file is only consulted for a flag the command line
// did not set, so `mill work --concurrency 2` means two whatever the file
// says, and `mill work` alone means whatever the file says. A missing file
// is not an error: every setting in it has a default.

// configEnv names the file, for a unit that would rather set an environment
// variable than pass a flag.
const configEnv = "MILL_CONFIG"

// Config is the settings a file may carry. The keys are the long flag
// names, so the file and the command line say the same words — with one
// exception, `env_mode`, which is spelled the way the deployment that sets
// it spells it.
type Config struct {
	Socket      string `yaml:"socket"`
	SkiftSocket string `yaml:"skift-socket"`
	// SkiftAddress is the http(s) address of a skift on another host, the
	// way skift's own `address` key is. It and skift-socket are two ways to
	// say one thing, and the higher source of the two wins (sockets.go).
	SkiftAddress string   `yaml:"skift-address"`
	Projects     []string `yaml:"project"`
	Labels       []string `yaml:"label"`
	Concurrency  int      `yaml:"concurrency"`
	// TTL and Heartbeat are durations as `time.ParseDuration` reads them.
	// A host that sleeps — a laptop with its lid closed — freezes the
	// worker past its lease, and every run it held is fenced on wake, so a
	// deployment on such a host asks for the longest TTL skift allows.
	TTL         string `yaml:"ttl"`
	Heartbeat   string `yaml:"heartbeat"`
	Workflow    string `yaml:"workflow"`
	Tier        string `yaml:"tier"`
	WorkflowDir string `yaml:"workflow-dir"`
	// WorkflowsRoot is the directory of workflow subdirectories `mill serve`
	// pushes to the store at every start, and again whenever one's content
	// changes — see docs/architecture.md §"Deployment". Empty pushes nothing,
	// the way a missing config file changes nothing.
	WorkflowsRoot string `yaml:"workflows-root"`
	Sidecar       string `yaml:"sidecar"`
	Origin        string `yaml:"origin"`
	Ref           string `yaml:"ref"`
	// Forge names the adapter every project's repository is delivered
	// through, `github` or `gitlab`; empty leaves it to the repository's
	// host. A value that names no adapter stops the worker at startup.
	Forge        string `yaml:"forge"`
	Identity     string `yaml:"identity"`
	Name         string `yaml:"name"`
	WorkspaceDir string `yaml:"workspace-dir"`
	Workspace    string `yaml:"workspace"`
	SandboxRoot  string `yaml:"sandbox-root"`
	// The machine backend's images (docs/sandbox.md §Images): where the
	// subvolumes are, which Harbor they come from, a pin that stands in
	// for `latest`, how long a derived build may take, and how long an
	// unbooted image lives. `base-image` is a tag or a digest.
	MachinesDir      string `yaml:"machines-dir"`
	ImageRegistry    string `yaml:"image-registry"`
	ImageRepository  string `yaml:"image-repository"`
	BaseImage        string `yaml:"base-image"`
	ImageBuildBudget string `yaml:"image-build-budget"`
	ImageExpiry      string `yaml:"image-expiry"`
	// The cache lineages (docs/sandbox.md §Caching, §Eviction): the size
	// estimate past which a global lineage is reset at promotion — for
	// all of them, and per lineage name — and past which a repo-scoped one
	// is flagged, sizes such as `20G`; how long a repo lineage goes
	// unrestored before eviction deletes it, a window such as `30d`; and
	// the free-space watermarks eviction starts below and stops above,
	// each a share such as `10%` or a size such as `50G`.
	CacheGlobalCap     string            `yaml:"cache-global-cap"`
	CacheGlobalCaps    map[string]string `yaml:"cache-global-caps"`
	CacheRepoCap       string            `yaml:"cache-repo-cap"`
	CacheExpiry        string            `yaml:"cache-expiry"`
	CacheHighWatermark string            `yaml:"cache-high-watermark"`
	CacheLowWatermark  string            `yaml:"cache-low-watermark"`
	// Retention and RetentionProjects are the deployment default and the
	// per-project override for how long a sealed attempt's twin and frame
	// are kept (docs/activity.md §Lifecycle "Retention"): `keep` (or empty,
	// its equivalent) or a comma-separated `twin_days=N`/`compact_days=N`
	// pair, parsed by run.ParsePolicy.
	Retention         string            `yaml:"retention"`
	RetentionProjects map[string]string `yaml:"retention-projects"`
	// The machine backend's host facts (docs/sandbox.md §Provision,
	// §Network, §"Skill mount"): the worker's skill directory bound
	// read-only into every machine, the run-state directory the socket
	// directories are made under, and the proxy every machine leaves
	// through and what bypasses it. Each has the default homestead fixes
	// on `core`.
	SkillDir string `yaml:"skill-dir"`
	// SidecarDir is where the worker materialises this binary's sidecar,
	// bound read-only into every machine beside the skill (docs/sandbox.md
	// §"Skill mount"). It defaults, like the skill, to the worker's share
	// root, the one the helper's policy admits.
	SidecarDir string `yaml:"sidecar-dir"`
	// WorkflowCopyDir is where the worker materialises the workflow
	// directory it loaded from, bound read-only into every machine so a
	// check step's scripts are there (docs/sandbox.md §"Skill mount"). It
	// defaults, like the skill, to the worker's share root.
	WorkflowCopyDir string `yaml:"workflow-copy-dir"`
	RunStateDir     string `yaml:"run-state-dir"`
	Proxy           string `yaml:"proxy"`
	NoProxy         string `yaml:"no-proxy"`
	// Nesting (docs/sandbox.md §Self-hosting): the repositories whose
	// `[machine].nested` request is granted, each by its path on the forge
	// (`wellspring/mill`) or its origin URL, and the skift checkout the
	// run loop's own database specs find through MILL_SKIFT_REPO — read
	// directly by the local backend, or bound read-only at a fixed path
	// for a nested machine. Spelled with underscores the way env_mode is:
	// a deployment writes them.
	NestedRepos   []string `yaml:"nested_repos"`
	SkiftCheckout string   `yaml:"skift_checkout"`
	// The reconciliation sweep (docs/sandbox.md §"External state"): the
	// forge group the acceptance suite makes its scratch projects in, by
	// path or numeric id, and how old a scratch project must be before the
	// worker sweeps it. An empty namespace sweeps no forge; the budget
	// defaults to the suite's own timeout.
	ScratchNamespace string `yaml:"scratch-namespace"`
	ScratchBudget    string `yaml:"scratch-budget"`
	LogDir           string `yaml:"log-dir"`
	EnvMode          string `yaml:"env_mode"`
	// NotifyCommand is spelled the way env_mode is, for the same reason: a
	// deployment sets it, and a deployment spells it with an underscore.
	NotifyCommand string `yaml:"notify_command"`
	// ClaimCommand is run before each claim and says whether to make it
	// (docs/tools.md §Configuration).
	ClaimCommand string `yaml:"claim_command"`
	Work         bool   `yaml:"work"`
	// The credential gateway (docs/sandbox.md §Credentials). Gateway turns
	// it on; the rest name where it listens, what it forwards to, and the
	// file holding the credential it presents upstream.
	Gateway             bool   `yaml:"gateway"`
	GatewayListen       string `yaml:"gateway-listen"`
	GatewayUpstream     string `yaml:"gateway-upstream"`
	ModelCredentialFile string `yaml:"model-credential-file"`
	// ModelCredentialMinted is the date, YYYY-MM-DD, the subscription
	// credential was minted, which `mill doctor` warns from at eleven
	// months. Spelled the way env_mode is: a deployment writes it.
	ModelCredentialMinted string `yaml:"model_credential_minted"`
	// McpServers are the MCP servers this host mounts into a skill step's
	// session, by name (docs/tools.md §Configuration). A server with
	// `global: true` is mounted on every step regardless of what the step's
	// options ask for; the rest are mounted only when a step's `mcp` option
	// names them. File-only: a map has no flag spelling.
	McpServers map[string]McpServerConfig `yaml:"mcp-servers"`
	// Rates is the rate table mill applies at query time to price a usage
	// total (docs/ledger.md §usage), by resolved model id. Empty falls back
	// to the packaged default at defaultRatesPath. File-only: a map has no
	// flag spelling.
	Rates map[string]RateConfig `yaml:"rates"`
}

// McpServerConfig is one host-configured MCP server: what to spawn, and
// whether it is mounted on every step or only the ones that ask for it by
// name.
type McpServerConfig struct {
	Command string            `yaml:"command"`
	Args    []string          `yaml:"args"`
	Env     map[string]string `yaml:"env"`
	Global  bool              `yaml:"global"`
}

// RateConfig is one model's cost, in dollars per million tokens, split by
// how a token was spent.
type RateConfig struct {
	Input      float64 `yaml:"input"`
	Output     float64 `yaml:"output"`
	CacheRead  float64 `yaml:"cache_read"`
	CacheWrite float64 `yaml:"cache_write"`
}

// systemConfigPath is where the package installs the file (packaging/nfpm.yaml), for
// a host that runs mill from a system unit rather than an account.
const systemConfigPath = "/etc/mill/config.yaml"

// defaultRatesPath is where the package installs the default rate table
// (packaging/nfpm.yaml), loaded by loadRates when the config names no
// `rates` of its own.
const defaultRatesPath = "/usr/share/mill/rates.yaml"

// defaultConfigPath is where the file lives when nothing names one:
// $MILL_CONFIG; else the account's own, under $XDG_CONFIG_HOME or
// ~/.config; else the system's, when the account has none and the package
// installed one. The account's wins so an operator's file is never
// shadowed by the package's; the system's is found so `mill doctor` on a
// packaged host reads the settings the service runs with.
func defaultConfigPath() string {
	if path := os.Getenv(configEnv); path != "" {
		return path
	}
	return configPath(userConfigPath(), systemConfigPath)
}

// userConfigPath is the account's own file, whether or not it exists.
func userConfigPath() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "mill", "config.yaml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "mill", "config.yaml")
}

// configPath picks between the account's file and the system's: the
// account's when it exists or the system's does not, so a host with neither
// still reports the account's path as the place a file would be read from.
func configPath(user, system string) string {
	if user != "" {
		if _, err := os.Stat(user); err == nil {
			return user
		}
	}
	if _, err := os.Stat(system); err == nil {
		return system
	}
	return user
}

// LoadConfig reads the file at path. A path that does not exist yields the
// zero config and no error; a path that exists and does not parse is an
// error, because a worker started with settings nobody can read is worse
// than one that refuses to start.
func LoadConfig(path string) (Config, error) {
	var config Config
	if path == "" {
		return config, nil
	}
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return config, nil
	}
	if err != nil {
		return config, fmt.Errorf("mill: read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(body, &config); err != nil {
		return config, fmt.Errorf("mill: %s: %w", path, err)
	}
	return config, nil
}

// loadRates is the rate table a worker prices usage with: configured's own
// `rates:` key when it names one, else packagedPath's — a file dedicated to
// rates alone, keyed by model at its top level with no wrapping key
// (defaultRatesPath in production; parametrized here so a fixture can stand
// in for it). A packagedPath that does not exist yields an empty table and
// no error, the same "absent is not malformed" rule LoadConfig follows for
// the main file; a packagedPath that exists and does not parse is an error.
func loadRates(configured map[string]RateConfig, packagedPath string) (map[string]RateConfig, error) {
	if len(configured) > 0 {
		return configured, nil
	}
	body, err := os.ReadFile(packagedPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mill: read %s: %w", packagedPath, err)
	}
	var packaged map[string]RateConfig
	if err := yaml.Unmarshal(body, &packaged); err != nil {
		return nil, fmt.Errorf("mill: %s: %w", packagedPath, err)
	}
	return packaged, nil
}

// claimsFrom is a worker's claim filter in words, the way `doctor` and
// `status` report it: an empty project filter claims from every project the
// worker's principal may read, and a configured one claims only from it. A
// non-empty label filter is appended, since a node outside it is never
// claimed either.
func claimsFrom(projects, labels []string) string {
	text := "every project"
	if len(projects) > 0 {
		text = strings.Join(projects, ", ")
	}
	if len(labels) > 0 {
		text += ", label " + strings.Join(labels, ", ")
	}
	return text
}

// deploymentConfig is the deployment's own configuration file, for a caller
// with no flag of its own to read a setting from. A file that does not parse
// yields the zero config rather than an error: the caller is `mill mcp`'s
// doctor tool, and a probe that cannot be configured reports that it is not
// configured.
func deploymentConfig() Config {
	config, err := LoadConfig(defaultConfigPath())
	if err != nil {
		return Config{}
	}
	return config
}

// unset reports whether the command line left a flag alone, which is the
// only case the file speaks to. A flag the command does not declare is not
// unset: there is nothing for the file to fill.
func unset(cmd *cobra.Command, name string) bool {
	flag := cmd.Flags().Lookup(name)
	return flag != nil && !flag.Changed
}

// changed reports whether the command line set a flag the command declares.
func changed(cmd *cobra.Command, name string) bool {
	flag := cmd.Flags().Lookup(name)
	return flag != nil && flag.Changed
}

// checkNamedConfig refuses a configuration file the operator named and that
// is not there.
//
// The default location is a place to look rather than an instruction:
// nothing named it, every setting in it has a default, and a mill with no
// file at all is a working mill. A path given as --config or as $MILL_CONFIG
// is the opposite. Reading it as an empty file starts a worker on defaults
// nobody asked for — the projects, the socket and the credential all falling
// back to whatever the environment happens to hold, which for a worker means
// claiming from a project the operator never named. A typo is a mistake, not
// a default.
func checkNamedConfig(cmd *cobra.Command, path string) error {
	if path == "" || (!changed(cmd, "config") && os.Getenv(configEnv) == "") {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("mill: configuration file %s does not exist; "+
				"name one that does with --config or $%s, or name none and run on the defaults", path, configEnv)
		}
		return fmt.Errorf("mill: %s: %w", path, err)
	}
	return nil
}

// configKey is one key of the file as the worker reads it: the key as the
// file spells it, and the flag it stands in for. A key with no flag is the
// machine backend's, which the file alone sets whenever it is read.
type configKey struct {
	key  string
	flag string
}

// configKeys is every key applyConfig and the socket resolver read. A
// command honours one when it reads the file at all — it declares --config —
// and declares the key's flag, or the key has none; the two socket keys any
// command that declares their flag honours (sockets.go). configKeyTable
// renders that per command and docs/tools.md §Configuration carries the
// rendering. The order is the Config struct's.
var configKeys = []configKey{
	{"socket", "socket"},
	{"skift-socket", "skift-socket"},
	{"skift-address", "skift-address"},
	{"project", "project"},
	{"label", "label"},
	{"concurrency", "concurrency"},
	{"ttl", "ttl"},
	{"heartbeat", "heartbeat"},
	{"workflow", "workflow"},
	{"tier", "tier"},
	{"workflow-dir", "workflow-dir"},
	{"workflows-root", "workflows-root"},
	{"sidecar", "sidecar"},
	{"origin", "origin"},
	{"ref", "ref"},
	{"forge", "forge"},
	{"identity", "identity"},
	{"name", "name"},
	{"workspace-dir", "workspace-dir"},
	{"workspace", "workspace"},
	{"sandbox-root", "sandbox-root"},
	{"machines-dir", ""},
	{"image-registry", ""},
	{"image-repository", ""},
	{"base-image", ""},
	{"image-build-budget", ""},
	{"image-expiry", ""},
	{"cache-global-cap", ""},
	{"cache-global-caps", ""},
	{"cache-repo-cap", ""},
	{"cache-expiry", ""},
	{"cache-high-watermark", ""},
	{"cache-low-watermark", ""},
	{"retention", ""},
	{"retention-projects", ""},
	{"skill-dir", ""},
	{"sidecar-dir", ""},
	{"workflow-copy-dir", ""},
	{"run-state-dir", ""},
	{"proxy", ""},
	{"no-proxy", ""},
	{"nested_repos", ""},
	{"skift_checkout", ""},
	{"scratch-namespace", ""},
	{"scratch-budget", ""},
	{"log-dir", "log-dir"},
	{"env_mode", "env-mode"},
	{"notify_command", "notify-command"},
	{"claim_command", "claim-command"},
	{"gateway", "gateway"},
	{"gateway-listen", "gateway-listen"},
	{"gateway-upstream", "gateway-upstream"},
	{"model-credential-file", "model-credential-file"},
	{"mcp-servers", ""},
	{"rates", ""},
}

// unreadKeys are the file's keys no worker reads: `work` is parsed and
// used by nothing, and `model_credential_minted` is `mill doctor`'s. They
// are listed so the table shows them as what they are rather than leaving
// them out.
var unreadKeys = []string{"work", "model_credential_minted"}

// honoursKey reports whether a command reads key from the file. The socket
// keys are read by every command that declares their flag, through the
// root's resolver (sockets.go), whether or not it declares --config. Every
// other key needs the command to read the file at all — it declares
// --config — and to declare the key's flag, the one the file's value fills
// when the command line leaves it alone, or the key has none.
func honoursKey(cmd *cobra.Command, key configKey) bool {
	if isSocketKey(key.key) {
		return cmd.Flags().Lookup(key.flag) != nil
	}
	if cmd.Flags().Lookup("config") == nil {
		return false
	}
	return key.flag == "" || cmd.Flags().Lookup(key.flag) != nil
}

// isSocketKey reports whether key is one the socket resolver reads.
func isSocketKey(key string) bool {
	if key == skiftAddressFlag {
		return true
	}
	for _, socket := range socketKeys {
		if socket.flag == key {
			return true
		}
	}
	return false
}

// configKeyTable renders which of the file's keys each of `run`, `work`
// and `serve` honours, as the Markdown table docs/tools.md carries. The
// columns are the commands as an operator invokes them; `serve` reads the
// file only with --work, which is what its column says.
func configKeyTable(root *cobra.Command) string {
	columns := []struct{ heading, name string }{
		{"`run`", "run"}, {"`work`", "work"}, {"`serve --work`", "serve"},
	}
	var b strings.Builder
	b.WriteString("| Key |")
	for _, column := range columns {
		b.WriteString(" " + column.heading + " |")
	}
	b.WriteString("\n|---|")
	for range columns {
		b.WriteString("---|")
	}
	b.WriteString("\n")
	row := func(key string, honours func(*cobra.Command) bool) {
		b.WriteString("| `" + key + "` |")
		for _, column := range columns {
			cmd, _, err := root.Find([]string{column.name})
			if err == nil && honours(cmd) {
				b.WriteString(" yes |")
			} else {
				b.WriteString(" |")
			}
		}
		b.WriteString("\n")
	}
	for _, key := range configKeys {
		row(key.key, func(cmd *cobra.Command) bool { return honoursKey(cmd, key) })
	}
	for _, key := range unreadKeys {
		row(key, func(*cobra.Command) bool { return false })
	}
	return b.String()
}
