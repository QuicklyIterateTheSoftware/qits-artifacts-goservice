package docs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
)

// A publish from a list (qits-5507): the body names files that this store
// holds already, and the version links to them. No byte moves.
//
//	Content-Type: application/json
//	{"files":[{"path":"a/b.html","sha256":"<64 hex>","size":123}]}
//
// The result is the one of a .tar.gz with the same files. A list with a file
// that ci-baselines lacks answers 422 and names every such hash:
//
//	{"message":"...","missing":["<64 hex>"]}

const (
	// baselines is the one repository a list takes its files from.
	baselines = "ci-baselines"
	// maxListBytes caps the body. 20000 files at 200 bytes each are 4 MB; the
	// rest is room for long paths.
	maxListBytes = 16 << 20
	// metaContentHash is the metadata key of a publisher's own content hash.
	metaContentHash = "content.hash"
)

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// lackingError: ci-baselines does not hold these blobs.
type lackingError struct{ hashes []string }

func (e *lackingError) Error() string {
	return fmt.Sprintf("%s lacks %d of the listed blobs; nothing was published", baselines, len(e.hashes))
}

type lackingAnswer struct {
	Message string   `json:"message"`
	Missing []string `json:"missing"`
}

func (e *lackingError) answer() lackingAnswer { return lackingAnswer{e.Error(), e.hashes} }

// lacks is a lackingError with each hash once, sorted.
func lacks(hashes []string) error {
	slices.Sort(hashes)
	return &lackingError{slices.Compact(hashes)}
}

// isList reports whether the body is a file list. Every other content type is
// a .tar.gz, as before there were lists.
func isList(r *http.Request) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == "application/json"
}

// readList reads and checks a file list, with the rules of unpack. When the
// publisher sent a content hash, the list must have that hash. (A .tar.gz
// keeps the header unchecked: publishers may hash other things. A list has
// only one hash, and a wrong one means a wrong list.)
func readList(body io.Reader, maxTotal int64, meta map[string]string) ([]bundleFile, error) {
	src := &source{r: io.LimitReader(body, maxListBytes+1)}
	out, err := decodeList(src, maxTotal)
	if src.n > maxListBytes {
		return nil, &refusal{413, fmt.Sprintf("the file list is over its cap of %d bytes", maxListBytes)}
	}
	if err != nil {
		var refused *refusal
		if errors.As(err, &refused) {
			return nil, err
		}
		if failed := src.failed(); failed != nil {
			return nil, failed
		}
		return nil, &refusal{400, `the body is not a file list {"files":[{"path","sha256","size"}]}: ` + strings.ReplaceAll(err.Error(), "\n", " ")}
	}
	if len(out) == 0 {
		return nil, &refusal{400, "the file list is empty — nothing to publish"}
	}
	if err := checkNesting(out); err != nil {
		return nil, err
	}
	if sent, ok := meta[metaContentHash]; ok {
		if hash := contentHash(out); sent != hash {
			return nil, &refusal{400, "the " + metaContentHash + " sent is " + sent + ", but the listed files have " + hash}
		}
	}
	return out, nil
}

// decodeList reads the list one file at a time, so a list that is too long
// ends early. An error that is no *refusal is about the JSON or the body.
func decodeList(src io.Reader, maxTotal int64) ([]bundleFile, error) {
	dec := json.NewDecoder(src)
	dec.DisallowUnknownFields()
	want := func(tokens ...json.Token) error {
		for _, token := range tokens {
			got, err := dec.Token()
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			if err != nil {
				return err
			}
			if got != token {
				return fmt.Errorf("found %v, want %v", got, token)
			}
		}
		return nil
	}
	if err := want(json.Delim('{'), "files", json.Delim('[')); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []bundleFile
	var total int64
	for dec.More() {
		var file struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
			Size   *int64 `json:"size"`
		}
		if err := dec.Decode(&file); err != nil {
			return nil, err
		}
		path, err := relativise(file.Path)
		if err != nil {
			return nil, err
		}
		if _, err := blobfs.CleanTree(path); err != nil {
			return nil, refuseUnsafe(file.Path)
		}
		if seen[path] {
			return nil, refuseTwice(path)
		}
		seen[path] = true
		if len(seen) > maxFiles {
			return nil, refuseTooMany()
		}
		if !sha256Hex.MatchString(file.SHA256) {
			return nil, &refusal{400, "the sha256 of '" + path + "' is not 64 lower-case hex digits"}
		}
		if file.Size == nil || *file.Size < 0 {
			return nil, &refusal{400, "'" + path + "' has no valid size"}
		}
		if *file.Size > maxTotal-total {
			return nil, refuseOverCap(maxTotal, path, len(seen))
		}
		total += *file.Size
		out = append(out, bundleFile{Path: path, SHA256: file.SHA256, Size: *file.Size, MediaType: mediaTypeOf(path)})
	}
	if err := want(json.Delim(']'), json.Delim('}')); err != nil {
		return nil, err
	}
	switch _, err := dec.Token(); err {
	case io.EOF:
		return out, nil
	case nil:
		return nil, errors.New("there is more after the list")
	default:
		return nil, err
	}
}

// checkNesting refuses a path that is both a file and a directory.
func checkNesting(list []bundleFile) error {
	files := make(map[string]bool, len(list))
	for _, f := range list {
		files[f.Path] = true
	}
	for _, f := range list {
		for i, c := range f.Path {
			if c == '/' && files[f.Path[:i]] {
				return refuseUnsafe(f.Path)
			}
		}
	}
	return nil
}

// contentHash is the content hash that qits-release-service sends with a docs
// site: the SHA-256 of the lines "<path>\0<sha256>\n", in byte order of path.
func contentHash(list []bundleFile) string {
	sorted := slices.Clone(list)
	slices.SortFunc(sorted, func(a, b bundleFile) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.New()
	for _, f := range sorted {
		fmt.Fprintf(h, "%s\x00%s\n", f.Path, f.SHA256)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// linkBaselines links every listed file into the tree. The GC may delete a
// blob between the look-up and its link: that is a missing blob too. Once
// linked, the file stays whatever happens to the blob.
func linkBaselines(ctx context.Context, d *app.Deps, tree *blobfs.TempTree, list []bundleFile) error {
	ids := make([]string, len(list))
	for i, f := range list {
		ids[i] = f.SHA256
	}
	slices.Sort(ids)
	held, err := blobs.Files(ctx, d.DB, baselines, slices.Compact(ids))
	if err != nil {
		return err
	}
	var missing []string
	for _, f := range list {
		blob, ok := held[f.SHA256]
		if !ok {
			missing = append(missing, f.SHA256)
		} else if blob.Size != f.Size {
			return &refusal{400, fmt.Sprintf("'%s' is listed with %d bytes, but its blob has %d", f.Path, f.Size, blob.Size)}
		}
	}
	if len(missing) > 0 {
		return lacks(missing)
	}
	for _, f := range list {
		err := tree.Link(ctx, held[f.SHA256].Path, f.Path)
		if errors.Is(err, blobfs.ErrNotFound) {
			missing = append(missing, f.SHA256)
		} else if err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		return lacks(missing)
	}
	return nil
}
