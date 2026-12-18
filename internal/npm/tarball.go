package npm

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const tarballType = "application/octet-stream"

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// tarballPath is the tarball's place on the volume:
// npm/<repository>/<package>/-/<unscoped>-<version>.tgz. It returns
// blobfs.ErrBadPath when the version cannot be part of a file name.
func tarballPath(repository string, pkg packageName, version string) (string, error) {
	segments := append(pkg.segments(), "-", pkg.tarballFile(version))
	return repositories.Path(repositories.NPMPackages, repository, segments...)
}

// integrityOf is npm's integrity of a staged file: sha512-<base64>. The
// file must have been staged with the SHA512 digest.
func integrityOf(t *blobfs.Temp) string {
	raw, _ := hex.DecodeString(t.Sum(blobfs.SHA512))
	return "sha512-" + base64.StdEncoding.EncodeToString(raw)
}

// tarball answers GET and HEAD of a version's tarball, from the file on the
// volume. No Range and no conditional request, as in the Java service.
func (h *registry) tarball(w http.ResponseWriter, r *http.Request, repository, rawPkg, file string, proxyOnly bool) error {
	typ, err := h.repository(r, repository, proxyOnly)
	if err != nil {
		return err
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	version, ok := pkg.versionOfTarball(file)
	if !ok {
		return refuse(http.StatusNotFound, file+" is not a tarball of "+pkg.full)
	}
	if typ.Key == repositories.NPMProxy.Key {
		return h.proxyTarball(w, r, repository, pkg, version, file)
	}
	ctx := r.Context()
	row, err := h.d.Queries().NpmGetVersion(ctx, store.NpmGetVersionParams{Repository: repository, PackageName: pkg.full, Version: version})
	if isNoRows(err) {
		return refuse(http.StatusNotFound, "no such version: "+pkg.full+"@"+version)
	}
	if err != nil {
		return err
	}
	// A row whose file is gone is a fault of the store, not a miss: a 500.
	f, _, err := h.d.Volume.OpenFile(row.TarballPath)
	if err != nil {
		return err
	}
	defer f.Close()
	// A HEAD counts as an access too.
	if err := h.d.Files.Touch(ctx, row.TarballPath); err != nil {
		h.d.Log.Warn("npm: the access time was not written", "path", row.TarballPath, "error", err)
	}
	header := w.Header()
	header.Set("Content-Type", tarballType)
	header.Set("ETag", `"`+row.Sha256+`"`)
	// A published version never changes.
	header.Set("Cache-Control", "public, max-age=31536000, immutable")
	header.Set("X-Npm-Integrity", row.Integrity)
	if err := httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, h.d.Config.DownloadStallTimeout); err != nil {
		h.d.Log.Debug("npm: a tarball download stopped", "path", row.TarballPath, "error", err)
	}
	return nil
}

// tarballOptions are the cap and the digests of a staged tarball.
func (h *registry) tarballOptions() blobfs.WriteOptions {
	return blobfs.WriteOptions{MaxBytes: h.d.Config.Limits.NPMPublish, Hashes: []blobfs.Algorithm{blobfs.SHA1, blobfs.SHA512}}
}
