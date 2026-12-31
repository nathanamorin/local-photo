// Package view maintains the symlinked directory tree that exposes one
// catalog (by default "processed") of every album at its album path:
//
//	<view root>/<album path>/<file path>  ->  <cache>/sha256/aa/bb/<sha256>
//
// Links are relative, so the tree stays valid wherever the volume is
// mounted (another pod, an SMB/NFS export of the same volume, a backup
// restore), as long as the view and the cache stay on it side by side.
// The tree is updated incrementally as files are committed, moved and
// deleted, and Reconcile rebuilds it from the database to repair drift.
package view

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nathanamorin/local-photo/internal/paths"
)

// View manages the symlink tree. A nil *View is a disabled view: every
// method is a no-op.
type View struct {
	root     string
	blobPath func(sha string) string
}

// New returns a view rooted at root that links to blobs at blobPath(sha).
func New(root string, blobPath func(sha string) string) (*View, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &View{root: root, blobPath: blobPath}, nil
}

// Root returns the view directory.
func (v *View) Root() string {
	if v == nil {
		return ""
	}
	return v.root
}

// Entry is one file in the view.
type Entry struct {
	AlbumPath string
	RelPath   string
	SHA256    string
}

func (v *View) linkPath(albumPath, relPath string) (string, error) {
	a, err := paths.Clean(albumPath)
	if err != nil {
		return "", err
	}
	r, err := paths.Clean(relPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(v.root, filepath.FromSlash(a), filepath.FromSlash(r)), nil
}

func (v *View) target(link, sha string) (string, error) {
	return filepath.Rel(filepath.Dir(link), v.blobPath(sha))
}

// Link creates or replaces the symlink for one file.
func (v *View) Link(e Entry) error {
	if v == nil {
		return nil
	}
	link, err := v.linkPath(e.AlbumPath, e.RelPath)
	if err != nil {
		return err
	}
	target, err := v.target(link, e.SHA256)
	if err != nil {
		return err
	}
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	// Create beside the final name and rename over it, so the path is
	// never missing for readers.
	tmp := link + ".lp-tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Unlink removes the symlink for one file and prunes empty directories up
// to the view root.
func (v *View) Unlink(albumPath, relPath string) error {
	if v == nil {
		return nil
	}
	link, err := v.linkPath(albumPath, relPath)
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(link); err == nil && fi.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("refusing to remove non-symlink %s from the view", link)
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	v.pruneEmpty(filepath.Dir(link))
	return nil
}

// pruneEmpty removes dir and its parents while they are empty, stopping at
// the view root.
func (v *View) pruneEmpty(dir string) {
	for dir != v.root && strings.HasPrefix(dir, v.root+string(filepath.Separator)) {
		if err := os.Remove(dir); err != nil { // fails when not empty
			return
		}
		dir = filepath.Dir(dir)
	}
}

// ReconcileResult summarizes a full rebuild.
type ReconcileResult struct {
	Linked  int `json:"linked"`
	Removed int `json:"removed"`
	Kept    int `json:"kept"`
}

// Reconcile makes the tree match want exactly: missing or stale links are
// (re)created, links not in want are removed, and empty directories are
// pruned. Regular files someone put in the view by hand are left alone.
func (v *View) Reconcile(want []Entry) (ReconcileResult, error) {
	var res ReconcileResult
	if v == nil {
		return res, nil
	}
	wanted := make(map[string]string, len(want)) // link path -> target
	for _, e := range want {
		link, err := v.linkPath(e.AlbumPath, e.RelPath)
		if err != nil {
			return res, err
		}
		t, err := v.target(link, e.SHA256)
		if err != nil {
			return res, err
		}
		wanted[link] = t
	}

	var dirs []string
	err := filepath.WalkDir(v.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != v.root {
				dirs = append(dirs, p)
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		t, ok := wanted[p]
		cur, rerr := os.Readlink(p)
		if ok && rerr == nil && cur == t {
			res.Kept++
			delete(wanted, p)
			return nil
		}
		if !ok {
			if err := os.Remove(p); err != nil {
				return err
			}
			res.Removed++
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	for link, target := range wanted {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return res, err
		}
		tmp := link + ".lp-tmp"
		_ = os.Remove(tmp)
		if err := os.Symlink(target, tmp); err != nil {
			return res, err
		}
		if err := os.Rename(tmp, link); err != nil {
			return res, err
		}
		res.Linked++
	}
	// Deepest first, so parents empty out after their children.
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i]) // only succeeds when empty
	}
	return res, nil
}
