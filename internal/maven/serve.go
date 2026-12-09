package maven

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"hash"
	"io"
	"net/http"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// checksumHashes are computed while a file is staged, so a checksum GET
// reads a column and does not hash the file again.
var checksumHashes = []blobfs.Algorithm{blobfs.SHA1, blobfs.MD5, blobfs.SHA512}

// answer is a refusal: a status and one plain-text sentence.
type answer struct {
	status  int
	message string
}

// serve answers GET and HEAD. The order of the checks is the Java
// service's: metadata, metadata checksum, checksum, stored file.
func (h *handler) serve(w http.ResponseWriter, r *http.Request, repository, path string) {
	if !h.repository(w, r, repository) {
		return
	}
	file := fileOf(path)
	if isMetadata(file) {
		h.serveDocument(w, r, repository, path, "")
		return
	}
	if algorithm := metadataChecksumAlgorithm(file); algorithm != "" {
		h.serveDocument(w, r, repository, directoryOf(path)+"/"+MetadataFile, algorithm)
		return
	}
	if algorithm := checksumAlgorithm(file); algorithm != "" {
		referenced := strings.TrimSuffix(path, "."+algorithm)
		digest, refusal, err := h.checksumOf(r, repository, referenced, algorithm)
		switch {
		case err != nil:
			h.checksumFailure(w, referenced, err)
		case refusal != nil:
			httpkit.Text(w, refusal.status, refusal.message)
		default:
			httpkit.Text(w, http.StatusOK, digest)
		}
		return
	}
	h.serveFile(w, r, repository, path)
}

