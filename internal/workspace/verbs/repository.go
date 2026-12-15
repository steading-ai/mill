package verbs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/steading-ai/mill/internal/workspace"
)

// repository is the mill's own repository over a run's checkout, and the only
// one a verb's git is ever pointed at.
//
// The session writes the checkout, `.git` with it, while the verbs run. Git
// trusts a repository it is run in: it obeys the config, follows a link at
// any name it reads or writes, borrows objects from wherever alternates says,
// and believes refs, grafts and replacements about what history is. So git
// never runs in the checkout. The mill copies in what a verb needs, through
// [workspace.Tree], which no link leads out of; git works on the copy, which
// the session cannot reach; and what git changed is copied back the same way.
//
// What is copied in is a list, not `.git` less some exceptions: HEAD, the
// branches, the index, the objects (each under the name its content has, see
// takeObjects), a merge in progress and the ignore rules. Where history stops
// in a shallow checkout is checked against the objects (takeShallow). The remote-tracking
// refs are the mill's own, written by [Host.Clone] and by fetches from the
// forge, which is what makes them say what the forge has ([Verbs.signed]).
//
// It lives beside the checkout, where no machine binds it, for as long as the
// run's directory does. Only its objects, remote-tracking refs and shallow
// file matter from one verb to the next, and one that is missing is made
// again. What it holds is never what the checkout is taken to have: giveBack
// decides that from the checkout itself.
type repository struct {
	host     Host
	checkout string
	theirs   workspace.Tree
	// dir holds `git`, the repository; `tree`, its work tree, apart from it
	// so no path in the one names the other; `exec` and `lock`.
	dir  string
	git  workspace.Tree
	tree workspace.Tree
	lock *os.File
	env  map[string]string
	// cloned is a checkout no session has run in yet ([Host.openRepository]).
	cloned bool
	// need is how much of the checkout was copied in.
	need use

	// taken are the files of the checkout's .git as they were copied in, nil
	// for one that was not there, and heads its branches.
	taken map[string][]byte
	heads map[string]string
	// The work tree as it was copied in, for giveBack.
	files map[string]fs.FileInfo
}

// use is how much of the checkout a verb needs.
type use int

const (
	// history is HEAD, the branches and the objects.
	history use = iota
	// files is the index and the work tree as well.
	files
	// changes is files, for a verb that ends in giveBack.
	changes
)

// repositoryConfig is added to what `git init` wrote. The index comes from
// the checkout and its stat data with it, of which only size and time hold
// for a copy. Nothing is tidied behind a verb's back.
const repositoryConfig = `[core]
	checkStat = minimal
	trustctime = false
	logAllRefUpdates = true
[gc]
	auto = 0
[maintenance]
	auto = false
`

// nestedGit is the git that git itself runs for its subcommands. To see
// whether a submodule is dirty git runs `git status` inside it, with
// GIT_DIR=.git. The submodule's objects are not copied, so it answers
// nothing, which git reads as clean.
const nestedGit = `#!/bin/sh
if [ "$GIT_DIR" = .git ]; then exit 0; fi
exec %s "$@"
`

// stateFiles are the files of .git a verb reads, besides refs and objects,
// and stateGiven those of them it may change.
var (
	stateGiven = []string{
		"HEAD", "ORIG_HEAD", "MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "SQUASH_MSG", "CHERRY_PICK_HEAD", "REVERT_HEAD",
	}
	stateFiles = append([]string{"index", "info/exclude", "info/attributes"}, stateGiven...)
)

// open copies the checkout in. The repository is the caller's alone until it
// is closed.
func (h Host) open(ctx context.Context, checkout string, need use) (*repository, error) {
	return h.openRepository(ctx, checkout, need, false)
}

