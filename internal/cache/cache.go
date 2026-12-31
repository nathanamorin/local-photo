// Package cache is the local, content-addressed file cache: every blob is
// stored once at <root>/sha256/<aa>/<bb>/<sha256>, read-only. Uploads are
// staged under <staging> (same filesystem, so committing is an atomic
// rename) and hashed before they are accepted.
package cache

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

var shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidSHA256 reports whether s is a lowercase hex SHA-256 digest.
func ValidSHA256(s string) bool { return shaRE.MatchString(s) }

// Cache is a content-addressed blob directory plus a staging area.
type Cache struct {
	root    string
	staging string
}

// New creates (if needed) and returns a cache rooted at root, staging
// uploads in staging. Both must be on the same filesystem.
func New(root, staging string) (*Cache, error) {
	for _, d := range []string{root, staging} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	return &Cache{root: root, staging: staging}, nil
}

// Root returns the blob directory.
func (c *Cache) Root() string { return c.root }

// Path returns where the blob with the given digest lives (whether or not
// it exists). sha must be valid.
func (c *Cache) Path(sha string) string {
	return filepath.Join(c.root, "sha256", sha[0:2], sha[2:4], sha)
}

// StagingPath returns the staging file for an upload session.
func (c *Cache) StagingPath(uploadID string) string {
	return filepath.Join(c.staging, uploadID+".part")
}

// Digest is the result of hashing a file.
type Digest struct {
	SHA256 string
	MD5    string
	Size   int64
}

// HashReader hashes everything read from r.
func HashReader(r io.Reader) (Digest, error) {
	s, m := sha256.New(), md5.New()
	n, err := io.Copy(io.MultiWriter(s, m), r)
	if err != nil {
		return Digest{}, err
	}
	return Digest{SHA256: hex.EncodeToString(s.Sum(nil)), MD5: hex.EncodeToString(m.Sum(nil)), Size: n}, nil
}

// HashFile hashes the file at p.
func HashFile(p string) (Digest, error) {
	f, err := os.Open(p)
	if err != nil {
		return Digest{}, err
	}
	defer f.Close()
	return HashReader(f)
}

// ErrNotCached is returned when a blob isn't in the cache.
var ErrNotCached = errors.New("blob not in cache")

// ErrCorrupt is returned when cached bytes don't match their digest.
var ErrCorrupt = errors.New("cached blob does not match its digest")

// Verify re-hashes a cached blob and checks it against sha and size.
func (c *Cache) Verify(sha string, size int64) (Digest, error) {
	d, err := HashFile(c.Path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return Digest{}, ErrNotCached
	}
	if err != nil {
		return Digest{}, err
	}
	if d.SHA256 != sha || d.Size != size {
		return d, fmt.Errorf("%w: got sha256 %s size %d, want %s size %d", ErrCorrupt, d.SHA256, d.Size, sha, size)
	}
	return d, nil
}

// Exists reports whether a blob file is present with the expected size
// (a cheap check; Verify is the real one).
func (c *Cache) Exists(sha string, size int64) bool {
	fi, err := os.Stat(c.Path(sha))
	return err == nil && fi.Mode().IsRegular() && fi.Size() == size
}

// Commit atomically moves an already-verified file at src (on the same
// filesystem, normally a staging file) into the cache as sha, fsyncing
// the data and the directory entry. An existing correct copy wins and src
// is removed.
func (c *Cache) Commit(src, sha string, size int64) error {
	dst := c.Path(sha)
	if c.Exists(sha, size) {
		if _, err := c.Verify(sha, size); err == nil {
			return os.Remove(src)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	if err := fsyncFile(src); err != nil {
		return err
	}
	if err := os.Chmod(src, 0o440); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	return fsyncDir(filepath.Dir(dst))
}

// Write streams r into the cache as sha, verifying the digest and size
// before the file becomes visible. Used to restore blobs from the archive.
func (c *Cache) Write(sha string, size int64, r io.Reader) error {
	tmp, err := os.CreateTemp(c.staging, "restore-*.part")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha || n != size {
		return fmt.Errorf("%w: restored bytes hash to %s (%d bytes), want %s (%d bytes)", ErrCorrupt, got, n, sha, size)
	}
	// Replace any corrupt copy.
	_ = os.Remove(c.Path(sha))
	return c.Commit(tmpName, sha, size)
}

// Remove deletes a cached blob (eviction or a corrupt copy).
func (c *Cache) Remove(sha string) error {
	err := os.Remove(c.Path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Open opens a cached blob for reading.
func (c *Cache) Open(sha string) (*os.File, error) {
	f, err := os.Open(c.Path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotCached
	}
	return f, err
}

// UsedBytes walks the blob directory and sums file sizes.
func (c *Cache) UsedBytes() (int64, error) {
	var total int64
	err := filepath.WalkDir(filepath.Join(c.root, "sha256"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return total, err
}

func fsyncFile(p string) error {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Some filesystems don't support fsync on directories; the rename is
	// still atomic there, so that isn't fatal.
	_ = d.Sync()
	return nil
}
