package verbs

import (
	"compress/zlib"
	"context"
	"crypto/sha1" //nolint:gosec // git's object names
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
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
		if strings.HasPrefix(name, "pack/") {
			_, err = r.host.quiet(ctx, r.dir, r.env, file, "index-pack", "--stdin")
		} else {
			err = r.takeLoose(name, file)
		}
		_ = file.Close()
		if err != nil {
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

// giveObjects copies out the objects git made.
func (r *repository) giveObjects() error {
	now, err := objectsIn(r.git, "objects")
	if err != nil {
		return err
	}
	var made []string
	for name := range now {
		if !r.objects[name] {
			made = append(made, name)
		}
	}
	// A pack's index last: it is what makes the pack one.
	slices.SortFunc(made, func(a, b string) int {
		if a, b := strings.HasSuffix(a, ".idx"), strings.HasSuffix(b, ".idx"); a != b {
			if a {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
	for _, name := range made {
		to := path.Join(".git/objects", name)
		if _, err := r.theirs.Lstat(to); err == nil {
			continue
		}
		if err := r.theirs.MkdirAll(path.Dir(to), 0o755); err != nil {
			return err
		}
		if err := r.giveObject(path.Join("objects", name), to); err != nil {
			return err
		}
	}
	return nil
}

func (r *repository) giveObject(from, to string) error {
	file, err := r.git.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	beside := path.Join(path.Dir(to), "tmp_obj_"+path.Base(to))
	if err := r.theirs.RemoveAll(beside); err != nil {
		return err
	}
	if err := copyInto(r.theirs, beside, file, info, 0o444); err != nil {
		return err
	}
	return r.theirs.Rename(beside, to)
}