// openRepository is open, for a checkout git has just cloned when cloned is
// set: no session has run in it, so its packs are git's own and are copied
// as they are instead of indexed again.
func (h Host) openRepository(ctx context.Context, checkout string, need use, cloned bool) (_ *repository, err error) {
	checkout = filepath.Clean(checkout)
	r := &repository{host: h, checkout: checkout, cloned: cloned, need: need,
		dir: filepath.Join(filepath.Dir(checkout), ".mill-"+filepath.Base(checkout))}
	defer func() {
		if err != nil {
			r.close()
			err = fmt.Errorf("workspace: the checkout at %s: %w", checkout, err)
		}
	}()
	if r.theirs, err = workspace.OpenTree(checkout); err != nil {
		return nil, err
	}
	if info, err := r.theirs.Lstat(".git"); err != nil || !info.IsDir() {
		return nil, errors.New("not a git repository: .git is not a directory")
	}
	if err := r.prepare(ctx); err != nil {
		return nil, err
	}
	if err := r.unlock(); err != nil {
		return nil, err
	}
	// Refs and the index before the objects they name.
	if err := r.takeState(need != history); err != nil {
		return nil, err
	}
	if err := r.takeObjects(ctx); err != nil {
		return nil, err
	}
	if err := r.takeShallow(ctx); err != nil {
		return nil, err
	}
	if need != history {
		if err := r.takeFiles(ctx); err != nil {
			return nil, err
		}
	}
	if need == changes {
		if err := r.mark(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *repository) close() {
	for _, tree := range []workspace.Tree{r.theirs, r.git, r.tree} {
		if tree.Root != nil {
			_ = tree.Close()
		}
	}
	if r.lock != nil {
		_ = r.lock.Close()
	}
}

// run runs git in the repository, as the verb's own activity.
func (r *repository) run(ctx context.Context, extra map[string]string, args ...string) (string, error) {
	return r.host.run(ctx, filepath.Join(r.dir, "tree"), r.env, extra, args...)
}

// Run is run, for a forge to push through ([forge.Git]).
func (r *repository) Run(ctx context.Context, extra map[string]string, args ...string) (string, error) {
	return r.run(ctx, extra, args...)
}

// prepare locks the repository, makes it if it is not there, and clears what
// an earlier verb left but for what outlives one.
func (r *repository) prepare(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Join(r.dir, "tree"), 0o700); err != nil {
		return err
	}
	var err error
	if r.lock, err = lockFile(ctx, filepath.Join(r.dir, "lock")); err != nil {
		return err
	}
	gitDir := filepath.Join(r.dir, "git")
	if _, err := os.Lstat(gitDir); errors.Is(err, fs.ErrNotExist) {
		if err := r.create(ctx, gitDir); err != nil {
			return err
		}
	}
	if r.git, err = workspace.OpenTree(gitDir); err != nil {
		return err
	}
	if r.tree, err = workspace.OpenTree(filepath.Join(r.dir, "tree")); err != nil {
		return err
	}
	entries, err := r.git.ReadDir(".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "config", "objects", "refs", "packed-refs", "index", "shallow":
		default:
			if err := r.git.RemoveAll(entry.Name()); err != nil {
				return err
			}
		}
	}
	// A git that was killed leaves its locks.
	if err := filepath.WalkDir(filepath.Join(gitDir, "refs"), func(name string, _ fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(name, ".lock") {
			err = os.Remove(name)
		}
		return err
	}); err != nil {
		return err
	}

	programs, err := r.host.execPath(ctx)
	if err != nil {
		return err
	}
	exec := filepath.Join(r.dir, "exec")
	if err := os.MkdirAll(exec, 0o700); err != nil {
		return err
	}
	git := "'" + strings.ReplaceAll(filepath.Join(programs, "git"), "'", `'\''`) + "'"
	if err := os.WriteFile(filepath.Join(exec, "git"), []byte(fmt.Sprintf(nestedGit, git)), 0o700); err != nil { //nolint:gosec // a program, meant to run
		return err
	}
	r.env = map[string]string{
		"GIT_DIR":            gitDir,
		"GIT_WORK_TREE":      filepath.Join(r.dir, "tree"),
		"GIT_EXEC_PATH":      exec,
		"GIT_OPTIONAL_LOCKS": "0",
		"PATH":               os.Getenv("PATH") + string(filepath.ListSeparator) + programs,
	}
	return nil
}

