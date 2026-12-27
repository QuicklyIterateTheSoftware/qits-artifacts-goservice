package apk

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// PublicPrefix is the prefix this service claims on qits-public, the
// platform's public host https://public.qits.<domain>/, as
// .config/qits/public.yml declares it (qits-4176). main claims it with
// qits-integrations-golib publicclaim, also at the public ingress
// (.config/qits/endpoints.yml, qits-5347).
const PublicPrefix = "/artifacts/public/apk"

// publicPath is PublicPrefix/<name>/latest or PublicPrefix/<name>/latest.json.
var publicPath = regexp.MustCompile(`^` + PublicPrefix + `/(` + nameGrammar + `)/latest(\.json)?$`)

// cacheLatest: "latest" moves with every release, so a cache asks again.
const cacheLatest = "no-cache"

// Public answers the public routes, anonymously. Every request here comes
// from the public internet: publicclaim strips every credential before it
// reaches the handler, so it serves only these routes, never the service's
// own mux:
//
//	GET, HEAD PublicPrefix/<name>/latest        the newest version's bytes
//	GET, HEAD PublicPrefix/<name>/latest.json   what the newest version is
//
// The newest version is the one published last. A name with no version is
// 404, and so is everything else under the prefix. Every APK of the store is
// public: the store holds apps a phone installs before it has a tunnel, and
// an APK carries no secrets (epic qits-2397).
//
// Every answer carries Access-Control-Allow-Origin: *, so the landing page's
// network-access block can read latest.json from its own origin (qits-4179).
// Nothing here is credentialed, so the wildcard exposes nothing a plain GET
// does not; a non-simple request still gets no preflight answer.
func Public(d *app.Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		m := publicPath.FindStringSubmatch(r.URL.EscapedPath())
		if m == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		name, asJSON := m[1], m[2] != ""
		if _, err := repositories.Find(r.Context(), d.DB, Repository, repositories.APKPackages); err != nil {
			if errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrWrongType) {
				http.NotFound(w, r)
			} else {
				fail(w, r, d, "finding the apk repository", err)
			}
			return
		}
		row, err := store.New(d.DB).ApkLatest(r.Context(), store.ApkLatestParams{Repository: Repository, Name: name})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			httpkit.Text(w, http.StatusNotFound, "no apk named "+name+" is published")
			return
		case err != nil:
			fail(w, r, d, "reading the latest apk of "+name, err)
			return
		}
		if asJSON {
			w.Header().Set("Cache-Control", cacheLatest)
			writeJSON(w, http.StatusOK, latestOf(entryOf(row), PublicURL(r.Host, name)))
			return
		}
		send(w, r, d, row, cacheLatest)
	})
}

// PublicURL is the absolute public address of a name's newest APK:
// https://<host>/artifacts/public/apk/<name>/latest.
// host is the request's: an installed client refuses a download whose url has
// another host or port than its request. publicclaim sets it from a closed
// list, so a caller cannot choose it.
func PublicURL(host, name string) string {
	return "https://" + host + PublicPrefix + "/" + name + "/latest"
}

// latest is the answer of latest.json, which the app's update check reads.
type latest struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	VersionCode       int64  `json:"versionCode"`
	SHA256            string `json:"sha256"`
	SizeBytes         int64  `json:"sizeBytes"`
	CertificateSHA256 string `json:"certificateSha256"`
	URL               string `json:"url"`
}

func latestOf(e Entry, url string) latest {
	return latest{
		Name: e.Name, Version: e.Version, VersionCode: e.VersionCode, SHA256: e.SHA256, SizeBytes: e.SizeBytes,
		CertificateSHA256: e.CertificateSHA256, URL: url,
	}
}
