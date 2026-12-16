package blobfs

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Algorithm names a digest.
type Algorithm string

const (
	SHA256 Algorithm = "sha256"
	SHA1   Algorithm = "sha1"
	MD5    Algorithm = "md5"
	SHA512 Algorithm = "sha512"
)

func newHash(a Algorithm) (hash.Hash, error) {
	switch a {
	case SHA256:
		return sha256.New(), nil
	case SHA1:
		return sha1.New(), nil
	case MD5:
		return md5.New(), nil
	case SHA512:
		return sha512.New(), nil
	}
	return nil, fmt.Errorf("blobfs: unknown hash algorithm %q", a)
}

// Mode says what a commit does when the target is already there.
type Mode int

const (
	// CreateOnly: the first writer wins. An existing target is ErrExists
	// and stays untouched.
	CreateOnly Mode = iota
	// Replace: the new file takes the place of the target in one step.
	Replace
)

// WriteOptions are the checks and digests of one write.
type WriteOptions struct {
	// MaxBytes > 0 caps the body. A longer body is a *TooLargeError. At
	// most MaxBytes+1 bytes are read from the source.
	MaxBytes int64
	// Hashes are extra digests to compute in the same pass. SHA256 is
	// always computed.
	Hashes []Algorithm
	// SHA256, when set (hex), is what the bytes must hash to. Otherwise
	// the write fails with ErrDigestMismatch.
	SHA256 string
	// Size is the expected byte count. It is checked when it is > 0 or
	// when CheckSize is set. Otherwise the write fails with ErrSizeMismatch.
	Size int64
	// CheckSize makes Size count even when it is 0, to expect an empty body.
	CheckSize bool

	// noSync skips the file's fsync. Only TempTree.Write sets it: the tree
	// fsyncs every file in parallel before its Commit renames it.
	noSync bool
}

// copyBufBytes is the size of the one buffer a Stage uses. No body is ever
// held in memory as a whole.
const copyBufBytes = 128 << 10

var bufPool = sync.Pool{New: func() any {
	b := make([]byte, copyBufBytes)
	return &b
}}

// Temp is a complete, fsynced, hashed file under root/.tmp that is not
// visible yet.
type Temp struct {
	store   *Store
	path    string
	size    int64
	modTime time.Time
	sums    map[Algorithm]string

	mu   sync.Mutex
	done bool // committed or discarded: the temp file is gone
}

var errTempDone = errors.New("blobfs: temp file is already committed or discarded")

// Size is the number of staged bytes.
func (t *Temp) Size() int64 { return t.size }

// Sum is the digest for a, in lower-case hex. It is "" when that algorithm
// was not asked for.
func (t *Temp) Sum(a Algorithm) string { return t.sums[a] }

// SHA256 is the SHA-256 digest, in lower-case hex.
func (t *Temp) SHA256() string { return t.sums[SHA256] }

// Open reads the staged bytes back. The caller closes the file. It fails
// after Commit or Discard.
func (t *Temp) Open() (*os.File, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return nil, errTempDone
	}
	return os.Open(t.path)
}

// Discard removes the temp file. It is safe to call more than once and
// after Commit, so it fits a defer.
func (t *Temp) Discard() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return
	}
	t.done = true
	os.Remove(t.path)
}

// commitAttempts is how often Commit makes the parents again when a
// concurrent Delete removed them under it.
const commitAttempts = 50

// Commit moves the file to rel and fsyncs the parent directory. Missing
// parents are made with mode 0o750; the file has mode 0o640.
//
// After a nil return or an ErrExists the temp file is gone. After any other
// error it is still there: call Discard. Commit works once.
//
// An error from the final directory fsync is returned although the file is
// already visible under rel.
func (t *Temp) Commit(rel string, mode Mode) error {
	rel, err := Clean(rel)
	if err != nil {
		return err
	}
	if mode != CreateOnly && mode != Replace {
		return fmt.Errorf("blobfs: commit %q: unknown mode %d", rel, mode)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return errTempDone
	}
	s := t.store
	target := s.abs(rel)
	parentRel := ""
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		parentRel = rel[:i]
	}
	// Directories that got a new entry and so need an fsync.
	toSync := []string{filepath.Dir(target)}

	for attempt := 0; ; attempt++ {
		if mode == CreateOnly {
			// link(2) never replaces: an existing target, also a symlink, is EEXIST.
			err = os.Link(t.path, target)
		} else {
			err = os.Rename(t.path, target)
		}
		if err == nil {
			break
		}
		if mode == CreateOnly && errors.Is(err, fs.ErrExist) {
			t.done = true
			os.Remove(t.path)
			return fmt.Errorf("%w: %q", ErrExists, rel)
		}
		if !errors.Is(err, fs.ErrNotExist) || attempt >= commitAttempts {
			return fmt.Errorf("blobfs: commit %q: %w", rel, err)
		}
		// ENOENT: a parent is missing. It was never made, or a concurrent
		// Delete just removed it as empty. Make it and try again.
		if _, statErr := os.Lstat(t.path); statErr != nil {
			return fmt.Errorf("blobfs: commit %q: temp file is gone: %w", rel, statErr)
		}
		made, mkErr := s.mkdirs(parentRel)
		toSync = append(toSync, made...)
		if mkErr != nil && !errors.Is(mkErr, fs.ErrNotExist) {
			return fmt.Errorf("blobfs: commit %q: %w", rel, mkErr)
		}
	}
	t.done = true
	if mode == CreateOnly {
		os.Remove(t.path) // the target is a second link to the same file
	}
	seen := map[string]bool{}
	for _, dir := range toSync {
		if s.unsynced {
			break
		}
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if err := syncDir(dir); err != nil {
			return fmt.Errorf("blobfs: commit %q: %w", rel, err)
		}
	}
	return nil
}

