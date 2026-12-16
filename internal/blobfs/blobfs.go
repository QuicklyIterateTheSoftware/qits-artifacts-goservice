// Package blobfs stores artifact bytes as plain files under one root
// directory.
//
// Two processes write the same root during a deploy. So every write goes to
// a temp file with a unique name in root/.tmp, is fsynced, and only then is
// linked (create-only) or renamed (replace) to its final path. A final path
// never shows a half-written file. A crash before the commit leaves only a
// temp file; CleanTemp removes it later by age.
package blobfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrNotFound: no such file. Also returned when the path is a directory
	// or a symlink.
	ErrNotFound = errors.New("blobfs: not found")
	// ErrExists: a CreateOnly commit found the target already there.
	ErrExists = errors.New("blobfs: already exists")
	// ErrBadPath: a relative path that is not safe. See Clean.
	ErrBadPath = errors.New("blobfs: bad path")
	// ErrDigestMismatch: WriteOptions.SHA256 was set and the bytes hash to
	// something else.
	ErrDigestMismatch = errors.New("blobfs: digest mismatch")
	// ErrSizeMismatch: a size was expected and the byte count differs.
	ErrSizeMismatch = errors.New("blobfs: size mismatch")
)

// TooLargeError: the body passed WriteOptions.MaxBytes. Limit is the cap.
type TooLargeError struct{ Limit int64 }

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("Upload exceeds the repository type's size cap of %d bytes", e.Limit)
}

const (
	tmpDir   = ".tmp"
	dirMode  = 0o750
	fileMode = 0o640
)

// Store is one volume. It is safe for concurrent use and for two processes
// on one root.
type Store struct {
	root string
	tmp  string
	// unsynced leaves every fsync out (Unsynced).
	unsynced bool
}

// Open makes root and root/.tmp (mode 0o750) and returns the store.
func Open(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("blobfs: open %q: %w", root, err)
	}
	if err := os.MkdirAll(abs, dirMode); err != nil {
		return nil, fmt.Errorf("blobfs: open: %w", err)
	}
	s := &Store{root: abs, tmp: filepath.Join(abs, tmpDir)}
	switch err := os.Mkdir(s.tmp, dirMode); {
	case err == nil:
		// Set the mode again: the umask may have cut it.
		if err := os.Chmod(s.tmp, dirMode); err != nil {
			return nil, fmt.Errorf("blobfs: open: %w", err)
		}
	case !errors.Is(err, fs.ErrExist):
		return nil, fmt.Errorf("blobfs: open: %w", err)
	}
	if err := s.Ping(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

// Unsynced returns the store on the same root with every fsync left out:
// a test's volume, which no power loss reaches, as the tests' Postgres runs
// with fsync off (pgtest). Under a memory limit with other writers, one
// publish's fsyncs took seconds (qits-4027). The service never calls it.
func (s *Store) Unsynced() *Store {
	c := *s
	c.unsynced = true
	return &c
}

// Root is the absolute path of the root directory.
func (s *Store) Root() string { return s.root }

// Abs is the absolute path of rel, checked with Clean. Use it only to hand
// a directory to a library that must own it.
func (s *Store) Abs(rel string) (string, error) {
	rel, err := Clean(rel)
	if err != nil {
		return "", err
	}
	return s.abs(rel), nil
}

// abs joins an already cleaned rel onto the root.
func (s *Store) abs(rel string) string {
	return filepath.Join(s.root, filepath.FromSlash(rel))
}

// Ping reports whether root and root/.tmp are there and are directories.
func (s *Store) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, dir := range []string{s.root, s.tmp} {
		st, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("blobfs: ping: %w", err)
		}
		if !st.IsDir() {
			return fmt.Errorf("blobfs: ping: %s is not a directory", dir)
		}
	}
	return nil
}

// Info describes one stored file.
type Info struct {
	Rel     string
	Size    int64
	ModTime time.Time
	// Sums is set by Write only. Stat, OpenFile and Walk leave it nil.
	Sums map[Algorithm]string
}

