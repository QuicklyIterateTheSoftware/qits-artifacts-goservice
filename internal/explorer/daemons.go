package explorer

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// daemonJSON is the Java DaemonSummary. The latest version is the one
// published last. SizeBytes counts the same bytes of two versions once.
type daemonJSON = apigen.DaemonSummary

// daemonVersionJSON is the Java DaemonVersionSummary. Digest is
// sha256:<hex>, as the wire's Docker-Content-Digest.
type daemonVersionJSON = apigen.DaemonVersionSummary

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
			out = append(out, daemonJSON{Name: e.Name, LatestVersion: e.Version, LatestPublishedAt: at(e.PublishedAt), VersionCount: 0, SizeBytes: 0})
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

// ListDaemons is: the daemons of a repository, by name.
func (h *handlers) ListDaemons(ctx context.Context, call apigen.ListDaemonsCall) (none apigen.ListDaemonsAnswer, _ error) {
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.DaemonBinaries)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListDaemons404(refused.why), nil
	case refused != nil:
		return apigen.ListDaemons400(refused.why), nil
	}
	entries, err := daemons.List(ctx, h.d.DB, repo)
	list := foldDaemons(entries, func(daemons.Entry) bool { return true })
	if err != nil {
		return none, &app.Failure{What: "listing the daemons of " + repo, Err: err}
	}
	return apigen.ListDaemons200(apigen.ListDaemonsResponse{Daemons: list}), nil
}

// ListDaemonVersions is: the versions of one daemon, newest
// first.
func (h *handlers) ListDaemonVersions(ctx context.Context, call apigen.ListDaemonVersionsCall) (none apigen.ListDaemonVersionsAnswer, _ error) {
	name := strings.ReplaceAll(call.Daemon(), "\x00", "?") // "?" is in no daemon name
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.DaemonBinaries)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListDaemonVersions404(refused.why), nil
	case refused != nil:
		return apigen.ListDaemonVersions400(refused.why), nil
	}
	entries, err := daemons.Versions(ctx, h.d.DB, repo, name)
	list := make([]daemonVersionJSON, 0, len(entries))
	for _, e := range entries {
		list = append(list, daemonVersionOf(e))
	}
	if err != nil {
		return none, &app.Failure{What: "listing the versions of daemon " + name, Err: err}
	}
	return apigen.ListDaemonVersions200(apigen.ListDaemonVersionsResponse{Versions: list}), nil
}
