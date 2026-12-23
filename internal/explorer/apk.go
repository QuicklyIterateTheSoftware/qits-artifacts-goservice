package explorer

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// apkJSON is one Android package of listApks (qits-4176). The latest
// version is the one published last, as the public "latest" serves.
// SizeBytes counts the same bytes of two versions once.
type apkJSON struct {
	Name              string  `json:"name"`
	VersionCount      int64   `json:"versionCount"`
	LatestVersion     string  `json:"latestVersion"`
	LatestVersionCode int64   `json:"latestVersionCode"`
	LatestPublishedAt instant `json:"latestPublishedAt"`
	SizeBytes         int64   `json:"sizeBytes"`
}

// apkVersionJSON is one version of listApkVersions. Digest is
// sha256:<hex>; CertificateSha256 is the signing certificate's SHA-256,
// 64 lower-case hex characters.
type apkVersionJSON struct {
	Version           string   `json:"version"`
	VersionCode       int64    `json:"versionCode"`
	Digest            string   `json:"digest"`
	SizeBytes         int64    `json:"sizeBytes"`
	CertificateSha256 string   `json:"certificateSha256"`
	PublishedAt       instant  `json:"publishedAt"`
	AccessedAt        *instant `json:"accessedAt"`
}

func apkVersionOf(e apk.Entry) apkVersionJSON {
	return apkVersionJSON{
		Version: e.Version, VersionCode: e.VersionCode, Digest: "sha256:" + e.SHA256, SizeBytes: e.SizeBytes,
		CertificateSha256: e.CertificateSHA256, PublishedAt: at(e.PublishedAt), AccessedAt: optional(e.AccessedAt),
	}
}

// foldApks makes one line per name. entries are by name, newest first
// within a name (apk.List).
func foldApks(entries []apk.Entry) []apkJSON {
	out := []apkJSON{}
	seen := map[string]bool{} // SHA-256 of the current name's versions
	for _, e := range entries {
		if n := len(out); n == 0 || out[n-1].Name != e.Name {
			out = append(out, apkJSON{Name: e.Name, LatestVersion: e.Version, LatestVersionCode: e.VersionCode, LatestPublishedAt: at(e.PublishedAt)})
			seen = map[string]bool{}
		}
		a := &out[len(out)-1]
		a.VersionCount++
		if !seen[e.SHA256] {
			seen[e.SHA256] = true
			a.SizeBytes += e.SizeBytes
		}
	}
	return out
}

// apks is listApks: the Android packages of a repository, by name.
func (h *handlers) apks(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repository(w, r, repositories.APKPackages)
	if !ok {
		return
	}
	entries, err := apk.List(r.Context(), h.d.DB, repo)
	h.finish(w, r, "listing the apks of "+repo, map[string]any{"apks": foldApks(entries)}, err)
}

// apkVersions is listApkVersions: the versions of one package, newest first.
func (h *handlers) apkVersions(w http.ResponseWriter, r *http.Request, name string) {
	repo, ok := h.repository(w, r, repositories.APKPackages)
	if !ok {
		return
	}
	entries, err := apk.Versions(r.Context(), h.d.DB, repo, name)
	list := make([]apkVersionJSON, 0, len(entries))
	for _, e := range entries {
		list = append(list, apkVersionOf(e))
	}
	h.finish(w, r, "listing the versions of apk "+name, map[string]any{"versions": list}, err)
}
