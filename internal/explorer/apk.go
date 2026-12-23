package explorer

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// apkJSON is one Android package of listApks (qits-4176). The latest
// version is the one published last, as the public "latest" serves.
// SizeBytes counts the same bytes of two versions once.
type apkJSON = apigen.ApkSummary

// apkVersionJSON is one version of listApkVersions. Digest is
// sha256:<hex>; CertificateSha256 is the signing certificate's SHA-256,
// 64 lower-case hex characters.
type apkVersionJSON = apigen.ApkVersionSummary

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
			out = append(out, apkJSON{Name: e.Name, LatestVersion: e.Version, LatestVersionCode: e.VersionCode, LatestPublishedAt: at(e.PublishedAt), VersionCount: 0, SizeBytes: 0})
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

// ListApks is: the Android packages of a repository, by name.
func (h *handlers) ListApks(ctx context.Context, call apigen.ListApksCall) (none apigen.ListApksAnswer, _ error) {
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.APKPackages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListApks404(refused.why), nil
	case refused != nil:
		return apigen.ListApks400(refused.why), nil
	}
	entries, err := apk.List(ctx, h.d.DB, repo)
	if err != nil {
		return none, &app.Failure{What: "listing the apks of " + repo, Err: err}
	}
	return apigen.ListApks200(apigen.ListApksResponse{Apks: foldApks(entries)}), nil
}

// ListApkVersions is: the versions of one package, newest first.
func (h *handlers) ListApkVersions(ctx context.Context, call apigen.ListApkVersionsCall) (none apigen.ListApkVersionsAnswer, _ error) {
	name := strings.ReplaceAll(call.Apk(), "\x00", "?") // "?" is in no apk name
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.APKPackages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListApkVersions404(refused.why), nil
	case refused != nil:
		return apigen.ListApkVersions400(refused.why), nil
	}
	entries, err := apk.Versions(ctx, h.d.DB, repo, name)
	list := make([]apkVersionJSON, 0, len(entries))
	for _, e := range entries {
		list = append(list, apkVersionOf(e))
	}
	if err != nil {
		return none, &app.Failure{What: "listing the versions of apk " + name, Err: err}
	}
	return apigen.ListApkVersions200(apigen.ListApkVersionsResponse{Versions: list}), nil
}
