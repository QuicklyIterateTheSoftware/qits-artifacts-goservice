package gomod

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// serve answers GET and HEAD below a repository.
func (h *handler) serve(w http.ResponseWriter, r *http.Request, repository, tail string) {
	if !h.repository(w, r, repository) {
		return
	}
	req, ok := parseTail(tail)
	if !ok {
		fail(w, http.StatusNotFound, "not a GOPROXY path: "+tail)
		return
	}
	if req.kind == kindSumdb {
		fail(w, http.StatusNotFound, "this repository does not proxy a checksum database")
		return
	}
	module, why := decodeModule(req.module)
	if why != "" {
		fail(w, http.StatusNotFound, "invalid module path "+req.module+": "+why)
		return
	}
	switch req.kind {
	case kindList:
		h.list(w, r, repository, module, req)
	case kindLatest:
		h.latest(w, r, repository, module, req)
	default:
		h.file(w, r, repository, module, req)
	}
}

// published returns the visible versions of a module in this store: those
// with a mod row and a zip row.
func published(rows []store.GomodFilesOfModuleRow) []Version {
	kinds := map[string]int{}
	for _, row := range rows {
		switch row.Kind {
		case KindMod:
			kinds[row.Version] |= 1
		case KindZip:
			kinds[row.Version] |= 2
		}
	}
	var out []Version
	for text, have := range kinds {
		if v, ok := ParseVersion(text); ok && have == 3 {
			out = append(out, v)
		}
	}
	sortVersions(out)
	return out
}

func sortVersions(versions []Version) {
	slices.SortFunc(versions, func(a, b Version) int {
		if c := a.Compare(b); c != 0 {
			return c
		}
		return strings.Compare(a.Text, b.Text)
	})
}

// list answers @v/list: one version per line, lowest first, without
// pseudo-versions. No published version at all is a 404; only
// pseudo-versions is an empty 200.
func (h *handler) list(w http.ResponseWriter, r *http.Request, repository, module string, req request) {
	rows, err := h.d.Queries().GomodFilesOfModule(r.Context(), store.GomodFilesOfModuleParams{Repository: repository, ModulePath: module})
	if err != nil {
		h.d.Fail(w, "go list", err)
		return
	}
	versions := published(rows)
	// The Java store's versions belong to the list until they are all copied.
	there, answered, err := h.upstreamList(r, repository, req.module)
	if err != nil && len(versions) > 0 && upstream.Outage(err) {
		// The Java service failed: list this store alone.
		h.d.Log.Warn("go: the Java artifact service failed; @v/list lists this store only", "module", module, "error", err)
		there, err = nil, nil
		upstream.MarkLocalOnly(w)
	}
	if err != nil {
		h.upstreamFailed(w, err)
		return
	}
	if len(versions) == 0 && !answered {
		fail(w, http.StatusNotFound, "not found: no published versions of "+module)
		return
	}
	seen := map[string]bool{}
	for _, v := range versions {
		seen[v.Text] = true
	}
	for _, v := range there {
		if !seen[v.Text] {
			seen[v.Text] = true
			versions = append(versions, v)
		}
	}
	sortVersions(versions)
	var body strings.Builder
	for _, v := range versions {
		if !v.IsPseudo() {
			body.WriteString(v.Text + "\n")
		}
	}
	respond(w, http.StatusOK, textType, cacheOf(w), []byte(body.String()))
}

// latest answers @latest: the .info of the highest release, else of the
// highest pre-release, else of the highest pseudo-version.
func (h *handler) latest(w http.ResponseWriter, r *http.Request, repository, module string, req request) {
	ctx := r.Context()
	q := h.d.Queries()
	rows, err := q.GomodFilesOfModule(ctx, store.GomodFilesOfModuleParams{Repository: repository, ModulePath: module})
	if err != nil {
		h.d.Fail(w, "go latest", err)
		return
	}
	best, found := Latest(published(rows))
	// The Java store's own choice competes with ours: the best of both
	// stores is the best of the two bests.
	theirs, body, answered, err := h.upstreamLatest(r, repository, req.module)
	if err != nil && found && upstream.Outage(err) {
		// The Java service failed: the best of this store.
		h.d.Log.Warn("go: the Java artifact service failed; @latest is the latest of this store", "module", module, "error", err)
		answered, err = false, nil
		upstream.MarkLocalOnly(w)
	}
	if err != nil {
		h.upstreamFailed(w, err)
		return
	}
	if answered && (!found || better(theirs, best)) {
		w.Header().Set(upstream.Header, upstreamMark)
		respond(w, http.StatusOK, jsonType, noCache, body)
		return
	}
	if !found {
		fail(w, http.StatusNotFound, "not found: no published versions of "+module)
		return
	}
	files, err := q.GomodFilesOfVersion(ctx, store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: best.Text})
	if err != nil {
		h.d.Fail(w, "go latest", err)
		return
	}
	byKind := kindsOf(files)
	info, stored := byKind[KindInfo]
	if !stored {
		zip, ok := byKind[KindZip]
		if !ok { // collected between the two reads
			fail(w, http.StatusNotFound, "not found: no published versions of "+module)
			return
		}
		respond(w, http.StatusOK, jsonType, cacheOf(w), derivedInfo(best.Text, zip.CreatedAt.Time))
		return
	}
	f, _, err := h.d.Volume.OpenFile(info.Path)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read the .info of "+module+"@"+best.Text)
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxInfoBytes))
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read the .info of "+module+"@"+best.Text)
		return
	}
	respond(w, http.StatusOK, jsonType, cacheOf(w), raw)
}

