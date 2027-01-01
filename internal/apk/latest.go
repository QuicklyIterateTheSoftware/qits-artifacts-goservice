package apk

import (
	"errors"
	"net/http"
	"regexp"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The newest version of an APK on the inside (qits-5197): a phone that has
// joined updates its app here, over the tunnel, with the sign-in it has, and
// the landing app links here for a signed-in browser.
//
//	GET, HEAD Mount/<name>/latest        the newest version's bytes
//	GET, HEAD Mount/<name>/latest.json   what the newest version is
//
// The newest version is the one published last. The bytes and headers are
// those of Mount/<name>/<version>, with Cache-Control "private, no-cache":
// the answer moves with every release and is a signed-in caller's. A name
// with no version is 404.
//
// Who may read: any signed-in person, and the read roles. That is a bearer
// holding one of LatestRoles, or, with no credential at all, a live browser
// session (the qits-session cookie). The session opens these two paths and no
// other path of this family (ingress.SessionPatterns): the version path, the
// explorer API and every other kind keep their roles.

// RoleUser is the role of a signed-in person who is not an administrator.
// qits-idp grants every person qits:admin today (BootstrapRoles), so it
// issues no qits:user yet; the role is named here so a person who holds only
// it, once the idp issues it, gets updates too.
const RoleUser = "qits:user"

// LatestRoles may read the newest version of an APK: the read roles and
// RoleUser.
var LatestRoles = append(append([]string(nil), app.ReadRoles...), RoleUser)

// latestPath is Mount/<name>/latest or Mount/<name>/latest.json. The grammar
// is the session pattern of internal/ingress (SessionPatterns); a test holds
// the two together.
var latestPath = regexp.MustCompile(`^` + Mount + `/(` + nameGrammar + `)/latest(\.json)?$`)

// cachePrivate: the answer moves with every release and needs a sign-in.
const cachePrivate = "private, no-cache"

// InternalURL is the absolute address of a name's newest APK on this host:
// https://registry.qits.<domain>/artifacts/apk/<name>/latest.
func InternalURL(domain, name string) string {
	return "https://registry.qits." + domain + Mount + "/" + name + "/latest"
}

// serveLatest admits the caller and answers. A request the gate admitted on
// a session carries no credential: it passes. Anything else meets the role
// check, which answers 401 without a bearer and 403 without a role.
func (h *handler) serveLatest(w http.ResponseWriter, r *http.Request) {
	if auth.SessionFrom(r.Context()) != nil && r.Header.Get("Authorization") == "" {
		h.latest(w, r)
		return
	}
	h.latestRead.ServeHTTP(w, r)
}

func (h *handler) latest(w http.ResponseWriter, r *http.Request) {
	d, ctx := h.d, r.Context()
	m := latestPath.FindStringSubmatch(r.URL.EscapedPath())
	name, asJSON := m[1], m[2] != ""
	if !repository(w, r, d) {
		return
	}
	row, err := store.New(d.DB).ApkLatest(ctx, store.ApkLatestParams{Repository: Repository, Name: name})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		httpkit.Text(w, http.StatusNotFound, "no apk named "+name+" is published")
		return
	case err != nil:
		fail(w, r, d, "reading the latest apk of "+name, err)
		return
	}
	if asJSON {
		segs, err := h.segments.get(d.Volume, row)
		switch {
		case errors.Is(err, blobfs.ErrNotFound):
			httpkit.Text(w, http.StatusNotFound, "the bytes of "+row.Name+" "+row.Version+" are not stored")
			return
		case err != nil:
			fail(w, r, d, "hashing segments of "+row.Name+" "+row.Version, err)
			return
		}
		w.Header().Set("Cache-Control", cachePrivate)
		writeJSON(w, http.StatusOK, latestOf(entryOf(row), InternalURL(d.Config.Domain, name), h.segments.segmentSize, segs))
		return
	}
	send(w, r, d, row, cachePrivate)
}

// latest is the answer of latest.json, which the app's update check reads.
type latest struct {
	Name              string    `json:"name"`
	Version           string    `json:"version"`
	VersionCode       int64     `json:"versionCode"`
	SHA256            string    `json:"sha256"`
	SizeBytes         int64     `json:"sizeBytes"`
	CertificateSHA256 string    `json:"certificateSha256"`
	URL               string    `json:"url"`
	SegmentSize       int64     `json:"segmentSize"`
	Segments          []Segment `json:"segments"`
}

func latestOf(e Entry, url string, segmentSize int64, segments []Segment) latest {
	return latest{
		Name: e.Name, Version: e.Version, VersionCode: e.VersionCode, SHA256: e.SHA256, SizeBytes: e.SizeBytes,
		CertificateSHA256: e.CertificateSHA256, URL: url, SegmentSize: segmentSize, Segments: segments,
	}
}
