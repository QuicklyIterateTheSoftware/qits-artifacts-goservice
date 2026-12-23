package blobfs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"os"
	"time"
)

// Partial is a temp file under root/.tmp that is still being written, and
// that others may read meanwhile. Stage hides its file until it is complete;
// a Partial is for a body that must go out while it comes in
// (internal/fill).
//
// One goroutine writes. Any number may ReadAt at the same time, below the
// size the writer told them; the file stays readable until Close, also after
// Commit or Discard took its name away.
//
// CleanTemp goes by the last write, so a file that grows is never old, and
// one that a crash left behind is removed like any other.
type Partial struct {
	store *Store
	file  *os.File
	sum   hash.Hash
	size  int64
}

// Partial makes an empty temp file.
func (s *Store) Partial() (*Partial, error) {
	f, err := os.CreateTemp(s.tmp, "partial-*")
	if err != nil {
		return nil, fmt.Errorf("blobfs: partial: %w", err)
	}
	p := &Partial{store: s, file: f, sum: sha256.New()}
	if err := f.Chmod(fileMode); err != nil {
		p.Discard()
		p.Close()
		return nil, fmt.Errorf("blobfs: partial: %w", err)
	}
	return p, nil
}

// Write appends b and hashes it. After an error the file is of no more use:
// Discard it.
func (p *Partial) Write(b []byte) (int, error) {
	n, err := p.file.Write(b)
	p.sum.Write(b[:n])
	p.size += int64(n)
	if err != nil {
		return n, fmt.Errorf("blobfs: partial: %w", err)
	}
	return n, nil
}

// ReadAt reads bytes that were written before.
func (p *Partial) ReadAt(b []byte, off int64) (int, error) { return p.file.ReadAt(b, off) }

// Size is the number of bytes written so far.
func (p *Partial) Size() int64 { return p.size }

// SHA256 is the digest of the bytes written so far, in lower-case hex.
func (p *Partial) SHA256() string { return hex.EncodeToString(p.sum.Sum(nil)) }

// Finish fsyncs the complete file and hands its name to a Temp, to commit or
// discard as one from Stage. Write no more after it. The Temp has the SHA256
// sum only.
func (p *Partial) Finish() (*Temp, error) {
	if !p.store.unsynced {
		if err := p.file.Sync(); err != nil {
			return nil, fmt.Errorf("blobfs: partial: %w", err)
		}
	}
	return &Temp{
		store: p.store, path: p.file.Name(), size: p.size, modTime: time.Now(),
		sums: map[Algorithm]string{SHA256: p.SHA256()},
	}, nil
}

// Discard removes the file's name. Do not call it after Finish: the name is
// the Temp's then.
func (p *Partial) Discard() { os.Remove(p.file.Name()) }

// Close ends the reading. It does not remove the file.
func (p *Partial) Close() error { return p.file.Close() }