// mkdirs makes every missing directory of relDir, top down. It returns the
// directories that got a new entry, for fsync.
func (s *Store) mkdirs(relDir string) (changed []string, err error) {
	if relDir == "" {
		return nil, nil
	}
	dir := s.root
	for seg := range strings.SplitSeq(relDir, "/") {
		parent := dir
		dir = filepath.Join(dir, seg)
		err := os.Mkdir(dir, dirMode)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return changed, err
		}
		// Set the mode again: the umask may have cut it.
		if err := os.Chmod(dir, dirMode); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return changed, err
		}
		changed = append(changed, parent)
	}
	return changed, nil
}

// syncDir fsyncs a directory so a new entry in it survives a power loss. It
// fsyncs a file the same way.
// A directory that is gone is fine: a Delete removed the entry again.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		if isAbsent(err) {
			return nil
		}
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// Stage copies r to a new temp file in root/.tmp and hashes it in the same
// pass, with one fixed-size buffer. It checks MaxBytes, SHA256 and Size,
// then fsyncs and closes the file. On any error the temp file is removed:
// a failed check, a read error from r, or ctx ending (checked between reads).
func (s *Store) Stage(ctx context.Context, r io.Reader, o WriteOptions) (_ *Temp, err error) {
	hashes := map[Algorithm]hash.Hash{SHA256: sha256.New()}
	for _, a := range o.Hashes {
		if hashes[a] != nil {
			continue
		}
		h, err := newHash(a)
		if err != nil {
			return nil, err
		}
		hashes[a] = h
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f, err := os.CreateTemp(s.tmp, "stage-*")
	if err != nil {
		return nil, fmt.Errorf("blobfs: stage: %w", err)
	}
	path := f.Name()
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(path)
		}
	}()
	if err := f.Chmod(fileMode); err != nil {
		return nil, fmt.Errorf("blobfs: stage: %w", err)
	}

	if o.MaxBytes > 0 {
		// One byte more than the cap is enough to know the body is too long.
		r = io.LimitReader(r, o.MaxBytes+1)
	}
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			size += int64(n)
			if o.MaxBytes > 0 && size > o.MaxBytes {
				return nil, &TooLargeError{Limit: o.MaxBytes}
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return nil, fmt.Errorf("blobfs: stage: %w", err)
			}
			for _, h := range hashes {
				h.Write(buf[:n])
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, fmt.Errorf("blobfs: stage: read body: %w", rerr)
		}
	}

	if (o.CheckSize || o.Size > 0) && size != o.Size {
		return nil, fmt.Errorf("%w: got %d bytes, want %d", ErrSizeMismatch, size, o.Size)
	}
	sums := make(map[Algorithm]string, len(hashes))
	for a, h := range hashes {
		sums[a] = hex.EncodeToString(h.Sum(nil))
	}
	if o.SHA256 != "" && !strings.EqualFold(o.SHA256, sums[SHA256]) {
		return nil, fmt.Errorf("%w: got sha256 %s, want %s", ErrDigestMismatch, sums[SHA256], o.SHA256)
	}
	if !o.noSync && !s.unsynced {
		if err := f.Sync(); err != nil {
			return nil, fmt.Errorf("blobfs: stage: %w", err)
		}
	}
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("blobfs: stage: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("blobfs: stage: %w", err)
	}
	return &Temp{store: s, path: path, size: size, modTime: st.ModTime(), sums: sums}, nil
}

// Write is Stage then Commit. It returns the Info of the stored file, with
// Sums set. On any error nothing is left behind.
func (s *Store) Write(ctx context.Context, rel string, r io.Reader, mode Mode, o WriteOptions) (Info, error) {
	rel, err := Clean(rel)
	if err != nil {
		return Info{}, err
	}
	t, err := s.Stage(ctx, r, o)
	if err != nil {
		return Info{}, err
	}
	defer t.Discard()
	if err := t.Commit(rel, mode); err != nil {
		return Info{}, err
	}
	return Info{Rel: rel, Size: t.size, ModTime: t.modTime, Sums: t.sums}, nil
}
