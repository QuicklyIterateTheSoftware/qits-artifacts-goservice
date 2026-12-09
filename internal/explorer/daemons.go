package explorer

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// daemonJSON is the Java DaemonSummary. The latest version is the one
// published last. SizeBytes counts the same bytes of two versions once.
type daemonJSON struct {
	Name              string  `json:"name"`
	VersionCount      int64   `json:"versionCount"`
	LatestVersion     string  `json:"latestVersion"`
	LatestPublishedAt instant `json:"latestPublishedAt"`
	SizeBytes         int64   `json:"sizeBytes"`
}

// daemonVersionJSON is the Java DaemonVersionSummary. Digest is
// sha256:<hex>, as the wire's Docker-Content-Digest.
type daemonVersionJSON struct {
	Version     string   `json:"version"`
	Digest      string   `json:"digest"`
	SizeBytes   int64    `json:"sizeBytes"`
	PublishedAt instant  `json:"publishedAt"`
	AccessedAt  *instant `json:"accessedAt"`
}

func daemonVersionOf(e daemons.Entry) daemonVersionJSON {
	return daemonVersionJSON{Version: e.Version, Digest: "sha256:" + e.SHA256, SizeBytes: e.SizeBytes, PublishedAt: at(e.PublishedAt), AccessedAt: optional(e.AccessedAt)}
}

// foldDaemons makes one line per daemon of the entries that keep accepts.
// entries are by name, newest first within a name (daemons.List).
func foldDaemons(entries []daemons.Entry, keep func(daemons.Entry) bool) []daemonJSON {
	var out []daemonJSON
	seen := map[string]bool{} // SHA-256 of the current daemon's binaries
	for _, e := range entries {
		if !keep(e) {
			continue
		}
		if n := len(out); n == 0 || out[n-1].Name != e.Name {
			out = append(out, daemonJSON{Name: e.Name, LatestVersion: e.Version, LatestPublishedAt: at(e.PublishedAt)})
			seen = map[string]bool{}
		}
		d := &out[len(out)-1]
		d.VersionCount++
		if !seen[e.SHA256] {
			seen[e.SHA256] = true
			d.SizeBytes += e.SizeBytes
		}
	}
	if out == nil {
		out = []daemonJSON{}
	}
	return out
}

// daemons is listDaemons: the daemons of a repository, by name.
func (h *handlers) daemons(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repository(w, r, repositories.DaemonBinaries)
	if !ok {
		return
	}
	entries, err := daemons.List(r.Context(), h.d.DB, repo)
	list := foldDaemons(entries, func(daemons.Entry) bool { return true })
	if err == nil && h.d.Upstream.Enabled() { // upstream
		list, err = h.unionDaemons(w, r, entries, list)
	}
	h.finish(w, "listing the daemons of "+repo, map[string]any{"daemons": list}, err)
}

// daemonVersions is listDaemonVersions: the versions of one daemon, newest
// first.
func (h *handlers) daemonVersions(w http.ResponseWriter, r *http.Request, name string) {
	repo, ok := h.repository(w, r, repositories.DaemonBinaries)
	if !ok {
		return
	}
	entries, err := daemons.Versions(r.Context(), h.d.DB, repo, name)
	list := make([]daemonVersionJSON, 0, len(entries))
	for _, e := range entries {
		list = append(list, daemonVersionOf(e))
	}
	if err == nil && h.d.Upstream.Enabled() { // upstream
		list, err = h.unionDaemonVersions(w, r, entries)
	}
	h.finish(w, "listing the versions of daemon "+name, map[string]any{"versions": list}, err)
}
