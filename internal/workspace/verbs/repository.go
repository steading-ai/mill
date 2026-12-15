package verbs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/steading-ai/mill/internal/workspace"
)

// repositoryConfig is the whole of the repository configuration a verb's git
// reads. Automatic maintenance is off because git detaches it, and the
// directory this file is in goes when the verb returns.
const repositoryConfig = `[core]
	repositoryformatversion = 1
	bare = false
	logallrefupdates = true
	ignorecase = %t
	precomposeunicode = %t
[gc]
	auto = 0
[maintenance]
	auto = false
[extensions]
	objectformat = %s
`

// nestedGit is the git that git itself runs for its subcommands. To see
// whether a submodule is dirty git runs `git status` inside it, under the
// submodule's own config, whatever the parent's says. Such a child has
// GIT_DIR=.git and no GIT_COMMON_DIR, which [Host.repository] gives every other;
// it answers nothing, which git reads as a clean submodule.
const nestedGit = `#!/bin/sh
if [ -z "$GIT_COMMON_DIR" ] && [ "$GIT_DIR" = .git ]; then exit 0; fi
exec %s "$@"
`

// sharedData are the parts of a checkout's .git a verb works on, linked into
// the mill's own common directory. They are history, refs and ignore rules:
// nothing here names a program or a server. config, hooks, remotes and
// branches do, and are left out.
var sharedData = []string{"objects", "refs", "packed-refs", "logs", "info", "shallow"}

// repository makes a git common directory of the mill's own over checkout, and
// returns the environment that points git at it.
//
// The session writes the checkout, .git/config with it, and git has no switch
// to ignore a repository's own config: one line there can send a push, and
// the credential with it, to another server, or name a program git runs. git
// reads that file from the common directory, though, the half of a repository
// that linked worktrees share (gitrepository-layout(5)). So the verbs use the
// checkout's .git for what is the worktree's — HEAD, the index, a merge in
// progress — and take the rest from a directory with the mill's config in it.
// A key git gains tomorrow is ignored like the rest.
//
// The directory is made beside the checkout, where no machine binds it, and
// lasts for one command.
func (h Host) repository(ctx context.Context, checkout string) (env map[string]string, remove func(), err error) {
	programs, err := execPath(ctx, h.binary())
	if err != nil {
		return nil, nil, err
	}
	common, err := os.MkdirTemp(filepath.Dir(checkout), ".mill-git-")
	if err != nil {
		return nil, nil, fmt.Errorf("workspace: git directory for %s: %w", checkout, err)
	}
	remove = func() { _ = os.RemoveAll(common) }
	gitDir := filepath.Join(checkout, ".git")
	if err := fillRepository(common, gitDir, programs); err != nil {
		remove()
		return nil, nil, fmt.Errorf("workspace: git directory for %s: %w", checkout, err)
	}
	return map[string]string{
		"GIT_DIR":        gitDir,
		"GIT_COMMON_DIR": common,
		"GIT_WORK_TREE":  checkout,
		"GIT_EXEC_PATH":  filepath.Join(common, "exec"),
		"PATH":           os.Getenv("PATH") + string(filepath.ListSeparator) + programs,
	}, remove, nil
}

func fillRepository(common, gitDir, programs string) error {
	// What `git clone` probes for and writes down: a filesystem that folds
	// case finds config under another spelling.
	_, probe := os.Lstat(filepath.Join(gitDir, "CoNfIg"))
	config := fmt.Sprintf(repositoryConfig, probe == nil, runtime.GOOS == "darwin", objectFormat(gitDir))
	if err := os.WriteFile(filepath.Join(common, "config"), []byte(config), 0o600); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(common, "exec"), 0o700); err != nil {
		return err
	}
	git := "'" + strings.ReplaceAll(filepath.Join(programs, "git"), "'", `'\''`) + "'"
	if err := os.WriteFile(filepath.Join(common, "exec", "git"), []byte(fmt.Sprintf(nestedGit, git)), 0o700); err != nil { //nolint:gosec // a program, meant to run
		return err
	}
	for _, name := range sharedData {
		target := filepath.Join(gitDir, name)
		// What is missing stays missing, but for packed-refs: git that packs
		// refs must create it in the checkout, not here.
		if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) && name != "packed-refs" {
			continue
		}
		if err := os.Symlink(target, filepath.Join(common, name)); err != nil {
			return err
		}
	}
	return nil
}

var sha256Format = regexp.MustCompile(`(?mi)^\s*objectformat\s*=\s*"?sha256"?\s*$`)

// objectFormat is the hash a checkout's objects are named by, the one thing
// read from its config: git cannot read the objects without it, and all the
// session can choose is which of the two it is.
func objectFormat(gitDir string) string {
	const limit = 1 << 20
	// Not blocking, because the session may have put a pipe there.
	file, err := os.OpenFile(filepath.Join(gitDir, "config"), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "sha1"
	}
	defer func() { _ = file.Close() }()
	if stat, err := file.Stat(); err != nil || !stat.Mode().IsRegular() {
		return "sha1"
	}
	content, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil || !sha256Format.Match(content) {
		return "sha1"
	}
	return "sha256"
}

// execPaths holds each git binary's answer to [execPath].
var execPaths sync.Map

// execPath is where a git binary keeps its own programs. The answer is the
// installation's, so it is asked once.
func execPath(ctx context.Context, binary string) (string, error) {
	if known, ok := execPaths.Load(binary); ok {
		return known.(string), nil
	}
	process, err := workspace.Spawner{Floor: []string{}}.Exec(ctx, workspace.Command{
		Path: binary,
		Args: []string{"--exec-path"},
		Env:  map[string]string{"PATH": os.Getenv("PATH")},
	})
	if err != nil {
		return "", fmt.Errorf("workspace: git --exec-path: %w", err)
	}
	_ = process.Stdin.Close()
	out, err := io.ReadAll(process.Stdout)
	if result := process.Wait(); err == nil && result.Status != 0 {
		err = fmt.Errorf("exited %d", result.Status)
	}
	if err != nil {
		return "", fmt.Errorf("workspace: git --exec-path: %w", err)
	}
	path := strings.TrimSpace(string(out))
	execPaths.Store(binary, path)
	return path, nil
}
