package daemons

import (
	"context"
	"net/http"
	"regexp"
	"slices"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// PublicPrefix is the second prefix this service claims on qits-public, the
// platform's public host https://public.qits.<domain>/, as
// .config/qits/public.yml declares it (qits-4236). main claims it with
// qits-integrations-golib publicclaim, beside the APK prefix, also at the
// public ingress (.config/qits/endpoints.yml, qits-5347).
const PublicPrefix = "/artifacts/public/cli"

// QitsPrefix is the qits CLI's own prefix below PublicPrefix, claimed beside it so that the CLI
// answers only to a download key while the rest of PublicPrefix (nodes-join, nodes-agent-*) stays
// open for nodes-control's invitation line until nodes-3 gives it keys (qits-5197). qits-public
// takes the access of the longest claimed prefix, and publicclaim routes on it.
const QitsPrefix = PublicPrefix + "/qits"

// PublicName is the public name of the qits CLI, and PublicArtifact the daemon
// it stands for.
const (
	PublicName     = "qits"
	PublicArtifact = "qits-platform-access-cli"
)

// publicFile is one daemon that everybody may read.
type publicFile struct {
	// name is the public one, artifact the daemon it stands for and file what
	// a browser saves it as.
	name, artifact, file string
	// versions says whether an explicit version is public too, not only the
	// newest one.
	versions bool
}

// publicFiles are all of them. It is a list in code, not a setting: a daemon
// becomes public only with a reviewed release of this service. The qits CLI
// has no explicit versions (owner, 2026-12-19).
//
// The files of the nodes' agent (nodes-control-goservice) have, because the
// script nodes-join downloads the program of its own release: "latest" could
// be a newer one by then (qits-4986).
var publicFiles = []publicFile{
	{name: PublicName, artifact: PublicArtifact, file: PublicName},
	{name: "nodes-join", artifact: "nodes-join", file: "nodes-join.sh", versions: true},
	{name: "nodes-agent-linux-amd64", artifact: "nodes-agent-linux-amd64", file: "nodes-agent", versions: true},
	{name: "nodes-agent-linux-arm64", artifact: "nodes-agent-linux-arm64", file: "nodes-agent", versions: true},
}

const (
	latest = "latest"
	// cacheLatest: "latest" moves with every release, so a cache asks again.
	cacheLatest = "no-cache"
)

// publicPath is PublicPrefix/NAME/VERSION, with the grammar of binaryPath and
// no percent-encoded forms. VERSION is "latest" or a version, and with .json
// after it the description of the file.
var publicPath = regexp.MustCompile(`^` + PublicPrefix + `/([a-z0-9][a-z0-9._-]{0,63})/([A-Za-z0-9][A-Za-z0-9._+-]{0,127}?)(\.json)?$`)

// publicRoute is the public file of a path, or false for every other path.
func publicRoute(path string) (f publicFile, version string, describe, ok bool) {
	m := publicPath.FindStringSubmatch(path)
	if m == nil {
		return f, "", false, false
	}
	i := slices.IndexFunc(publicFiles, func(f publicFile) bool { return f.name == m[1] })
	if i < 0 || m[2] != latest && !publicFiles[i].versions {
		return f, "", false, false
	}
	return publicFiles[i], m[2], m[3] != "", true
}

// publicURL is the absolute public address of a version of a file:
// https://<host>/artifacts/public/cli/qits/latest.
// host is the request's: an installed client refuses a download whose url has
// another host or port than its request. publicclaim sets it from a closed
// list, so a caller cannot choose it.
func publicURL(host, name, version string) string {
	return "https://" + host + PublicPrefix + "/" + name + "/" + version
}

// Public answers the public routes, anonymously. publicclaim strips every
// credential before a request reaches it, so it serves only these routes of
// publicFiles, never the service's own mux:
//
//	GET, HEAD PublicPrefix/<name>/latest           the newest version of the file
//	GET, HEAD PublicPrefix/<name>/latest.json      what that version is, with its SHA-256
//	GET, HEAD PublicPrefix/<name>/<version>        one version, where the list allows it
//	GET, HEAD PublicPrefix/<name>/<version>.json   what it is
//
// The newest version is the one published last (Versions, as the store's
// daemon list reads it). Everything else under the prefix, other names and
// other methods, is 404.
func Public(d *app.Deps) http.Handler {
	h := &handler{d}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, version, describe, ok := publicRoute(r.URL.EscapedPath())
		if !ok || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		if !h.repository(w, r) {
			return
		}
		entry, found, err := publicEntry(r.Context(), d, file, version)
		if err != nil {
			h.fail(w, r, "reading the versions of "+file.artifact, err)
			return
		}
		if !found {
			httpkit.Text(w, http.StatusNotFound, "no such "+file.name+" binary is published")
			return
		}
		cache := cacheForever // a version never changes
		if version == latest {
			cache = cacheLatest
		}
		if !describe {
			h.serveWith(w, r, entry.Name, entry.Version, cache, `attachment; filename="`+file.file+`"`)
			return
		}
		// The address of this very version where there is one, so what is
		// read from it later still has this SHA-256.
		at := latest
		if file.versions {
			at = entry.Version
		}
		w.Header().Set("Cache-Control", cache)
		writeJSON(w, http.StatusOK, []field{
			{"name", file.name}, {"artifact", file.artifact}, {"version", entry.Version},
			{"sha256", entry.SHA256}, {"sizeBytes", entry.SizeBytes}, {"url", publicURL(r.Host, file.name, at)},
		})
	})
}

// publicEntry is the stored version of a public file, and false for none.
func publicEntry(ctx context.Context, d *app.Deps, file publicFile, version string) (Entry, bool, error) {
	if version != latest {
		return Find(ctx, d.DB, Repository, file.artifact, version)
	}
	versions, err := Versions(ctx, d.DB, Repository, file.artifact)
	if err != nil || len(versions) == 0 {
		return Entry{}, false, err
	}
	return versions[0], true, nil
}
