package daemons

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// PublicPrefix is the second prefix this service claims on qits-public, the
// platform's public host https://public.qits.<domain>/, as
// .config/qits/public.yml declares it (qits-4236). main claims it with
// qits-integrations-golib publicclaim, beside the APK prefix.
const PublicPrefix = "/artifacts/public/cli"

// PublicName is the one public name, and PublicArtifact the daemon it stands
// for. The mapping is a constant, not a setting: the qits CLI binary is the
// only daemon that is public (owner, 2026-12-19). No other daemon, and no
// explicit version, is reachable here.
const (
	PublicName     = "qits"
	PublicArtifact = "qits-platform-access-cli"
)

const (
	publicLatest     = PublicPrefix + "/" + PublicName + "/latest"
	publicLatestJSON = publicLatest + ".json"
	// cacheLatest: "latest" moves with every release, so a cache asks again.
	cacheLatest = "no-cache"
)

// PublicURL is the absolute public address of the CLI binary:
// https://public.qits.<domain>/artifacts/public/cli/qits/latest.
func PublicURL(domain string) string {
	return "https://public.qits." + domain + publicLatest
}

// Public answers the public routes, anonymously. publicclaim strips every
// credential before a request reaches it, so it serves only these two routes,
// never the service's own mux:
//
//	GET, HEAD PublicPrefix/qits/latest        the newest qits-platform-access-cli binary
//	GET, HEAD PublicPrefix/qits/latest.json   what that version is
//
// The newest version is the one published last (Versions, as the store's
// daemon list reads it). Everything else under the prefix, other names,
// explicit versions and other methods, is 404.
func Public(d *app.Deps) http.Handler {
	h := &handler{d}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		if (path != publicLatest && path != publicLatestJSON) || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		if !h.repository(w, r) {
			return
		}
		versions, err := Versions(r.Context(), d.DB, Repository, PublicArtifact)
		if err != nil {
			h.fail(w, r, "reading the versions of "+PublicArtifact, err)
			return
		}
		if len(versions) == 0 {
			httpkit.Text(w, http.StatusNotFound, "no qits binary is published")
			return
		}
		newest := versions[0]
		if path == publicLatestJSON {
			w.Header().Set("Cache-Control", cacheLatest)
			writeJSON(w, http.StatusOK, []field{
				{"name", PublicName}, {"artifact", PublicArtifact}, {"version", newest.Version},
				{"sha256", newest.SHA256}, {"sizeBytes", newest.SizeBytes}, {"url", PublicURL(d.Config.Domain)},
			})
			return
		}
		h.serveWith(w, r, newest.Name, newest.Version, cacheLatest, `attachment; filename="`+PublicName+`"`)
	})
}
