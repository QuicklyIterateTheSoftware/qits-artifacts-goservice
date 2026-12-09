package npm

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// view is one package as a client sees it: the versions and tags here, and
// with the upstream on those of the Java service that are not here. Both
// lists are in byte order.
type view struct {
	versions []viewVersion
	tags     []viewTag
	// java: part of the view came from the Java service.
	java bool
}

type viewVersion struct {
	version  string
	manifest node // the stored manifest, an object
	// shasum and integrity are set in dist. For a Java version they are the
	// values its packument carries already.
	shasum, integrity string
}

type viewTag struct{ tag, version string }

func (v *view) has(version string) bool {
	_, found := slices.BinarySearchFunc(v.versions, version, func(e viewVersion, t string) int { return strings.Compare(e.version, t) })
	return found
}

// tagsJSON is the bare {tag: version} map of the dist-tag routes.
func (v *view) tagsJSON() []byte {
	tags := newObject()
	for _, t := range v.tags {
		tags.set(t.tag, str(t.version))
	}
	return []byte(node{kind: kObject, obj: tags}.compact())
}

// load builds the view of a package. java is the package in the Java
// service, or nil.
func (h *registry) load(ctx context.Context, repository string, pkg packageName, java *javaPackage) (*view, error) {
	q := h.d.Queries()
	rows, err := q.NpmListVersions(ctx, store.NpmListVersionsParams{Repository: repository, PackageName: pkg.full})
	if err != nil {
		return nil, err
	}
	v := &view{}
	for _, row := range rows {
		manifest, err := parseJSON([]byte(row.ManifestJson))
		if err != nil || manifest.kind != kObject {
			return nil, refuse(http.StatusInternalServerError, "stored manifest for "+pkg.full+" is not a JSON object")
		}
		v.versions = append(v.versions, viewVersion{row.Version, manifest, row.Shasum, row.Integrity})
	}
	tags, err := q.NpmListDistTags(ctx, store.NpmListDistTagsParams{Repository: repository, PackageName: pkg.full})
	if err != nil {
		return nil, err
	}
	for _, t := range tags {
		v.tags = append(v.tags, viewTag{t.Tag, t.Version})
	}
	if java == nil {
		return v, nil
	}

	// The Java service's versions that are not here. A version deleted here
	// (a tombstone) stays hidden.
	hidden := map[string]bool{}
	if java.versions.len() > 0 {
		stones, err := q.NpmListTombstones(ctx, store.NpmListTombstonesParams{Repository: repository, PackageName: pkg.full})
		if err != nil {
			return nil, err
		}
		for _, s := range stones {
			hidden[s] = true
		}
	}
	local := len(v.versions)
	for _, version := range java.versions.keys {
		manifest, ok := java.version(version)
		if !ok || hidden[version] || v.hasAmong(local, version) {
			continue
		}
		e := viewVersion{version: version, manifest: manifest}
		if dist, ok := manifest.member("dist"); ok {
			e.shasum, _ = dist.text("shasum")
			e.integrity, _ = dist.text("integrity")
		}
		v.versions = append(v.versions, e)
		v.java = true
	}
	slices.SortFunc(v.versions, func(a, b viewVersion) int { return strings.Compare(a.version, b.version) })

	// The Java service's tags that are not set here and name a version of
	// the view.
	set := map[string]bool{}
	for _, t := range v.tags {
		set[t.tag] = true
	}
	for _, tag := range java.tags.keys {
		version, ok := java.tag(tag)
		if !ok || set[tag] || !v.has(version) {
			continue
		}
		v.tags = append(v.tags, viewTag{tag, version})
		v.java = true
	}
	slices.SortFunc(v.tags, func(a, b viewTag) int { return strings.Compare(a.tag, b.tag) })
	return v, nil
}

// hasAmong looks in the first n versions (the local ones, sorted).
func (v *view) hasAmong(n int, version string) bool {
	_, found := slices.BinarySearchFunc(v.versions[:n], version, func(e viewVersion, t string) int { return strings.Compare(e.version, t) })
	return found
}

