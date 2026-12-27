package docs

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// maxFiles is the Java service's cap on the files of one bundle.
const maxFiles = 20000

// bundleFile is one unpacked file of a bundle.
type bundleFile struct {
	Path, SHA256, MediaType string
	Size                    int64
}

// refusal is a publish the rules refuse: the status and the sentence.
type refusal struct {
	status  int
	message string
}

func (e *refusal) Error() string { return e.message }

// errCeiling: the upload passed the global body ceiling (the bare 413).
var errCeiling = errors.New("docs: the upload is over the global ceiling")

// source is the upload body. It counts the bytes and keeps the first read
// error, so a failed upload is told apart from a broken archive.
type source struct {
	r   io.Reader
	n   int64
	err error
}

func (s *source) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.n += int64(n)
	if err != nil && err != io.EOF && s.err == nil {
		s.err = err
	}
	return n, err
}

// explain names why reading the archive failed, in the Java service's words.
func (s *source) explain(err error) error {
	if failed := s.failed(); failed != nil {
		return failed
	}
	if s.n == 0 {
		return &refusal{400, "an empty body is not a docs bundle"}
	}
	return &refusal{400, "the bundle is not a readable .tar.gz: " + err.Error()}
}

// failed is the answer to an upload whose body could not be read to its end,
// else nil.
func (s *source) failed() error {
	switch {
	case errors.Is(s.err, httpkit.ErrCeiling):
		return errCeiling
	case s.err != nil:
		return &refusal{400, "the upload stream failed: " + s.err.Error()}
	}
	return nil
}

// The refusals that a .tar.gz and a file list share.

func refuseTwice(path string) error {
	return &refusal{400, "the bundle carries '" + path + "' more than once"}
}

func refuseTooMany() error {
	return &refusal{400, fmt.Sprintf("the bundle carries more than %d files — that is not a docs site", maxFiles)}
}

func refuseOverCap(maxTotal int64, path string, file int) error {
	return &refusal{413, fmt.Sprintf("the bundle exceeds the docs bundle cap of %d bytes uncompressed (qits.artifacts.docs.max-bundle-size); it passed the cap at '%s', file %d", maxTotal, path, file)}
}

func refuseUnsafe(raw string) error {
	return &refusal{400, "the bundle carries a path this store cannot keep as a file: " + raw}
}

// budget reads one file of the archive and stops when the bundle's budget
// of unpacked bytes is used up.
type budget struct {
	r    io.Reader
	left int64
	over bool
	err  error // the first read error of the archive that is not io.EOF
}

var errOverBudget = errors.New("docs: the bundle is over its cap")

func (b *budget) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		b.over = true
		return 0, errOverBudget
	}
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// unpack reads the gzipped tar from src, forward and once, and writes every
// regular file into tree. Nothing is ever written outside the tree:
//   - only regular files are taken; directories, symlinks, hard links and
//     devices are skipped, so no link exists that a later entry could follow;
//   - a name that is absolute or holds a ".." segment is refused;
//   - every name is checked again by the volume layer (blobfs), which also
//     refuses what a file system cannot keep safely.
//
// maxTotal caps the unpacked bytes of the whole bundle, and so of each file.
// Memory use is one copy buffer, whatever the bundle holds.
func unpack(ctx context.Context, tree *blobfs.TempTree, src *source, maxTotal int64) ([]bundleFile, error) {
	zr, err := gzip.NewReader(bufio.NewReaderSize(src, 64<<10))
	if err != nil {
		return nil, src.explain(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	seen := map[string]bool{}
	var out []bundleFile
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, src.explain(err)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeCont, tar.TypeGNUSparse:
		default:
			continue // a directory, a link, a device: not a file of the site
		}
		path, err := relativise(hdr.Name)
		if err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		if seen[path] {
			return nil, refuseTwice(path)
		}
		seen[path] = true
		if len(seen) > maxFiles {
			return nil, refuseTooMany()
		}
		file := &budget{r: tr, left: maxTotal - total}
		info, err := tree.Write(ctx, path, file, blobfs.WriteOptions{})
		switch {
		case err == nil:
		case file.over:
			return nil, refuseOverCap(maxTotal, path, len(seen))
		case file.err != nil:
			return nil, src.explain(file.err)
		case errors.Is(err, blobfs.ErrBadPath), errors.Is(err, blobfs.ErrExists):
			// The Java service keeps paths as database rows and takes these.
			// Here a path is a real file, so it must be a safe file name.
			return nil, refuseUnsafe(hdr.Name)
		default:
			return nil, err // the volume failed, or the request ended
		}
		total += info.Size
		out = append(out, bundleFile{Path: path, SHA256: info.Sums[blobfs.SHA256], Size: info.Size, MediaType: mediaTypeOf(path)})
	}
	// The Java service reads the whole body before it looks at the archive:
	// a body that fails after the archive's end is still a failed upload.
	if _, err := io.Copy(io.Discard, src); err != nil {
		return nil, src.explain(err)
	}
	return out, nil
}

// relativise turns a tar entry name into the file's path in the site, as
// the Java service does: backslashes become slashes, every leading "./" and
// every trailing "/" goes. "" means: not a file of the site (the root entry).
func relativise(raw string) (string, error) {
	path := strings.ReplaceAll(raw, `\`, "/")
	for strings.HasPrefix(path, "./") {
		path = path[2:]
	}
	path = strings.TrimRight(path, "/")
	if path == "" || path == "." {
		return "", nil
	}
	if strings.HasPrefix(path, "/") {
		return "", &refusal{400, "the bundle carries an absolute path: " + raw}
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == ".." {
			return "", &refusal{400, "the bundle carries a traversing path: " + raw}
		}
	}
	return path, nil
}