// OpenFile opens a stored file for reading. Only a regular file opens: a
// directory or a symlink is ErrNotFound. The caller closes the file.
func (s *Store) OpenFile(rel string) (*os.File, Info, error) {
	rel, err := Clean(rel)
	if err != nil {
		return nil, Info{}, err
	}
	f, err := os.OpenFile(s.abs(rel), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, Info{}, notFound(rel, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, Info{}, fmt.Errorf("blobfs: open %q: %w", rel, err)
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, Info{}, fmt.Errorf("%w: %q", ErrNotFound, rel)
	}
	return f, Info{Rel: rel, Size: st.Size(), ModTime: st.ModTime()}, nil
}

// Stat describes a stored file. It is ErrNotFound when the file is absent
// or is not a regular file.
func (s *Store) Stat(rel string) (Info, error) {
	rel, err := Clean(rel)
	if err != nil {
		return Info{}, err
	}
	st, err := os.Lstat(s.abs(rel))
	if err != nil {
		return Info{}, notFound(rel, err)
	}
	if !st.Mode().IsRegular() {
		return Info{}, fmt.Errorf("%w: %q", ErrNotFound, rel)
	}
	return Info{Rel: rel, Size: st.Size(), ModTime: st.ModTime()}, nil
}

// Exists reports whether rel is a stored regular file.
func (s *Store) Exists(rel string) (bool, error) {
	_, err := s.Stat(rel)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrNotFound):
		return false, nil
	}
	return false, err
}

// SHA256Of hashes a stored file by reading it. The result is lower-case hex.
func (s *Store) SHA256Of(ctx context.Context, rel string) (string, error) {
	f, _, err := s.OpenFile(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(*bp)
		h.Write((*bp)[:n])
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", fmt.Errorf("blobfs: hash %q: %w", rel, err)
		}
	}
}

// Delete removes one file, then every parent directory that became empty.
// It never removes the root. An absent file is nil. A directory at rel is
// left alone and is also nil: there is no file to remove.
func (s *Store) Delete(rel string) error {
	rel, err := Clean(rel)
	if err != nil {
		return err
	}
	// unlink(2), not os.Remove: os.Remove would also remove an empty directory.
	err = syscall.Unlink(s.abs(rel))
	switch {
	case err == nil, errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENOTDIR):
	case errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.EPERM) && s.isDir(rel):
		return nil
	default:
		return fmt.Errorf("blobfs: delete %q: %w", rel, err)
	}
	s.pruneParents(rel)
	return nil
}

func (s *Store) isDir(rel string) bool {
	st, err := os.Lstat(s.abs(rel))
	return err == nil && st.IsDir()
}

// pruneParents removes the empty parent directories of rel, deepest first.
// It stops at the first one that is not empty, and always below the root.
// A Commit may put a file into such a directory at the same moment: then
// rmdir fails and the directory stays.
func (s *Store) pruneParents(rel string) {
	for {
		i := strings.LastIndexByte(rel, '/')
		if i < 0 {
			return
		}
		rel = rel[:i]
		err := syscall.Rmdir(s.abs(rel))
		if err != nil && !errors.Is(err, syscall.ENOENT) {
			return
		}
	}
}

// DeleteTree removes the whole directory tree at rel. It first renames the
// tree to a unique name under root/.tmp, so readers never see half a tree,
// then removes it, then removes empty parents as Delete does. An absent rel
// is nil. A single file at rel is removed too.
func (s *Store) DeleteTree(rel string) error {
	rel, err := Clean(rel)
	if err != nil {
		return err
	}
	holder, err := os.MkdirTemp(s.tmp, "del-*")
	if err != nil {
		return fmt.Errorf("blobfs: delete tree %q: %w", rel, err)
	}
	// If the process dies from here on, CleanTemp removes the holder by age.
	err = os.Rename(s.abs(rel), filepath.Join(holder, "tree"))
	if rmErr := os.RemoveAll(holder); err == nil && rmErr != nil {
		return fmt.Errorf("blobfs: delete tree %q: %w", rel, rmErr)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("blobfs: delete tree %q: %w", rel, err)
	}
	s.pruneParents(rel)
	return nil
}