// create makes an empty repository at gitDir, all of it or none.
func (r *repository) create(ctx context.Context, gitDir string) error {
	fresh := filepath.Join(r.dir, "new")
	if err := os.RemoveAll(fresh); err != nil {
		return err
	}
	if _, err := r.host.quiet(ctx, r.dir, map[string]string{"GIT_DEFAULT_REF_FORMAT": "files"}, nil,
		"init", "--quiet", "--template=", "--initial-branch=mill", "--object-format="+objectFormat(r.theirs), fresh); err != nil {
		return err
	}
	config, err := os.OpenFile(filepath.Join(fresh, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // the mill's own directory
	if err != nil {
		return err
	}
	_, err = config.WriteString(repositoryConfig)
	if err := errors.Join(err, config.Close()); err != nil {
		return err
	}
	return os.Rename(filepath.Join(fresh, ".git"), gitDir)
}

// lockFile takes an exclusive lock, which goes with the file's closing.
func lockFile(ctx context.Context, name string) (*os.File, error) {
	file, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the mill's own directory
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", name, err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

var (
	objectName   = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	sha256Format = regexp.MustCompile(`(?mi)^\s*objectformat\s*=\s*"?sha256"?\s*$`)
)

// objectFormat is the hash a checkout's objects are named by, the one thing
// read from its config, once: all it can choose is which of the two it is.
func objectFormat(checkout workspace.Tree) string {
	config, err := checkout.ReadFile(".git/config")
	if err != nil || !sha256Format.Match(config) {
		return "sha1"
	}
	return "sha256"
}

// readIn reads a file of a repository, nil when there is none.
func readIn(tree workspace.Tree, name string) ([]byte, error) {
	content, err := tree.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil && content == nil {
		content = []byte{}
	}
	return content, err
}

// refsIn are the refs under a prefix in the repository at gitDir, by name.
// One that names no object, a symbolic one above all, is left out.
func refsIn(tree workspace.Tree, gitDir, prefix string) (map[string]string, error) {
	refs := map[string]string{}
	packed, err := readIn(tree, path.Join(gitDir, "packed-refs"))
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(packed), "\n") {
		object, name, _ := strings.Cut(line, " ")
		if objectName.MatchString(object) && strings.HasPrefix(name, prefix+"/") && plainPath(name) {
			refs[name] = object
		}
	}
	var walk func(name string) error
	walk = func(name string) error {
		entries, err := tree.ReadDir(path.Join(gitDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := path.Join(name, entry.Name())
			if entry.IsDir() {
				if err := walk(name); err != nil {
					return err
				}
				continue
			}
			content, err := readIn(tree, path.Join(gitDir, name))
			if err != nil {
				return err
			}
			if object := strings.TrimSpace(string(content)); objectName.MatchString(object) && !strings.HasSuffix(name, ".lock") {
				refs[name] = object
			}
		}
		return nil
	}
	return refs, walk(prefix)
}

// plainPath reports whether a path names something below where it starts, in
// the one way git writes such a path.
func plainPath(name string) bool {
	return name == path.Clean(name) && name != "." && filepath.IsLocal(name)
}

// takeState copies in HEAD, the branches and the rest of what .git says about
// the checkout as it stands, with the index when it is wanted.
func (r *repository) takeState(index bool) (err error) {
	r.taken = map[string][]byte{}
	for _, name := range stateFiles {
		if name == "index" && !index {
			continue
		}
		content, err := readIn(r.theirs, ".git/"+name)
		if err != nil {
			return err
		}
		r.taken[name] = content
		if content == nil {
			err = r.git.RemoveAll(name)
		} else {
			err = errors.Join(r.git.MkdirAll(path.Dir(name), 0o700), r.git.WriteFile(name, content, 0o600))
		}
		if err != nil {
			return err
		}
	}
	// Git tells an entry that may have changed since the index was written by
	// the index's own time.
	if r.taken["index"] != nil {
		info, err := r.theirs.Stat(".git/index")
		if err != nil {
			return err
		}
		if err := r.git.Chtimes("index", info.ModTime(), info.ModTime()); err != nil {
			return err
		}
	}

	if r.heads, err = refsIn(r.theirs, ".git", "refs/heads"); err != nil {
		return err
	}
	if err := r.git.RemoveAll("refs/heads"); err != nil {
		return err
	}
	if err := r.git.MkdirAll("refs/heads", 0o700); err != nil {
		return err
	}
	for name, object := range r.heads {
		if err := r.git.MkdirAll(path.Dir(name), 0o700); err != nil {
			return err
		}
		if err := r.git.WriteFile(name, []byte(object+"\n"), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// trust makes the checkout's remote-tracking refs the repository's own, and
// notes where it was cloned from. It is for a checkout no session has written
// to yet.
func (r *repository) trust(ctx context.Context, origin string) error {
	if _, err := r.host.quiet(ctx, r.dir, r.env, nil, "config", originKey, origin); err != nil {
		return err
	}
	remotes, err := refsIn(r.theirs, ".git", "refs/remotes")
	if err != nil {
		return err
	}
	var packed strings.Builder
	for _, name := range slices.Sorted(maps.Keys(remotes)) {
		packed.WriteString(remotes[name] + " " + name + "\n")
	}
	return r.git.WriteFile("packed-refs", []byte(packed.String()), 0o600)
}

// originKey is where the repository's own config says what it was cloned from.
const originKey = "mill.origin"

// origin is what the checkout was cloned from, empty when the mill did not
// keep it: the run is older than the repository.
func (r *repository) origin(ctx context.Context) (string, error) {
	out, err := r.host.quiet(ctx, r.dir, r.env, nil, "config", "--default", "", "--get", originKey)
	return strings.TrimSpace(out), err
}

// listLimit is how long git may take to list a checkout's files: well under a
// second for 20,000 of them.
var listLimit = time.Minute

// takeFiles makes the repository's work tree what the checkout's is, but for
// what git ignores. A file whose size and time are the copy's is not read
// again.
func (r *repository) takeFiles(ctx context.Context) error {
	// The one command that looks at the checkout itself. It opens no file but
	// ignore rules and writes nothing, and its answer is only names: what is
	// behind one is for the Tree to say.
	//
	// It does open each .gitignore, and an open of a pipe waits for a writer,
	// so it gets listLimit and no longer, whatever bounds the verb.
	env := maps.Clone(r.env)
	env["GIT_WORK_TREE"] = r.checkout
	listing, cancel := context.WithTimeout(ctx, listLimit)
	defer cancel()
	out, err := r.host.quiet(listing, r.checkout, env, nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("listing its files took longer than %s: a pipe where a .gitignore should be?", listLimit)
	}
	if err != nil {
		return err
	}
	wanted := map[string]fs.FileInfo{}
	submodules := map[string]bool{}
	listed := newDirs(r.theirs, wanted)
	defer listed.close()
	for name := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		name = strings.TrimSuffix(name, "/")
		if name == "" {
			continue
		}
		if !plainPath(name) {
			return fmt.Errorf("its index names %q, which is not in it", name)
		}
		// A name under anything but a directory, a link above all, is not
		// one git would list from here.
		dir, ok := listed.at(path.Dir(name))
		if !ok {
			continue
		}
		info, err := dir.Lstat(path.Base(name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		switch {
		case info.IsDir():
			if _, err := dir.Lstat(path.Base(name) + "/.git"); err == nil {
				submodules[name] = true
			}
			wanted[name] = info
		case info.Mode().IsRegular(), info.Mode().Type() == fs.ModeSymlink:
			wanted[name] = info
		}
	}

	root := filepath.Join(r.dir, "tree")
	if err := filepath.WalkDir(root, func(full string, entry fs.DirEntry, err error) error {
		if err != nil || full == root {
			return err
		}
		name, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if path.Base(name) == ".git" && submodules[path.Dir(name)] {
			return fs.SkipDir
		}
		if want, ok := wanted[name]; ok && want.Mode().Type() == entry.Type() {
			return nil
		}
		if err := r.tree.RemoveAll(name); err != nil {
			return err
		}
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	}); err != nil {
		return err
	}
	listed.close()
	theirs, ours := newDirs(r.theirs, nil), newDirs(r.tree, nil)
	defer theirs.close()
	defer ours.close()
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		from, ok := theirs.at(path.Dir(name))
		if !ok {
			continue
		}
		into, ok := ours.at(path.Dir(name))
		if !ok {
			return fmt.Errorf("%s is not a directory in the copy", path.Dir(name))
		}
		if err := takeFile(from, into, path.Base(name), wanted[name]); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if submodules[name] {
			if err := r.takeSubmodule(name); err != nil {
				return err
			}
		}
	}
	return nil
}

// takeFile makes name in into what it is in from, both the directory above
// it.
func takeFile(from, into workspace.Tree, name string, info fs.FileInfo) error {
	if info.IsDir() {
		return into.MkdirAll(name, 0o700)
	}
	if info.Mode().Type() == fs.ModeSymlink {
		target, err := from.Readlink(name)
		if err != nil {
			return err
		}
		if current, err := into.Readlink(name); err == nil && current == target {
			return nil
		}
		return errors.Join(into.RemoveAll(name), into.Symlink(target, name))
	}
	const executable = 0o100
	if current, err := into.Lstat(name); err == nil && current.Size() == info.Size() &&
		current.ModTime().Equal(info.ModTime()) && current.Mode()&executable == info.Mode()&executable {
		return nil
	}
	if err := into.RemoveAll(name); err != nil {
		return err
	}
	file, err := from.Open(name)
	if errors.Is(err, fs.ErrPermission) {
		// Unreadable here as it is there, for git to say so.
		return into.WriteFile(name, nil, 0)
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if info, err = file.Stat(); err != nil {
		return err
	}
	return copyInto(into, name, file, info, 0o600|info.Mode()&executable)
}

// dirs opens the directories of a tree one at a time, so a file in one costs
// a call on that directory's descriptor and not an open of each directory
// above it. Only those above the last one asked for stay open.
type dirs struct {
	tree workspace.Tree
	// open are the directories from the top down to the last one asked for.
	open []openDir
	// seen, when not nil, gets each directory as it is opened.
	seen map[string]fs.FileInfo
}

type openDir struct {
	name string
	tree workspace.Tree
}

func newDirs(tree workspace.Tree, seen map[string]fs.FileInfo) *dirs {
	return &dirs{tree: tree, seen: seen}
}

// at is the directory name, false when it or one above it is anything but a
// directory: a link most of all, which git does not list files beyond.
func (d *dirs) at(name string) (workspace.Tree, bool) {
	if name == "." {
		return d.tree, true
	}
	for len(d.open) > 0 {
		top := d.open[len(d.open)-1].name
		if top == name {
			return d.open[len(d.open)-1].tree, true
		}
		if strings.HasPrefix(name, top+"/") {
			break
		}
		_ = d.open[len(d.open)-1].tree.Close()
		d.open = d.open[:len(d.open)-1]
	}
	parent, above := d.tree, "."
	if len(d.open) > 0 {
		parent, above = d.open[len(d.open)-1].tree, d.open[len(d.open)-1].name
	}
	rest := name
	if above != "." {
		rest = strings.TrimPrefix(name, above+"/")
	}
	for part := range strings.SplitSeq(rest, "/") {
		info, err := parent.Lstat(part)
		if err != nil || !info.IsDir() {
			return workspace.Tree{}, false
		}
		root, err := parent.OpenRoot(part)
		if err != nil {
			return workspace.Tree{}, false
		}
		above = path.Join(above, part)
		parent = workspace.Tree{Root: root}
		d.open = append(d.open, openDir{name: above, tree: parent})
		if d.seen != nil {
			d.seen[above] = info
		}
	}
	return parent, true
}

func (d *dirs) close() {
	for _, dir := range d.open {
		_ = dir.tree.Close()
	}
	d.open = nil
}

// copyInto makes a new file of an open one, with its time.
func copyInto(tree workspace.Tree, name string, from io.Reader, info fs.FileInfo, perm fs.FileMode) error {
	to, err := tree.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	// No further than it was long, for a file that is still being written.
	_, err = io.Copy(to, io.LimitReader(from, info.Size()))
	if err := errors.Join(err, to.Close()); err != nil {
		return err
	}
	return tree.Chtimes(name, info.ModTime(), info.ModTime())
}

// takeSubmodule puts a repository at name that is nothing but the commit the
// checkout's is at, which is all the one above it records.
func (r *repository) takeSubmodule(name string) error {
	head := "ref: refs/heads/none"
	if at := r.submoduleHead(name); at != "" {
		head = at
	}
	config := ""
	if len(head) == 64 {
		config = "[core]\n\trepositoryformatversion = 1\n[extensions]\n\tobjectformat = sha256\n"
	}
	return errors.Join(
		r.tree.MkdirAll(name+"/.git/objects", 0o700),
		r.tree.MkdirAll(name+"/.git/refs", 0o700),
		r.tree.WriteFile(name+"/.git/config", []byte(config), 0o600),
		r.tree.WriteFile(name+"/.git/HEAD", []byte(head+"\n"), 0o600))
}

// submoduleHead is the commit a submodule is at, empty for one that has none
// or keeps its repository outside the checkout.
func (r *repository) submoduleHead(name string) string {
	gitDir := name + "/.git"
	if content, err := r.theirs.ReadFile(gitDir); err == nil {
		target, found := strings.CutPrefix(strings.TrimSpace(string(content)), "gitdir: ")
		if !found || path.IsAbs(target) {
			return ""
		}
		gitDir = path.Join(name, target)
	}
	content, err := r.theirs.ReadFile(path.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(content))
	if ref, symbolic := strings.CutPrefix(head, "ref: "); symbolic {
		refs, err := refsIn(r.theirs, gitDir, "refs/heads")
		if err != nil {
			return ""
		}
		head = refs[ref]
	}
	if !objectName.MatchString(head) {
		return ""
	}
	return head
}

// mark notes the work tree as it was copied in, so giveBack can tell what
// git changed of it.
func (r *repository) mark() (err error) {
	r.files, err = r.treeFiles()
	return err
}

// treeFiles is everything in the repository's work tree, submodules'
// repositories left out.
func (r *repository) treeFiles() (map[string]fs.FileInfo, error) {
	found := map[string]fs.FileInfo{}
	root := filepath.Join(r.dir, "tree")
	err := filepath.WalkDir(root, func(full string, entry fs.DirEntry, err error) error {
		if err != nil || full == root {
			return err
		}
		if entry.Name() == ".git" {
			return fs.SkipDir
		}
		name, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		found[filepath.ToSlash(name)], err = entry.Info()
		return err
	})
	return found, err
}

// errMoved is a checkout the session changed while a verb worked on its copy.
var errMoved = errors.New("it changed while the verb ran, and was left as it is; try again")

// giveBack copies into the checkout what it lacks of the repository as git
// left it. It holds the lock git's own commands hold, so a session's git and a
// verb do not cross.
//
// What is given is decided by what the checkout has, never by what the
// repository held before git ran: a verb that refused, or a mill stopped
// partway, leaves objects and refs here that the checkout never got, and the
// next verb has to give them along with its own. So a ref is given when it
// differs from the checkout's, the merge state and the index when git changed
// them, the work tree's files when git changed them, and with all of them
// every object they name that the refs the checkout has do not reach.
func (r *repository) giveBack(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("workspace: the checkout at %s: %w", r.checkout, err)
		}
	}()
	lock, err := r.theirs.OpenFile(indexLock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	err = r.noteLock(indexLock, lock)
	defer func() {
		_ = lock.Close()
		_ = r.theirs.Remove(indexLock)
		_ = r.unwrite()
		_ = os.Remove(filepath.Join(r.dir, givingMark))
	}()
	if err != nil {
		return err
	}
	theirs, err := refsIn(r.theirs, ".git", "refs")
	if err != nil {
		return err
	}
	heads := map[string]string{}
	for name, object := range theirs {
		if strings.HasPrefix(name, "refs/heads/") {
			heads[name] = object
		}
	}
	if !maps.Equal(heads, r.heads) {
		return errMoved
	}
	compared := stateGiven
	if r.need != history {
		compared = append([]string{"index"}, compared...)
	}
	for _, name := range compared {
		if content, err := readIn(r.theirs, ".git/"+name); err != nil {
			return err
		} else if !bytes.Equal(content, r.taken[name]) {
			return errMoved
		}
	}

	ours, err := refsIn(r.git, ".", "refs")
	if err != nil {
		return err
	}
	refs := map[string]string{}
	for name, object := range ours {
		if theirs[name] != object {
			refs[name] = object
		}
	}
	state := map[string][]byte{}
	for _, name := range stateGiven {
		content, err := readIn(r.git, name)
		if err != nil {
			return err
		}
		if !bytes.Equal(content, r.taken[name]) || (content == nil) != (r.taken[name] == nil) {
			state[name] = content
		}
	}
	// Without the files copied in, the index here is an earlier verb's.
	var index []byte
	if r.need != history {
		if index, err = readIn(r.git, "index"); err != nil {
			return err
		}
		if bytes.Equal(index, r.taken["index"]) {
			index = nil
		}
	}

	// What the checkout is to have, and what it says it has.
	var want, have []string
	for _, object := range refs {
		want = append(want, object)
	}
	for _, content := range state {
		want = append(want, namedIn(content)...)
	}
	for _, object := range theirs {
		have = append(have, object)
	}
	for _, name := range stateGiven {
		have = append(have, namedIn(r.taken[name])...)
	}
	if err := r.giveObjects(ctx, want, index != nil, have); err != nil {
		return err
	}
	if err := r.giveShallow(); err != nil {
		return err
	}
	if r.need == changes {
		if err := r.giveFiles(); err != nil {
			return err
		}
	}
	if err := r.giveRefs(refs, theirs); err != nil {
		return err
	}
	for _, name := range stateGiven {
		content, given := state[name]
		if !given {
			continue
		}
		unchanged := func() error {
			if now, err := readIn(r.theirs, ".git/"+name); err != nil || !bytes.Equal(now, r.taken[name]) {
				return errors.Join(err, errMoved)
			}
			return nil
		}
		if err := r.replace(".git/"+name, content, unchanged); err != nil {
			return err
		}
		if name == "HEAD" {
			if err := r.giveLog(name); err != nil {
				return err
			}
		}
	}
	if index == nil {
		return nil
	}
	info, err := r.git.Stat("index")
	if err != nil {
		return err
	}
	if _, err := lock.Write(index); err != nil {
		return err
	}
	return errors.Join(
		r.theirs.Chtimes(indexLock, info.ModTime(), info.ModTime()),
		r.theirs.Rename(indexLock, ".git/index"))
}

const (
	// indexLock is the lock git's own commands take, and giveBack with them.
	indexLock = ".git/index.lock"
	// givingMark, in the mill's directory, names the lock giveBack holds,
	// so the lock of a mill stopped in giveBack is known for its own.
	givingMark = "giving"
	// givingFile and givingObject are where giveBack writes a file of the
	// work tree, below .git, and an object, below the objects, before it
	// renames them into place. One name each, so a mill stopped halfway
	// leaves one file, which the next verb removes, and never one in the
	// work tree for a commit to pick up.
	givingFile   = "mill-file"
	givingObject = "mill-object"
)

// fileID tells one file from every other on the host.
func fileID(info fs.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprint(stat.Dev, " ", stat.Ino)
	}
	return ""
}

// noteLock writes down, in the mill's own directory, which file a lock
// giveBack took in the checkout is.
func (r *repository) noteLock(name string, file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	mark, err := os.OpenFile(filepath.Join(r.dir, givingMark), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // the mill's own directory
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(mark, "%s %s\n", fileID(info), name)
	return errors.Join(err, mark.Close())
}

// unlock removes the locks a mill stopped in giveBack left in the checkout,
// and no other: one the session's git took since is a different file.
func (r *repository) unlock() error {
	mark := filepath.Join(r.dir, givingMark)
	noted, err := os.ReadFile(mark) //nolint:gosec // the mill's own directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(noted)) {
		dev, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		ino, name, _ := strings.Cut(rest, " ")
		info, err := r.theirs.Lstat(name)
		if err != nil || fileID(info) != dev+" "+ino || !strings.HasSuffix(name, ".lock") {
			continue
		}
		if err := r.theirs.Remove(name); err != nil {
			return err
		}
	}
	return errors.Join(r.unwrite(), os.Remove(mark))
}

// unwrite removes what giveBack was writing when it stopped.
func (r *repository) unwrite() error {
	return errors.Join(
		r.theirs.RemoveAll(".git/"+givingFile),
		r.theirs.RemoveAll(".git/objects/"+givingObject))
}

// namedIn are the object names a file of merge state holds, one a line.
// refNow is what a ref of the checkout names now, loose or packed.
func (r *repository) refNow(name string) (string, error) {
	content, err := readIn(r.theirs, ".git/"+name)
	if err != nil {
		return "", err
	}
	if content != nil {
		return strings.TrimSpace(string(content)), nil
	}
	packed, err := readIn(r.theirs, ".git/packed-refs")
	for line := range strings.Lines(string(packed)) {
		if object, ref, _ := strings.Cut(strings.TrimSpace(line), " "); ref == name {
			return object, err
		}
	}
	return "", err
}

func namedIn(content []byte) []string {
	var names []string
	for line := range strings.Lines(string(content)) {
		if name := strings.TrimSpace(line); objectName.MatchString(name) {
			names = append(names, name)
		}
	}
	return names
}

func (r *repository) giveRefs(refs, theirs map[string]string) error {
	head := strings.TrimSpace(strings.TrimPrefix(string(r.taken["HEAD"]), "ref: "))
	for _, name := range slices.Sorted(maps.Keys(refs)) {
		if err := r.theirs.MkdirAll(path.Dir(".git/"+name), 0o755); err != nil {
			return err
		}
		was := theirs[name]
		unchanged := func() error {
			if now, err := r.refNow(name); err != nil || now != was {
				return errors.Join(err, errMoved)
			}
			return nil
		}
		if err := r.replace(".git/"+name, []byte(refs[name]+"\n"), unchanged); err != nil {
			return err
		}
		if err := r.giveLog(name); err != nil {
			return err
		}
		if name == head {
			if err := r.giveLog("HEAD"); err != nil {
				return err
			}
		}
	}
	return nil
}

// giveLog adds what git logged about a ref to the checkout's log of it. The
// repository's own logs start empty.
func (r *repository) giveLog(ref string) error {
	lines, err := readIn(r.git, "logs/"+ref)
	if err != nil || lines == nil {
		return err
	}
	name := ".git/logs/" + ref
	if err := r.theirs.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	current, err := readIn(r.theirs, name)
	if err != nil {
		return err
	}
	return errors.Join(r.git.Remove("logs/"+ref), r.replace(name, append(current, lines...), nil))
}

// replace puts a file in the checkout in place of whatever is at its name.
// replace writes a file of the checkout's .git the way git does, under its
// lock, and when unchanged is given only if it says, under that lock, that
// nothing moved the file since the verb took it in. A nil content removes it.
func (r *repository) replace(name string, content []byte, unchanged func() error) error {
	lock := name + ".lock"
	file, err := r.theirs.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, fs.ErrExist) && unchanged != nil {
		return errMoved
	}
	if err != nil {
		return err
	}
	err = r.noteLock(lock, file)
	if err == nil && unchanged != nil {
		err = unchanged()
	}
	if err == nil {
		_, err = file.Write(content)
	}
	if err = errors.Join(err, file.Close()); err == nil {
		if content == nil {
			err = r.theirs.Remove(name)
			_ = r.theirs.Remove(lock)
			return err
		}
		err = r.theirs.Rename(lock, name)
	}
	if err != nil {
		_ = r.theirs.Remove(lock)
	}
	return err
}

func (r *repository) giveFiles() error {
	now, err := r.treeFiles()
	if err != nil {
		return err
	}
	// The deepest first, so a directory is empty by its turn.
	for _, name := range slices.Backward(slices.Sorted(maps.Keys(r.files))) {
		if after, still := now[name]; still && after.IsDir() == r.files[name].IsDir() {
			continue
		}
		// A directory stays if there is anything the mill did not know of.
		if err := r.theirs.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) && !r.files[name].IsDir() {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(now)) {
		before, after := r.files[name], now[name]
		if before != nil && (before.IsDir() && after.IsDir() || os.SameFile(before, after) &&
			before.Size() == after.Size() && before.ModTime().Equal(after.ModTime()) && before.Mode() == after.Mode()) {
			continue
		}
		if err := r.giveFile(name, after); err != nil {
			return err
		}
	}
	return nil
}

func (r *repository) giveFile(name string, info fs.FileInfo) error {
	if info.IsDir() {
		return r.theirs.MkdirAll(name, 0o755)
	}
	beside := ".git/" + givingFile
	if err := r.theirs.RemoveAll(beside); err != nil {
		return err
	}
	if info.Mode().Type() == fs.ModeSymlink {
		target, err := r.tree.Readlink(name)
		if err != nil {
			return err
		}
		if err := r.theirs.Symlink(target, beside); err != nil {
			return err
		}
		return r.theirs.Rename(beside, name)
	}
	from, err := r.tree.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	if err := copyInto(r.theirs, beside, from, info, 0o644|info.Mode()&0o111); err != nil {
		return err
	}
	return r.theirs.Rename(beside, name)
}

// execPaths holds each git binary's answer to [Host.execPath].
var execPaths sync.Map

// execPath is where a git binary keeps its own programs. The answer is the
// installation's, so it is asked once.
func (h Host) execPath(ctx context.Context) (string, error) {
	if known, ok := execPaths.Load(h.binary()); ok {
		return known.(string), nil
	}
	process, err := workspace.Spawner{Floor: []string{}}.Exec(ctx, workspace.Command{
		Path: h.binary(),
		Args: []string{"--exec-path"},
		Env:  map[string]string{"PATH": os.Getenv("PATH")},
	})
	if err != nil {
		return "", fmt.Errorf("git --exec-path: %w", err)
	}
	_ = process.Stdin.Close()
	out, err := io.ReadAll(process.Stdout)
	if result := process.Wait(); err == nil && result.Status != 0 {
		err = fmt.Errorf("exited %d", result.Status)
	}
	if err != nil {
		return "", fmt.Errorf("git --exec-path: %w", err)
	}
	programs := strings.TrimSpace(string(out))
	execPaths.Store(h.binary(), programs)
	return programs, nil
}
