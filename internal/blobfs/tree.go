package blobfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// TempTree is a directory under root/.tmp that is filled file by file and
// then moved to its final place in one rename. Use it for an artifact that
// is a whole tree (an unpacked docs bundle): a reader never sees half of it.
// A crash before Commit leaves only the temp directory; CleanTemp removes it
// later by age.
type TempTree struct {
	store *Store
	dir   string
	link  func(from, to string) error // os.Link; a test sets another

	mu   sync.Mutex
	done bool
}

// StageTree makes an empty temp directory.
func (s *Store) StageTree() (*TempTree, error) {
	dir, err := os.MkdirTemp(s.tmp, "tree-*")
	if err != nil {
		return nil, fmt.Errorf("blobfs: stage tree: %w", err)
	}
	if err := os.Chmod(dir, dirMode); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("blobfs: stage tree: %w", err)
	}
	return &TempTree{store: s, dir: dir, link: os.Link}, nil
}

// CleanTree checks a path inside a tree. It is Clean, but a first segment may
// start with a dot (.nojekyll): the tree is not at the volume's root.
func CleanTree(rel string) (string, error) {
	if _, err := Clean("tree/" + rel); err != nil || rel == "" {
		return "", badPath(rel, "not a safe path inside a tree")
	}
	return rel, nil
}

// Write stores r as the file rel inside the tree. rel is checked with
// CleanTree, so it cannot leave the tree. It stages the bytes as Stage does (hashes,
// MaxBytes), but without a fsync per file: Commit syncs the file system once.
// It then links them into the tree, create-only: a second
// file at the same rel is ErrExists, and a file where a directory is needed
// (or the reverse) is ErrBadPath.
func (t *TempTree) Write(ctx context.Context, rel string, r io.Reader, o WriteOptions) (Info, error) {
	if _, err := CleanTree(rel); err != nil {
		return Info{}, err
	}
	o.noSync = true
	temp, err := t.store.Stage(ctx, r, o)
	if err != nil {
		return Info{}, err
	}
	defer temp.Discard()
	if err := t.place(temp.path, rel, os.Link); err != nil {
		return Info{}, err
	}
	return Info{Rel: rel, Size: temp.size, ModTime: temp.modTime, Sums: temp.sums}, nil
}

// Link puts the volume's file from into the tree as rel, as a hard link: no
// byte is copied, and deleting one of the two leaves the other. No file of
// the volume is ever changed in place, so the link keeps its bytes. rel has
// the rules and errors of Write. A from that is not there is ErrNotFound.
//
// A file system caps the links of one file (ext4: 65000). Past the cap the
// bytes are copied.
func (t *TempTree) Link(ctx context.Context, from, rel string) error {
	from, err := Clean(from)
	if err != nil {
		return err
	}
	if _, err := CleanTree(rel); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	source := t.store.abs(from)
	err = t.place(source, rel, t.link)
	switch {
	case errors.Is(err, syscall.EMLINK):
		f, _, err := t.store.OpenFile(from)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = t.Write(ctx, rel, f, WriteOptions{})
		return err
	case errors.Is(err, fs.ErrNotExist):
		// The source, or the tree itself?
		if _, statErr := os.Lstat(source); isAbsent(statErr) {
			return notFound(from, statErr)
		}
	}
	return err
}

// place links the file at source into the tree as rel, create-only.
func (t *TempTree) place(source, rel string, link func(from, to string) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return errTempDone
	}
	target := filepath.Join(t.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), dirMode); err != nil {
		if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, fs.ErrExist) {
			return badPath(rel, "a file is in the way of a directory")
		}
		return fmt.Errorf("blobfs: tree write %q: %w", rel, err)
	}
	switch err := link(source, target); {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		if st, statErr := os.Lstat(target); statErr == nil && st.IsDir() {
			return badPath(rel, "a directory is in the way of a file")
		}
		return fmt.Errorf("%w: %q", ErrExists, rel)
	case errors.Is(err, syscall.ENOTDIR):
		return badPath(rel, "a file is in the way of a directory")
	default:
		return fmt.Errorf("blobfs: tree write %q: %w", rel, err)
	}
}

// Commit moves the tree to rel in one rename and fsyncs the directories.
// The target must not be there: an existing file or a directory that holds
// something is ErrExists (rename(2) replaces only an empty directory). After
// a nil return the temp directory is gone. After an error it is still there:
// call Discard.
func (t *TempTree) Commit(rel string) error {
	rel, err := Clean(rel)
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return errTempDone
	}
	s := t.store
	if !s.unsynced {
		if err := syncTree(t.dir); err != nil {
			return fmt.Errorf("blobfs: commit tree %q: %w", rel, err)
		}
	}
	target := s.abs(rel)
	parentRel := ""
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		parentRel = rel[:i]
	}
	toSync := []string{filepath.Dir(target)}
	for attempt := 0; ; attempt++ {
		err = os.Rename(t.dir, target)
		if err == nil {
			break
		}
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("%w: %q", ErrExists, rel)
		}
		if !errors.Is(err, fs.ErrNotExist) || attempt >= commitAttempts {
			return fmt.Errorf("blobfs: commit tree %q: %w", rel, err)
		}
		// A parent is missing, or a concurrent Delete removed it as empty.
		made, mkErr := s.mkdirs(parentRel)
		toSync = append(toSync, made...)
		if mkErr != nil && !errors.Is(mkErr, fs.ErrNotExist) {
			return fmt.Errorf("blobfs: commit tree %q: %w", rel, mkErr)
		}
	}
	t.done = true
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
			return fmt.Errorf("blobfs: commit tree %q: %w", rel, err)
		}
	}
	return nil
}

// Discard removes the temp directory. It is safe to call more than once and
// after Commit, so it fits a defer.
func (t *TempTree) Discard() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return
	}
	t.done = true
	os.RemoveAll(t.dir)
}

// treeSyncs is how many fsyncs of one tree run at the same time. One after
// the other, a docs site of 20000 files took minutes on a slow disk; in
// parallel the file system joins them into few journal commits. syncfs(2)
// was fast too, but it also flushes what every other process wrote, which on
// a busy shared disk took longer than a small site.
const treeSyncs = 16

// syncTree fsyncs every file and directory of the tree, so the tree survives
// a crash after the rename.
func syncTree(dir string) error {
	paths := make(chan string)
	errs := make(chan error, treeSyncs)
	var wg sync.WaitGroup
	for range treeSyncs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var first error
			for p := range paths {
				if first == nil {
					first = syncDir(p)
				}
			}
			errs <- first
		}()
	}
	walkErr := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() || e.Type().IsRegular() {
			paths <- path
		}
		return nil
	})
	close(paths)
	wg.Wait()
	close(errs)
	if walkErr != nil {
		return walkErr
	}
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