// packumentJSON is the hosted packument of the Java service: four keys, in
// this order. In each version, dist.tarball, dist.shasum, dist.integrity,
// name and version are set: a key that was there keeps its place, a new key
// goes to the end. base is the tarball URL prefix.
func packumentJSON(pkg packageName, v *view, base string) []byte {
	var b bytes.Buffer
	b.WriteString(`{"_id":`)
	writeString(&b, pkg.full)
	b.WriteString(`,"name":`)
	writeString(&b, pkg.full)
	b.WriteString(`,"dist-tags":`)
	b.Write(v.tagsJSON())
	b.WriteString(`,"versions":{`)
	for i, e := range v.versions {
		if i > 0 {
			b.WriteByte(',')
		}
		m := e.manifest.obj
		dist, ok := m.get("dist")
		if !ok || dist.kind != kObject {
			dist = node{kind: kObject, obj: newObject()}
		}
		dist.obj.set("tarball", str(base+"/"+pkg.full+"/-/"+pkg.tarballFile(e.version)))
		dist.obj.set("shasum", str(e.shasum))
		dist.obj.set("integrity", str(e.integrity))
		m.set("dist", dist)
		m.set("name", str(pkg.full))
		m.set("version", str(e.version))
		writeString(&b, e.version)
		b.WriteByte(':')
		e.manifest.write(&b)
	}
	b.WriteString("}}")
	return b.Bytes()
}

var (
	authorityPattern = regexp.MustCompile(`^[A-Za-z0-9.\-\[\]:]{1,253}(?::\d{1,5})?$`)
	schemePattern    = regexp.MustCompile(`^https?$`)
)

// firstToken is the first entry of a comma list, trimmed; "" when blank.
func firstToken(header string) string {
	first, _, _ := strings.Cut(header, ",")
	return strings.TrimSpace(first)
}

// externalBase is the absolute prefix of every dist.tarball, taken from the
// request only: X-Forwarded-Host, -Proto and -Port when a proxy sent them,
// else the authority the client dialled.
func externalBase(r *http.Request, repository string) (string, error) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	authority := r.Host
	if forwarded := firstToken(r.Header.Get("X-Forwarded-Host")); forwarded != "" {
		authority = forwarded
		if proto := firstToken(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			scheme = strings.ToLower(proto)
		}
		port := firstToken(r.Header.Get("X-Forwarded-Port"))
		defaultPort := (scheme == "http" && port == "80") || (scheme == "https" && port == "443")
		if port != "" && !strings.Contains(authority, ":") && !defaultPort {
			authority += ":" + port
		}
	}
	if !authorityPattern.MatchString(authority) || !schemePattern.MatchString(scheme) {
		return "", refuse(http.StatusBadRequest, "cannot build an absolute tarball url from this request's Host/X-Forwarded-* headers")
	}
	return scheme + "://" + authority + Mount + "/" + repository, nil
}

// packument answers GET and HEAD of a package: the full document, whatever
// the Accept header asks for.
func (h *registry) packument(w http.ResponseWriter, r *http.Request, repository, rawPkg string) error {
	if err := h.repository(r, repository); err != nil {
		return err
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	base, err := externalBase(r, repository)
	if err != nil {
		return err
	}
	v, err := h.view(w, r, repository, pkg)
	if err != nil {
		return err
	}
	if len(v.versions) == 0 {
		// npm reads this as "not published yet" and goes on to publish.
		return refuse(http.StatusNotFound, "no such package: "+pkg.full)
	}
	if v.java {
		w.Header().Set(upstream.Header, "java")
	}
	sendJSON(w, http.StatusOK, packumentJSON(pkg, v, base))
	return nil
}

// view is the package for a read: with the upstream on, merged with the
// Java packument. When the Java service fails (upstream.Outage), the view
// is this store alone, if it holds a version; else the read fails, since
// "could not ask" must not read as "not published". A view of this store
// alone is marked on w (upstream.MarkLocalOnly).
func (h *registry) view(w http.ResponseWriter, r *http.Request, repository string, pkg packageName) (*view, error) {
	java, err := h.readJavaPackument(upstream.Listing(r.Context()), upstream.CallerOf(r), repository, pkg)
	if err == nil {
		return h.load(r.Context(), repository, pkg, java)
	}
	failed := javaError(err, "the versions of "+pkg.full+" that it holds are not known")
	if !upstream.Outage(err) {
		return nil, failed
	}
	v, lerr := h.load(r.Context(), repository, pkg, nil)
	if lerr != nil {
		return nil, lerr
	}
	if len(v.versions) == 0 {
		return nil, failed
	}
	h.d.Log.Warn("npm: the Java artifact service failed; the packument lists this store only", "package", pkg.full, "error", err)
	upstream.MarkLocalOnly(w)
	return v, nil
}
