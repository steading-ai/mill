package workspace

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// ErrNotRegular is a read of something other than a plain file in a [Tree]:
// a pipe, which would never answer, or a device.
var ErrNotRegular = errors.New("not a regular file")

// Tree is a directory a session can write to, opened so that nothing in it
// leads the mill out again. [os.Root] follows no link that leaves the
// directory, however late the session puts one there, and the methods here
// never wait on a pipe.
//
// Everything the mill itself reads or writes under a checkout goes through
// one. Checking a path first and opening it after does not do: the session is
// still running, and can swap a directory for a link in between.
type Tree struct{ *os.Root }

// OpenTree opens the directory at dir.
func OpenTree(dir string) (Tree, error) {
	root, err := os.OpenRoot(dir)
	return Tree{Root: root}, err
}

// TreeAt opens the directory at dir for a path a session named, absolute or
// relative to it, and returns the path's name in the tree. A path that leads
// out, by itself or through a link, is [ErrOutsideTree].
func TreeAt(dir, name string) (Tree, string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Tree{}, "", fmt.Errorf("resolve checkout: %w", err)
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(root, name)
	}
	rel, err := filepath.Rel(root, name)
	if err != nil || !filepath.IsLocal(rel) {
		return Tree{}, "", fmt.Errorf("%s: %w", name, ErrOutsideTree)
	}
	// The tree holds whatever this finds; looking first is what tells a link
	// that leads out from any other failure. What does not exist yet cannot be
	// a link.
	existing := filepath.Join(root, rel)
	for {
		if _, err := os.Lstat(existing); err == nil || existing == root {
			break
		}
		existing = filepath.Dir(existing)
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return Tree{}, "", fmt.Errorf("%s: %w", name, err)
	}
	inside, err := filepath.Rel(root, resolved)
	if err != nil || (inside != "." && !filepath.IsLocal(inside)) {
		return Tree{}, "", fmt.Errorf("%s: %w", name, ErrOutsideTree)
	}
	// The name the links lead to, which the tree can open: it follows no
	// link with an absolute target, even one that stays inside. A link put
	// there since is the tree's to refuse.
	rest, err := filepath.Rel(existing, filepath.Join(root, rel))
	if err != nil {
		return Tree{}, "", fmt.Errorf("%s: %w", name, err)
	}
	tree, err := OpenTree(root)
	return tree, filepath.Join(inside, rest), err
}

// ReadIn reads one file of the tree at dir.
func ReadIn(dir, name string) ([]byte, error) {
	tree, err := OpenTree(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tree.Close() }()
	return tree.ReadFile(name)
}

// Open opens a regular file for reading.
func (t Tree) Open(name string) (*os.File, error) {
	return t.regular(name, os.O_RDONLY, 0)
}

// ReadFile reads a regular file.
func (t Tree) ReadFile(name string) ([]byte, error) {
	file, err := t.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}

// WriteFile writes a regular file, made with perm when there is none.
func (t Tree) WriteFile(name string, content []byte, perm fs.FileMode) error {
	file, err := t.regular(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	return errors.Join(err, file.Close())
}

// ReadDir lists a directory by name.
func (t Tree) ReadDir(name string) ([]fs.DirEntry, error) {
	dir, err := t.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}

func (t Tree) regular(name string, flag int, perm fs.FileMode) (*os.File, error) {
	file, err := t.OpenFile(name, flag|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", name, ErrNotRegular)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
