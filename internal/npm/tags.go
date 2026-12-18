package npm

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// maxDistTagBody is the cap of a dist-tag PUT body, as in the Java service.
const maxDistTagBody = 4096

// tooLarge is this family's 413 for a route's own cap. (The global ceiling
// answers a 413 with no body; httpkit writes that one.)
func tooLarge(what string, limit int64) error {
	return refuse(http.StatusRequestEntityTooLarge, what+" is larger than "+strconv.FormatInt(limit, 10)+" bytes, the cap of this route")
}

// inTx runs fn in one transaction.
func (h *registry) inTx(ctx context.Context, fn func(q *store.Queries) error) error {
	tx, err := h.d.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := fn(store.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// distTags answers GET .../-/package/<pkg>/dist-tags: the bare map.
func (h *registry) distTags(w http.ResponseWriter, r *http.Request, repository, rawPkg string, proxyOnly bool) error {
	typ, err := h.repository(r, repository, proxyOnly)
	if err != nil {
		return err
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	if typ.Key == repositories.NPMProxy.Key {
		return h.proxyDistTags(w, r, repository, pkg)
	}
	v, err := h.load(r.Context(), repository, pkg)
	if err != nil {
		return err
	}
	if len(v.versions) == 0 {
		return refuse(http.StatusNotFound, "no such package: "+pkg.full)
	}
	sendJSON(w, http.StatusOK, v.tagsJSON())
	return nil
}

// putDistTag answers PUT .../dist-tags/<tag>: point a tag at a published
// version. The body is the version as a JSON string, or as bare text.
func (h *registry) putDistTag(w http.ResponseWriter, r *http.Request, repository, rawPkg, tag string) error {
	if r.ContentLength > maxDistTagBody {
		return tooLarge("the body of a dist-tag PUT", maxDistTagBody)
	}
	typ, err := h.repository(r, repository, false)
	if err != nil {
		return err
	}
	if typ.Key == repositories.NPMProxy.Key {
		return refuse(http.StatusMethodNotAllowed, "this npm proxy registry does not implement publish")
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(httpkit.Upload(w, r, h.d.Config.UploadIdleTimeout), maxDistTagBody+1))
	switch {
	case err != nil && httpkit.UploadFailure(w, err):
		return errAnswered
	case err != nil:
		return refuse(http.StatusBadRequest, "the body of the "+tag+" dist-tag PUT for "+pkg.full+" did not arrive")
	case len(raw) > maxDistTagBody:
		return tooLarge("the body of a dist-tag PUT", maxDistTagBody)
	}
	version, err := versionOfBody(raw, pkg, tag)
	if err != nil {
		return err
	}
	ctx := r.Context()
	q := h.d.Queries()
	key := store.NpmGetTombstoneParams{Repository: repository, PackageName: pkg.full, Version: version}
	missing := refuse(http.StatusNotFound, "cannot point the "+tag+" dist-tag at "+pkg.full+"@"+version+
		" — no such version is published here; publish it first")
	if _, err := q.NpmGetManifest(ctx, store.NpmGetManifestParams(key)); isNoRows(err) {
		return missing
	} else if err != nil {
		return err
	}
	err = h.inTx(ctx, func(q *store.Queries) error {
		if err := q.NpmLockPackage(ctx, store.NpmLockPackageParams{Repository: repository, PackageName: pkg.full}); err != nil {
			return err
		}
		// Again under the lock: the GC may have deleted it meanwhile.
		if _, err := q.NpmGetManifest(ctx, store.NpmGetManifestParams(key)); isNoRows(err) {
			return missing
		} else if err != nil {
			return err
		}
		return moveTag(ctx, q, repository, pkg.full, tag, version)
	})
	if err != nil {
		return err
	}
	v, err := h.load(ctx, repository, pkg)
	if err != nil {
		return err
	}
	sendJSON(w, http.StatusOK, v.tagsJSON())
	return nil
}

// versionOfBody reads the version out of a dist-tag PUT body. npm sends a
// JSON string ("1.2.3" with the quotes); curl --data sends bare text.
func versionOfBody(body []byte, pkg packageName, tag string) (string, error) {
	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return "", refuse(http.StatusBadRequest, "no version in the body of the "+tag+" dist-tag PUT for "+pkg.full)
	}
	if !strings.HasPrefix(raw, `"`) {
		return raw, nil
	}
	if parsed, err := parseJSON([]byte(raw)); err == nil && parsed.kind == kString && !blank(parsed.s) {
		return strings.TrimSpace(parsed.s), nil
	}
	return "", refuse(http.StatusBadRequest, "the body of the "+tag+" dist-tag PUT for "+pkg.full+" is not a JSON string naming a version")
}

// moveTag points tag at version. The caller holds the package lock and has
// checked that the version is published. For "latest" the forward rule
// applies against the tag as it is now.
func moveTag(ctx context.Context, q *store.Queries, repository, pkg, tag, version string) error {
	if tag == "latest" {
		current, err := q.NpmGetDistTag(ctx, store.NpmGetDistTagParams{Repository: repository, PackageName: pkg, Tag: tag})
		have := err == nil
		if err != nil && !isNoRows(err) {
			return err
		}
		if have {
			if err := latestMayMove(pkg, current, version); err != nil {
				return err
			}
		}
	}
	return q.NpmSetDistTag(ctx, store.NpmSetDistTagParams{Repository: repository, PackageName: pkg, Tag: tag, Version: version})
}

// latestMayMove is the forward rule: latest moves only to a version that is
// not lower by semver precedence. Both must be semver to be ordered.
func latestMayMove(pkg, current, candidate string) error {
	from, okFrom := ParseSemver(current)
	to, okTo := ParseSemver(candidate)
	if !okFrom || !okTo {
		culprit := candidate
		if !okFrom {
			culprit = current
		}
		return refuse(http.StatusForbidden, "cannot move the latest dist-tag of "+pkg+" from "+current+" to "+candidate+
			" — "+culprit+" is not a semver version, so the two cannot be ordered; this registry publishes semver only")
	}
	if to.Compare(from) >= 0 {
		return nil
	}
	hint := "; publish a higher version, or move a dist-tag other than latest"
	if to.IsPrerelease() {
		hint = "; publish a prerelease under its own dist-tag instead (npm publish --tag main)"
	}
	return refuse(http.StatusForbidden, "cannot move the latest dist-tag of "+pkg+" back from "+current+" to "+candidate+
		" — latest only ever moves forward"+hint)
}