func kindsOf(rows []store.GomodFilesOfVersionRow) map[string]store.GomodFilesOfVersionRow {
	out := map[string]store.GomodFilesOfVersionRow{}
	for _, row := range rows {
		out[row.Kind] = row
	}
	return out
}

func visible(byKind map[string]store.GomodFilesOfVersionRow) bool {
	_, mod := byKind[KindMod]
	_, zip := byKind[KindZip]
	return mod && zip
}

// derivedInfo is the .info of a version that was published without one:
// the version and the time its zip landed, in whole seconds.
func derivedInfo(version string, published time.Time) []byte {
	return []byte(`{"Version":"` + version + `","Time":"` + published.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z") + `"}` + "\n")
}

// file answers @v/<version>.info, .mod and .zip.
func (h *handler) file(w http.ResponseWriter, r *http.Request, repository, module string, req request) {
	ctx := r.Context()
	version, ok := Unescape(req.version)
	if _, canonical := ParseVersion(version); !ok || !canonical {
		fail(w, http.StatusNotFound, "invalid version "+req.version+": not a canonical semantic version")
		return
	}
	notFound := func() { fail(w, http.StatusNotFound, "not found: "+module+"@"+version) }
	key := store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version}
	rows, err := h.d.Queries().GomodFilesOfVersion(ctx, key)
	if err != nil {
		h.d.Fail(w, "go file", err)
		return
	}
	byKind := kindsOf(rows)
	if !visible(byKind) {
		// A local miss: copy the whole version from the Java service, then
		// go on as if it had always been here.
		_, err := h.copyVersion(ctx, upstream.CallerOf(r), coordinate{repository, module, version, req.module, req.version})
		switch {
		case errors.Is(err, upstream.ErrOff), errors.Is(err, upstream.ErrNotFound):
			notFound()
			return
		case err != nil:
			h.upstreamFailed(w, err)
			return
		}
		if rows, err = h.d.Queries().GomodFilesOfVersion(ctx, key); err != nil {
			h.d.Fail(w, "go file", err)
			return
		}
		if byKind = kindsOf(rows); !visible(byKind) {
			notFound()
			return
		}
		w.Header().Set(upstream.Header, upstreamMark)
	}
	row, stored := byKind[req.kind]
	if !stored {
		if req.kind != KindInfo {
			notFound()
			return
		}
		respond(w, http.StatusOK, jsonType, immutable, derivedInfo(version, byKind[KindZip].CreatedAt.Time))
		return
	}
	f, info, err := h.d.Volume.OpenFile(row.Path)
	if err != nil {
		if !errors.Is(err, blobfs.ErrNotFound) {
			h.d.Log.Error("go file: the stored file could not be opened", "path", row.Path, "error", err)
		}
		fail(w, http.StatusNotFound, "the bytes of "+module+"@"+version+"."+req.kind+" are not stored")
		return
	}
	defer f.Close()
	if err := h.d.Files.Touch(ctx, row.Path); err != nil {
		h.d.Fail(w, "go access time", err)
		return
	}
	w.Header().Set("Content-Type", contentTypeOf(req.kind))
	w.Header().Set("ETag", `"`+row.Sha256+`"`)
	w.Header().Set("Cache-Control", immutable)
	_ = httpkit.SendFile(w, r, http.StatusOK, f, info.Size, h.d.Config.DownloadStallTimeout)
}

func contentTypeOf(kind string) string {
	switch kind {
	case KindZip:
		return "application/zip"
	case KindInfo:
		return jsonType
	}
	return textType
}
