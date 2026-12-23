package pypi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/fill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// maxMetadataBytes is the limit of a .metadata file.
const maxMetadataBytes = 16 << 20

// known is for an answer from the index alone: the file was never fetched.
const known fill.Origin = "known"

// volumePath is where the file at rel (<2>/<2>/<60>/<filename>) is stored.
func volumePath(repository, rel string) (string, error) {
	return repositories.Path(repositories.PyPIProxy, repository, append([]string{"files"}, strings.Split(rel, "/")...)...)
}

// file serves the file, or its .metadata, at rel.
func (h *handler) file(w http.ResponseWriter, r *http.Request, repository, rel string) error {
	ctx := r.Context()
	base, isMetadata := strings.CutSuffix(rel, metadataSuffix)
	if !filePath.MatchString(base) {
		return errNotFound
	}
	path, err := volumePath(repository, base)
	if err != nil {
		return err
	}
	row, err := h.d.Queries().PypiGetFile(ctx, path)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	sha, size, limit := row.Sha256, int64(fill.UnknownSize), h.d.Config.Limits.PyPIFile
	if row.SizeBytes != nil {
		size = *row.SizeBytes
	}
	if isMetadata {
		if row.MetadataSha256 == nil {
			return errNotFound
		}
		path += metadataSuffix
		sha, size, limit = *row.MetadataSha256, fill.UnknownSize, maxMetadataBytes
	}

	header := w.Header()
	etag := `"` + sha + `"`
	setHeaders := func() {
		header.Set("ETag", etag)
		header.Set("Cache-Control", "public, max-age=31536000, immutable")
		header.Set("Content-Type", "application/octet-stream")
	}
	notModified := strings.Contains(r.Header.Get("If-None-Match"), etag)
	if notModified || r.Method == http.MethodHead {
		stored, err := h.d.Files.Get(ctx, path)
		origin := known
		switch {
		case err == nil:
			origin = fill.Hit
			size = stored.SizeBytes
			if err := h.d.Files.Touch(ctx, path); err != nil {
				h.d.Log.Warn("pypi: the access time was not written", "path", path, "error", err)
			}
		case !errors.Is(err, files.ErrNotFound):
			return err
		}
		setHeaders()
		h.answered(repository, "files/"+rel, origin)
		if notModified {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		header.Set("Accept-Ranges", "bytes")
		if size >= 0 {
			header.Set("Content-Length", strconv.FormatInt(size, 10))
		}
		w.WriteHeader(http.StatusOK)
		return nil
	}

	blob, err := h.fills.Open(ctx, fill.Spec{
		File:     files.New{Path: path, Repository: repository, ContentType: "application/octet-stream"},
		Digest:   fill.SHA256(sha),
		Size:     size,
		MaxBytes: limit,
		Get: func(ctx context.Context, header http.Header) (*http.Response, error) {
			return h.upstream.Do(ctx, http.MethodGet, h.d.Config.Mirror.PyPIFilesUpstream+"/"+rel, header)
		},
	})
	if err != nil {
		return err
	}
	defer blob.Close()
	setHeaders()
	h.answered(repository, "files/"+rel, blob.Origin())
	if err := blob.Serve(w, r, h.d.Config.DownloadStallTimeout); err != nil {
		// The error answer must not be kept as the immutable file.
		header.Del("ETag")
		header.Del("Cache-Control")
		return err
	}
	return nil
}

// VersionOf reads the version out of a file name of project. Without one it
// is the file name.
func VersionOf(project, filename string) string {
	stem, wheel := strings.CutSuffix(filename, ".whl")
	if !wheel {
		stem, wheel = strings.CutSuffix(stem, ".egg")
	}
	for _, ext := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tgz", ".zip", ".exe", ".msi"} {
		stem = strings.TrimSuffix(stem, ext)
	}
	for i, c := range stem {
		if c == '-' && normalize(stem[:i]) == project {
			version := stem[i+1:]
			if wheel {
				version, _, _ = strings.Cut(version, "-")
			}
			return version
		}
	}
	return filename
}
