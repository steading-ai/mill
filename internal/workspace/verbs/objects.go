package verbs

import (
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // git's object names
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/steading-ai/mill/internal/workspace"
)

var (
	looseDir   = regexp.MustCompile(`^[0-9a-f]{2}$`)
	looseName  = regexp.MustCompile(`^[0-9a-f]{38}([0-9a-f]{24})?$`)
	packedName = regexp.MustCompile(`^pack-[0-9a-f]{40}([0-9a-f]{24})?\.(pack|idx|rev)$`)
)

// objectsIn are the files objects are kept in under dir, by their path from
// it. Anything else there, alternates above all, is not looked at.
func objectsIn(tree workspace.Tree, dir string) (map[string]bool, error) {
	found := map[string]bool{}
	fans, err := tree.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, fan := range fans {
		name := packedName
		if looseDir.MatchString(fan.Name()) {
			name = looseName
		} else if fan.Name() != "pack" {
			continue
		}
		entries, err := tree.ReadDir(path.Join(dir, fan.Name()))
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if name.MatchString(entry.Name()) {
				found[path.Join(fan.Name(), entry.Name())] = true
			}
		}
	}
	return found, nil
}

// takeObjects copies in the objects the repository does not have. Each is
// named here by what is in it, never by what the checkout calls it: git does
// not check a name when it reads, so an unsigned commit could otherwise be
// shown as a signed one.
func (r *repository) takeObjects(ctx context.Context) error {
	theirs, err := objectsIn(r.theirs, ".git/objects")
	if err != nil {
		return err
	}
	ours, err := objectsIn(r.git, "objects")
	if err != nil {
		return err
	}
	for name := range theirs {
		if ours[name] || strings.HasSuffix(name, ".idx") || strings.HasSuffix(name, ".rev") {
			continue
		}
		file, err := r.theirs.Open(path.Join(".git/objects", name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(name, "pack/") && r.cloned:
			err = r.takePack(name)
		case strings.HasPrefix(name, "pack/"):
			_, err = r.host.quiet(ctx, r.dir, r.env, file, "index-pack", "--stdin")
		default:
			err = r.takeLoose(name, file)
		}
		_ = file.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// takePack copies in a pack git has just cloned, with its index: no session
// has had the chance to write either.
func (r *repository) takePack(name string) error {
	if err := r.git.MkdirAll("objects/pack", 0o700); err != nil {
		return err
	}
	stem := strings.TrimSuffix(name, ".pack")
	for _, kind := range []string{".pack", ".rev", ".idx"} {
		from := path.Join(".git/objects", stem+kind)
		if _, err := r.theirs.Lstat(from); kind == ".rev" && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := giveFile(r.theirs, from, r.git, path.Join("objects", stem+kind)); err != nil {
			return err
		}
	}
	return nil
}

// takeLoose copies one object in, if it is the one its name says. One that is
// not is as good as missing, which git reports if it ever needs it.
func (r *repository) takeLoose(name string, file io.Reader) error {
	id := strings.Replace(name, "/", "", 1)
	sum := sha1.New() //nolint:gosec // git's object names
	if len(id) == hex.EncodedLen(sha256.Size) {
		sum = sha256.New()
	}
	const incoming = "incoming"
	if err := r.git.RemoveAll(incoming); err != nil {
		return err
	}
	copied, err := r.git.OpenFile(incoming, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
	if err != nil {
		return err
	}
	kept := &keeper{to: copied}
	content, err := zlib.NewReader(io.TeeReader(file, kept))
	if err == nil {
		_, err = io.Copy(sum, content) //nolint:gosec // hashed and dropped, not held
	}
	if err := errors.Join(kept.err, copied.Close()); err != nil {
		return err
	}
	if err != nil || hex.EncodeToString(sum.Sum(nil)) != id {
		return nil
	}
	return errors.Join(
		r.git.MkdirAll(path.Join("objects", path.Dir(name)), 0o700),
		r.git.Rename(incoming, path.Join("objects", name)))
}

// keeper writes, and keeps its own failures apart from the reader's.
type keeper struct {
	to  io.Writer
	err error
}

func (k *keeper) Write(p []byte) (int, error) {
	n, err := k.to.Write(p)
	if err != nil {
		k.err = err
	}
	return n, err
}

// giveObjects copies out every object the checkout is to have, by what want
// and, when index is set, the repository's index name, and does not: what the
// objects named by have, the checkout's own refs and merge state, do not reach.
// A ref the checkout has that names something it lacks is the session's doing,
// and costs only the checkout.
//
// An object kept loose here goes as it is. The rest, which a fetch packed,
// go in one pack made for the checkout.
func (r *repository) giveObjects(ctx context.Context, want []string, index bool, have []string) error {
	if len(want) == 0 && !index {
		return nil
	}
	var revs strings.Builder
	for _, name := range want {
		revs.WriteString(name + "\n")
	}
	// A commit given as had stops the walk, but rev-list only takes the
	// trees of those at its edge as had too: the index's blobs are in the
	// trees of what the checkout has, so each is named as had itself.
	for _, name := range have {
		revs.WriteString("^" + name + "\n^" + name + "^{tree}\n")
	}
	args := []string{"rev-list", "--objects", "--missing=allow-any", "--ignore-missing", "--stdin"}
	if index {
		args = append(args, "--indexed-objects")
	}
	out, err := r.host.quiet(ctx, r.dir, r.env, strings.NewReader(revs.String()), args...)
	if err != nil {
		return err
	}
	var loose []string
	var packed strings.Builder
	for line := range strings.Lines(out) {
		id, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !objectName.MatchString(id) {
			continue
		}
		name := id[:2] + "/" + id[2:]
		if _, err := r.theirs.Lstat(".git/objects/" + name); err == nil {
			continue
		}
		if _, err := r.git.Lstat("objects/" + name); err == nil {
			loose = append(loose, name)
		} else {
			packed.WriteString(line)
		}
	}
	for _, name := range loose {
		if err := r.giveObject(path.Join("objects", name), path.Join(".git/objects", name)); err != nil {
			return err
		}
	}
	if packed.Len() == 0 {
		return nil
	}
	return r.givePack(ctx, packed.String())
}

// givePack makes one pack of objects, the lines rev-list gave for them, and
// copies it out, its index last: the index is what makes the pack one.
func (r *repository) givePack(ctx context.Context, objects string) error {
	const made = "give"
	if err := os.RemoveAll(filepath.Join(r.dir, made)); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(r.dir, made), 0o700); err != nil {
		return err
	}
	out, err := r.host.quiet(ctx, r.dir, r.env, strings.NewReader(objects),
		"pack-objects", "--quiet", filepath.Join(r.dir, made, "pack"))
	if err != nil {
		return err
	}
	sum := strings.TrimSpace(out)
	if !objectName.MatchString(sum) {
		return fmt.Errorf("git pack-objects named its pack %q", sum)
	}
	ours, err := workspace.OpenTree(filepath.Join(r.dir, made))
	if err != nil {
		return err
	}
	defer func() { _ = ours.Close() }()
	if err := r.theirs.MkdirAll(".git/objects/pack", 0o755); err != nil {
		return err
	}
	for _, kind := range []string{"pack", "idx"} {
		if err := giveFile(ours, "pack-"+sum+"."+kind, r.theirs, ".git/objects/pack/pack-"+sum+"."+kind); err != nil {
			return err
		}
	}
	return nil
}

func (r *repository) giveObject(from, to string) error {
	if err := r.theirs.MkdirAll(path.Dir(to), 0o755); err != nil {
		return err
	}
	return giveFile(r.git, from, r.theirs, to)
}

// giveFile copies an object's file from one tree to another, read-only and
// whole or not at all. One already there is left as it is.
func giveFile(from workspace.Tree, name string, into workspace.Tree, to string) error {
	if _, err := into.Lstat(to); err == nil {
		return nil
	}
	file, err := from.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	beside := path.Join(path.Dir(to), "tmp_obj_"+path.Base(to))
	if err := into.RemoveAll(beside); err != nil {
		return err
	}
	if err := copyInto(into, beside, file, info, 0o444); err != nil {
		return err
	}
	return into.Rename(beside, to)
}

// takeShallow says which commits the repository's history stops at: a commit
// the checkout's shallow file or the repository's own names, kept only when
// it is a commit here and none of its parents is.
//
// A shallow file is a graft: it hides a commit's parents from every walk, the
// push check's included. So the checkout's word is not taken for it. What is
// hidden here is only what the repository does not have, which no walk could
// read and no push could send.
func (r *repository) takeShallow(ctx context.Context) error {
	var candidates []string
	for _, content := range []func() ([]byte, error){
		func() ([]byte, error) { return readIn(r.theirs, ".git/shallow") },
		func() ([]byte, error) { return readIn(r.git, "shallow") },
	} {
		content, err := content()
		if err != nil {
			return err
		}
		candidates = append(candidates, namedIn(content)...)
	}
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)
	if len(candidates) == 0 {
		return r.git.RemoveAll("shallow")
	}
	parents, err := r.parentsOf(ctx, candidates)
	if err != nil {
		return err
	}
	var all []string
	for _, of := range parents {
		all = append(all, of...)
	}
	present, err := r.present(ctx, all)
	if err != nil {
		return err
	}
	var kept strings.Builder
	for _, commit := range candidates {
		of, isCommit := parents[commit]
		if isCommit && len(of) > 0 && !slices.ContainsFunc(of, func(parent string) bool { return present[parent] }) {
			kept.WriteString(commit + "\n")
		}
	}
	if kept.Len() == 0 {
		return r.git.RemoveAll("shallow")
	}
	return r.git.WriteFile("shallow", []byte(kept.String()), 0o600)
}

// parentsOf reads each of commits as the repository stores it, so no graft
// or shallow file has a say, and returns the parents of those that are
// commits.
func (r *repository) parentsOf(ctx context.Context, commits []string) (map[string][]string, error) {
	out, err := r.host.quiet(ctx, r.dir, r.env, strings.NewReader(strings.Join(commits, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	parents := map[string][]string{}
	rest := out
	for rest != "" {
		header, after, found := strings.Cut(rest, "\n")
		if !found {
			break
		}
		rest = after
		fields := strings.Fields(header)
		if len(fields) != 3 {
			continue
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size+1 > len(rest) {
			return nil, fmt.Errorf("git cat-file said %q", header)
		}
		body := rest[:size]
		rest = rest[size+1:]
		if fields[1] != "commit" {
			continue
		}
		of := []string{}
		for line := range strings.Lines(body) {
			if line == "\n" {
				break
			}
			if parent, found := strings.CutPrefix(strings.TrimSpace(line), "parent "); found {
				of = append(of, parent)
			}
		}
		parents[fields[0]] = of
	}
	return parents, nil
}

// present are which of objects the repository has.
func (r *repository) present(ctx context.Context, objects []string) (map[string]bool, error) {
	found := map[string]bool{}
	if len(objects) == 0 {
		return found, nil
	}
	out, err := r.host.quiet(ctx, r.dir, r.env, strings.NewReader(strings.Join(objects, "\n")+"\n"),
		"cat-file", "--batch-check=%(objectname)")
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(out) {
		if name := strings.TrimSpace(line); objectName.MatchString(name) {
			found[name] = true
		}
	}
	return found, nil
}

// giveShallow adds to the checkout's shallow file what the repository's says
// that it does not: a commit a fetch here stopped at.
func (r *repository) giveShallow() error {
	ours, err := readIn(r.git, "shallow")
	if err != nil || ours == nil {
		return err
	}
	theirs, err := readIn(r.theirs, ".git/shallow")
	if err != nil {
		return err
	}
	have := namedIn(theirs)
	merged := have
	for _, commit := range namedIn(ours) {
		if !slices.Contains(have, commit) {
			merged = append(merged, commit)
		}
	}
	if len(merged) == len(have) {
		return nil
	}
	slices.Sort(merged)
	return r.replace(".git/shallow", []byte(strings.Join(merged, "\n")+"\n"))
}