// Walk calls fn for every regular file under rel, with paths relative to
// the root. A rel of "" walks the whole volume. The order is the byte order
// of the full relative paths (the order of a "C" collation sort). Walk
// never enters root/.tmp or any other top-level name that starts with a
// dot, and it does not follow symlinks. An absent rel is no files and nil.
// When fn returns fs.SkipAll, Walk stops and returns nil.
func (s *Store) Walk(rel string, fn func(Info) error) error {
	if rel != "" {
		var err error
		if rel, err = Clean(rel); err != nil {
			return err
		}
		st, err := os.Lstat(s.abs(rel))
		switch {
		case err != nil:
			if isAbsent(err) {
				return nil
			}
			return fmt.Errorf("blobfs: walk %q: %w", rel, err)
		case st.Mode().IsRegular():
			err = fn(Info{Rel: rel, Size: st.Size(), ModTime: st.ModTime()})
		case st.IsDir():
			err = s.walkDir(rel, fn)
		}
		if err == fs.SkipAll {
			return nil
		}
		return err
	}
	if err := s.walkDir("", fn); err != fs.SkipAll {
		return err
	}
	return nil
}

func (s *Store) walkDir(rel string, fn func(Info) error) error {
	dir := s.root
	if rel != "" {
		dir = s.abs(rel)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if isAbsent(err) {
			return nil // removed while we walked
		}
		return fmt.Errorf("blobfs: walk %q: %w", rel, err)
	}
	// A directory sorts as "name/", so the whole walk is in path byte order:
	// "a-b" comes before "a/b", as it does when the full paths are sorted.
	key := func(e fs.DirEntry) string {
		if e.IsDir() {
			return e.Name() + "/"
		}
		return e.Name()
	}
	sort.Slice(entries, func(i, j int) bool { return key(entries[i]) < key(entries[j]) })
	for _, e := range entries {
		name := e.Name()
		if rel == "" && strings.HasPrefix(name, ".") {
			continue // reserved: .tmp
		}
		child := name
		if rel != "" {
			child = rel + "/" + name
		}
		switch {
		case e.IsDir():
			if err := s.walkDir(child, fn); err != nil {
				return err
			}
		case e.Type().IsRegular():
			st, err := e.Info()
			if err != nil {
				if isAbsent(err) {
					continue // removed while we walked
				}
				return fmt.Errorf("blobfs: walk %q: %w", child, err)
			}
			if err := fn(Info{Rel: child, Size: st.Size(), ModTime: st.ModTime()}); err != nil {
				return err
			}
		}
	}
	return nil
}

// TreeSize is the number of regular files under rel and their total bytes.
func (s *Store) TreeSize(rel string) (files, bytes int64, err error) {
	err = s.Walk(rel, func(i Info) error {
		files++
		bytes += i.Size
		return nil
	})
	return files, bytes, err
}

// CleanTemp removes the entries of root/.tmp that were last modified more
// than olderThan ago, and returns how many it removed. A younger entry may
// belong to the other process and stays. An entry that vanishes while
// CleanTemp runs is not an error.
func (s *Store) CleanTemp(olderThan time.Duration) (int, error) {
	entries, err := os.ReadDir(s.tmp)
	if err != nil {
		return 0, fmt.Errorf("blobfs: clean temp: %w", err)
	}
	cutoff := time.Now().Add(-olderThan)
	removed := 0
	var firstErr error
	for _, e := range entries {
		st, err := e.Info()
		if err != nil {
			if !isAbsent(err) && firstErr == nil {
				firstErr = fmt.Errorf("blobfs: clean temp: %w", err)
			}
			continue
		}
		if !st.ModTime().Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.tmp, e.Name())); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("blobfs: clean temp: %w", err)
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}

// Usage is the size and the free space of the filesystem that holds the
// root. AvailableBytes is what a process without root rights can still use.
type Usage struct{ TotalBytes, FreeBytes, AvailableBytes uint64 }

// Usage reads the filesystem numbers with statfs on the root.
func (s *Store) Usage() (Usage, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.root, &st); err != nil {
		return Usage{}, fmt.Errorf("blobfs: usage: %w", err)
	}
	unit := uint64(st.Frsize)
	if unit == 0 {
		unit = uint64(st.Bsize)
	}
	return Usage{
		TotalBytes:     st.Blocks * unit,
		FreeBytes:      st.Bfree * unit,
		AvailableBytes: st.Bavail * unit,
	}, nil
}

// isAbsent reports whether err says that the path is not there.
func isAbsent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// notFound turns "absent" and "is a symlink" into ErrNotFound.
func notFound(rel string, err error) error {
	if isAbsent(err) || errors.Is(err, syscall.ELOOP) {
		return fmt.Errorf("%w: %q", ErrNotFound, rel)
	}
	return fmt.Errorf("blobfs: %q: %w", rel, err)
}
