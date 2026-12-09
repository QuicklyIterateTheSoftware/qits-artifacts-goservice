package npm

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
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
func (h *registry) distTags(w http.ResponseWriter, r *http.Request, repository, rawPkg string) error {
	if err := h.repository(r, repository); err != nil {
		return err
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	v, err := h.view(w, r, repository, pkg)
	if err != nil {
		return err
	}
	if len(v.versions) == 0 {
		return refuse(http.StatusNotFound, "no such package: "+pkg.full)
	}
	if v.java {
		w.Header().Set(upstream.Header, "java")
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
	if err := h.repository(r, repository); err != nil {
		return err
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
	who := upstream.CallerOf(r)
	java, err := h.javaPackument(ctx, who, repository, pkg, "the dist-tags of "+pkg.full+" cannot be moved now")
	if err != nil {
		return err
	}
	q := h.d.Queries()
	key := store.NpmGetTombstoneParams{Repository: repository, PackageName: pkg.full, Version: version}
	missing := refuse(http.StatusNotFound, "cannot point the "+tag+" dist-tag at "+pkg.full+"@"+version+
		" — no such version is published here; publish it first")
	if _, err := q.NpmGetManifest(ctx, store.NpmGetManifestParams(key)); isNoRows(err) {
		// Not here. A version that only the Java service has is copied
		// first, so the tag never names a version this store lacks. A
		// version deleted here stays deleted.
		if _, err := q.NpmGetTombstone(ctx, key); err == nil {
			return missing
		} else if !isNoRows(err) {
			return err
		}
		if ok, err := h.adoptVersion(ctx, who, repository, pkg, version, java); err != nil {
			return err
		} else if !ok {
			return missing
		}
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
		return moveTag(ctx, q, repository, pkg.full, tag, version, java)
	})
	if err != nil {
		return err
	}
	v, err := h.load(ctx, repository, pkg, java)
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
// applies against the tag as it is now: the tag here, or else the Java
// service's (unless the version it names was deleted here).
func moveTag(ctx context.Context, q *store.Queries, repository, pkg, tag, version string, java *javaPackage) error {
	if tag == "latest" {
		current, err := q.NpmGetDistTag(ctx, store.NpmGetDistTagParams{Repository: repository, PackageName: pkg, Tag: tag})
		have := err == nil
		if err != nil && !isNoRows(err) {
			return err
		}
		if named, ok := java.tag(tag); !have && ok {
			_, err := q.NpmGetTombstone(ctx, store.NpmGetTombstoneParams{Repository: repository, PackageName: pkg, Version: named})
			if err != nil && !isNoRows(err) {
				return err
			}
			current, have = named, err != nil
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