// serveFile sends a stored file. On a local miss it copies the file from
// the Java service while it sends it.
func (h *handler) serveFile(w http.ResponseWriter, r *http.Request, repository, path string) {
	d := h.d
	missing := "no such artifact: " + path
	volumePath, err := VolumePath(repository, path)
	if err != nil { // a path no file can have
		httpkit.Text(w, http.StatusNotFound, missing)
		return
	}
	f, row, err := d.Files.Open(r.Context(), volumePath)
	switch {
	case errors.Is(err, files.ErrNotFound):
		if h.relayFile(w, r, repository, path, volumePath) == errAbsent {
			httpkit.Text(w, http.StatusNotFound, missing)
		}
		return
	case errors.Is(err, blobfs.ErrNotFound): // a row whose file is gone
		httpkit.Text(w, http.StatusNotFound, "the bytes of "+path+" are not stored")
		return
	case err != nil:
		h.fail(w, "read of "+path, err)
		return
	}
	defer f.Close()
	// A read of the file is an access (the GC reads it); HEAD counts. A
	// failure is a 500, not a 404.
	if err := d.Files.Touch(r.Context(), volumePath); err != nil {
		h.fail(w, "access tracking of "+path, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+row.Sha256+`"`)
	if isMutablePath(path) {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if err := httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, d.Config.DownloadStallTimeout); err != nil {
		d.Log.Debug("maven: a download ended early", "path", path, "error", err)
	}
}

// serveDocument answers maven-metadata.xml (algorithm "") or the checksum
// of that document.
func (h *handler) serveDocument(w http.ResponseWriter, r *http.Request, repository, path, algorithm string) {
	document, refusal, err := h.document(w, r, repository, directoryOf(path))
	switch {
	case errors.Is(err, errNotMetadata):
		h.upstreamFailure(w, path, err)
		return
	case err != nil && isUpstreamError(err):
		h.upstreamFailure(w, path, err)
		return
	case err != nil:
		h.fail(w, "metadata of "+path, err)
		return
	case refusal != nil:
		httpkit.Text(w, refusal.status, refusal.message)
		return
	}
	if algorithm != "" {
		httpkit.Text(w, http.StatusOK, hexDigest(newHash(algorithm), document))
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Length", itoa(len(document)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(document)
}

// document builds the maven-metadata.xml of a directory from the rows
// below it. A directory whose last segment ends with -SNAPSHOT gets the
// version-level document; any other directory the artifact-level one.
//
// During the migration the document lists what both stores hold: the Java
// service's document of the same directory is read and merged in. With
// nothing local, the Java document is passed on as it is. Without a Java
// service the result is the local rows only, byte for byte what the Java
// service derives from the same rows.
//
// When the Java service fails and the directory holds files here, the
// document lists this store alone and w is marked (upstream.MarkLocalOnly).
func (h *handler) document(w http.ResponseWriter, r *http.Request, repository, prefix string) ([]byte, *answer, error) {
	snapshot := IsSnapshotVersion(fileOf(prefix))
	if !snapshot && prefix == "" {
		return nil, &answer{http.StatusNotFound, "no metadata at the repository root: " + prefix}, nil
	}
	rows, err := h.d.Queries().MavenListUnder(r.Context(), store.MavenListUnderParams{Repository: repository, Prefix: files.Prefix(prefix)})
	if err != nil {
		return nil, nil, err
	}
	java, err := h.upstreamMetadataDocument(r, repository, prefix)
	if err != nil && err != errAbsent {
		if len(rows) == 0 || !upstream.Outage(err) {
			return nil, nil, upstreamError{err}
		}
		// The Java service failed: answer from this store alone.
		h.d.Log.Warn("maven: the Java service failed; metadata lists this store only", "path", prefix, "error", err)
		upstream.MarkLocalOnly(w)
		java = nil
	}
	var document []byte
	var refusal *answer
	if snapshot {
		document, refusal, err = h.snapshotMetadata(prefix, rows, java)
	} else {
		document, refusal, err = h.artifactMetadata(prefix, rows, java)
	}
	if errors.Is(err, errNotMetadata) && len(rows) > 0 {
		// The Java service sent something that is no metadata (a login page).
		h.d.Log.Warn("maven: the Java service sent no metadata; metadata lists this store only", "path", prefix, "error", err)
		upstream.MarkLocalOnly(w)
		if snapshot {
			return h.snapshotMetadata(prefix, rows, nil)
		}
		return h.artifactMetadata(prefix, rows, nil)
	}
	return document, refusal, err
}

func (h *handler) artifactMetadata(prefix string, rows []store.MavenListUnderRow, java []byte) ([]byte, *answer, error) {
	var local artifactListing
	seen := map[string]bool{}
	for _, row := range rows {
		// A file directly under the directory is not a version directory.
		version, _, below := strings.Cut(row.RelPath[len(prefix)+1:], "/")
		if !below {
			continue
		}
		if !seen[version] {
			seen[version] = true
			local.Versions = append(local.Versions, version)
		}
		if row.StoredAt.Time.After(local.LastUpdated) {
			local.LastUpdated = row.StoredAt.Time
		}
	}
	// One input order, whatever the database's collation: two versions the
	// order calls equal (1.0 and 1.0.0) keep their places between requests.
	sort.Strings(local.Versions)
	if len(local.Versions) == 0 {
		if java != nil {
			return passOn(java)
		}
		return nil, &answer{http.StatusNotFound, "no metadata here: nothing is deployed under " + prefix}, nil
	}
	if java != nil {
		var err error
		if local, err = mergeArtifact(local, java); err != nil {
			return nil, nil, err
		}
	}
	groupID := strings.ReplaceAll(directoryOf(prefix), "/", ".")
	return []byte(artifactDocument(groupID, fileOf(prefix), local)), nil, nil
}

func (h *handler) snapshotMetadata(prefix string, rows []store.MavenListUnderRow, java []byte) ([]byte, *answer, error) {
	version := fileOf(prefix)
	artifactID := fileOf(directoryOf(prefix))
	groupID := strings.ReplaceAll(directoryOf(directoryOf(prefix)), "/", ".")
	var local snapshotListing
	for _, row := range rows {
		file := row.RelPath[len(prefix)+1:]
		if strings.Contains(file, "/") {
			continue
		}
		if parsed, ok := ParseTimestampedSnapshot(artifactID, version, file); ok {
			local.Files = append(local.Files, parsed)
			if row.StoredAt.Time.After(local.LastUpdated) {
				local.LastUpdated = row.StoredAt.Time
			}
		}
	}
	if len(local.Files) == 0 {
		if java != nil {
			return passOn(java)
		}
		// Deliberate: the 404 makes a resolver fall back to the literal name.
		return nil, &answer{http.StatusNotFound, "no timestamped snapshots under " + prefix + " — resolve the literal -SNAPSHOT filename instead"}, nil
	}
	if java != nil {
		var err error
		if local, err = mergeSnapshot(local, version, java); err != nil {
			return nil, nil, err
		}
	}
	return []byte(snapshotDocument(groupID, artifactID, version, local)), nil, nil
}

// passOn answers the Java service's document as it is, when it is one: an
// XML document whose root is <metadata>, not a login page.
func passOn(java []byte) ([]byte, *answer, error) {
	var root struct{ XMLName xml.Name }
	if err := xml.Unmarshal(java, &root); err != nil || root.XMLName.Local != "metadata" {
		return nil, nil, errNotMetadata
	}
	return java, nil, nil
}

// upstreamError marks a failure of the Java service, to answer it as one.
type upstreamError struct{ error }

func (e upstreamError) Unwrap() error { return e.error }

func isUpstreamError(err error) bool {
	var u upstreamError
	return errors.As(err, &u)
}

// checksumOf returns the hex digest of a stored file. The refusal is the
// Java service's: 400 (not 404) when there is no such file.
func (h *handler) checksumOf(r *http.Request, repository, referenced, algorithm string) (string, *answer, error) {
	missing := &answer{http.StatusBadRequest, "no such artifact to take a checksum of: " + referenced}
	volumePath, err := VolumePath(repository, referenced)
	if err != nil {
		return "", missing, nil
	}
	row, err := h.d.Files.Get(r.Context(), volumePath)
	if errors.Is(err, files.ErrNotFound) {
		// Only in the Java store, maybe: ask it for the same checksum.
		digest, err := h.upstreamChecksum(r, repository, referenced, algorithm)
		if err == errAbsent {
			return "", missing, nil
		}
		if err != nil {
			return "", nil, upstreamError{err}
		}
		return digest, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if digest := storedDigest(row, algorithm); digest != "" {
		return digest, nil, nil
	}
	// A row without this digest: hash the file.
	digest, err := h.hashFile(r.Context(), volumePath, algorithm)
	if errors.Is(err, blobfs.ErrNotFound) {
		return "", &answer{http.StatusNotFound, "the bytes of " + referenced + " are not stored"}, nil
	}
	return digest, nil, err
}

func (h *handler) checksumFailure(w http.ResponseWriter, referenced string, err error) {
	if isUpstreamError(err) {
		h.upstreamFailure(w, referenced, err)
		return
	}
	h.fail(w, "checksum of "+referenced, err)
}

func storedDigest(row store.StoredFile, algorithm string) string {
	var column *string
	switch algorithm {
	case "sha256":
		return row.Sha256
	case "sha1":
		column = row.Sha1
	case "md5":
		column = row.Md5
	case "sha512":
		column = row.Sha512
	}
	if column == nil {
		return ""
	}
	return *column
}

func newHash(algorithm string) hash.Hash {
	switch algorithm {
	case "md5":
		return md5.New()
	case "sha1":
		return sha1.New()
	case "sha512":
		return sha512.New()
	}
	return sha256.New()
}

func hexDigest(h hash.Hash, data []byte) string {
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func (h *handler) hashFile(_ context.Context, volumePath, algorithm string) (string, error) {
	f, _, err := h.d.Volume.OpenFile(volumePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := newHash(algorithm)
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
