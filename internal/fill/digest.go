package fill

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
)

// Digest is what a file must hash to. Make one with SHA256 or GitBlob.
type Digest struct {
	git bool
	hex string
}

// SHA256 is the SHA-256 of the bytes, in hex.
func SHA256(hex string) Digest { return Digest{hex: strings.ToLower(hex)} }

// GitBlob is the id git gives the file, in hex: the SHA-1 of "blob <size>",
// a NUL byte and the bytes. Hugging Face names small files by it.
func GitBlob(hex string) Digest { return Digest{git: true, hex: strings.ToLower(hex)} }

func (d Digest) check(size int64) error {
	want := 32
	if d.git {
		want = sha1.Size
	}
	if raw, err := hex.DecodeString(d.hex); err != nil || len(raw) != want {
		return fmt.Errorf("fill: bad digest %q", d.hex)
	}
	if d.git && size < 0 {
		return errors.New("fill: a git blob digest needs the size")
	}
	return nil
}

// allows reports whether a stored file with this SHA-256 can be the wanted
// one. A git blob id cannot be compared with it, so it allows any.
func (d Digest) allows(sha256 string) bool { return d.git || d.hex == sha256 }

// extra is the hash to run beside the SHA-256 that every file gets, or nil.
func (d Digest) extra(size int64) hash.Hash {
	if !d.git {
		return nil
	}
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", size)
	return h
}

// verify compares the digest of the complete file.
func (d Digest) verify(sha256 string, extra hash.Hash) error {
	got, name := sha256, "sha256"
	if d.git {
		got, name = hex.EncodeToString(extra.Sum(nil)), "git blob"
	}
	if got != d.hex {
		return fmt.Errorf("%w: got %s %s, want %s", blobfs.ErrDigestMismatch, name, got, d.hex)
	}
	return nil
}
