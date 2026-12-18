package npm

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// view is one package as a client sees it: its versions and tags. Both
// lists are in byte order.
type view struct {
	versions []viewVersion
	tags     []viewTag
}

type viewVersion struct {
	version  string
	manifest node // the stored manifest, an object
	// shasum and integrity are set in dist.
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

// load builds the view of a package.
func (h *registry) load(ctx context.Context, repository string, pkg packageName) (*view, error) {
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
	return v, nil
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
func externalBase(r *http.Request, mount, repository string) (string, error) {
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
	return scheme + "://" + authority + mount + "/" + repository, nil
}

// packument answers GET and HEAD of a package: the full document, whatever
// the Accept header asks for.
func (h *registry) packument(w http.ResponseWriter, r *http.Request, mount, repository, rawPkg string, proxyOnly bool) error {
	typ, err := h.repository(r, repository, proxyOnly)
	if err != nil {
		return err
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	base, err := externalBase(r, mount, repository)
	if err != nil {
		return err
	}
	if typ.Key == repositories.NPMProxy.Key {
		return h.proxyPackument(w, r, repository, pkg, base)
	}
	v, err := h.load(r.Context(), repository, pkg)
	if err != nil {
		return err
	}
	if len(v.versions) == 0 {
		// npm reads this as "not published yet" and goes on to publish.
		return refuse(http.StatusNotFound, "no such package: "+pkg.full)
	}
	sendJSON(w, http.StatusOK, packumentJSON(pkg, v, base))
	return nil
}
