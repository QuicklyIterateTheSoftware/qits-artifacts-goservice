// Package sbom is the SBOM store: /artifacts/sboms/<packageType>/<name>...
// (java-surface.md, 15.2).
//
// The wire: PUT .../<type>/<name>/-/<version> publishes one CycloneDX JSON
// document (a CI run only; the publish guard checks that before the route),
// GET and HEAD serve it byte for byte, GET .../<type>/<name> lists the
// stored versions of one package. DELETE answers 405, everything else 404,
// in plain text.
//
// The volume: sboms/<repository>/<type>/<name>/-/<version>.cdx.json. A name
// with slashes (@qits/ui, qits/qits-ci) is so many directories. No name
// segment starts with "-", so the "-" directory always ends the name. The
// repository is always the seeded row "sboms". Each file has its stored_file
// row and an sbom_document row.
//
// The first document of an identity wins. A second PUT answers 200 with the
// stored row and "alreadyPublished": true, also for other bytes.
//
// The Java service during the migration: a document that is not here is
// copied from the Java service first (GET, HEAD, and the check of a PUT),
// with the creation time the Java service recorded, and then answered from
// here. The package listing is the union of both stores.
//
// For the GC and the explorer: List, Versions, Has, Find and Delete. For the
// backfill: Copy.
package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/sboms"

// Repository is the one repository of this wire: the path has no repository
// segment.
const Repository = "sboms"

const (
	cacheForever = "public, max-age=31536000, immutable"
	mediaType    = "application/vnd.cyclonedx+json"
	// listingCap bounds the Java service's package listing held in memory.
	listingCap = 8 << 20
)

// PackageTypes are the kinds of artifact a document may describe.
var PackageTypes = []string{"daemon", "docker", "go", "maven", "npm"}

// specVersions are the CycloneDX versions the store accepts.
var specVersions = []string{"1.4", "1.5", "1.6"}

// The Java grammar (SbomPaths). "@", ":" and "/" inside a name may be sent
// literal or percent-encoded; the "/-/" separator is literal only.
const (
	typePattern    = `([a-z]{2,16})`
	segmentPattern = `(?:(?:@|%40)?[A-Za-z0-9](?:[A-Za-z0-9._~-]|:|%3[aA]){0,127})`
	namePattern    = `(` + segmentPattern + `(?:(?:/|%2[fF])` + segmentPattern + `){0,3})`
	versionPattern = `([A-Za-z0-9][A-Za-z0-9._+-]{0,127})`
)

var (
	packagePath  = regexp.MustCompile(`^` + Mount + `/` + typePattern + `/` + namePattern + `$`)
	documentPath = regexp.MustCompile(`^` + Mount + `/` + typePattern + `/` + namePattern + `/-/` + versionPattern + `$`)
)

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "sbom", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	d.CountWith(repositories.SBOMs.Key, func(ctx context.Context, repository string) (int64, int64, error) {
		row, err := store.New(d.DB).SbomCount(ctx, repository)
		return row.Items, row.Bytes, err
	})
	h := &handler{d}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain

type handler struct{ d *app.Deps }

// identity names one document.
type identity struct{ packageType, name, version string }

func (id identity) key() store.SbomGetDocumentParams {
	return store.SbomGetDocumentParams{Repository: Repository, PackageType: id.packageType, PackageName: id.name, Version: id.version}
}

// ServeHTTP is the route table. The path is matched as the client sent it.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	// The document route first: "-" is never a name segment, so a path
	// with "/-/" cannot be a package.
	if m := documentPath.FindStringSubmatch(path); m != nil {
		if name, err := url.PathUnescape(m[2]); err == nil {
			id := identity{m[1], name, m[3]}
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				h.serve(w, r, id)
				return
			case http.MethodPut:
				h.publish(w, r, id)
				return
			}
		}
	} else if m := packagePath.FindStringSubmatch(path); m != nil && r.Method == http.MethodGet {
		if name, err := url.PathUnescape(m[2]); err == nil {
			h.versions(w, r, m[1], name)
			return
		}
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(path, Mount+"/") {
		httpkit.Text(w, http.StatusMethodNotAllowed, "this sbom store does not implement delete")
		return
	}
	httpkit.Text(w, http.StatusNotFound, "not a route this sbom store serves: "+path)
}

// admit makes the two checks every route starts with: the package type,
// then the repository row.
func (h *handler) admit(w http.ResponseWriter, r *http.Request, packageType string) bool {
	if !knownType(packageType) {
		httpkit.Text(w, http.StatusBadRequest, "unknown package type '"+packageType+"'; this store serves "+strings.Join(PackageTypes, ", "))
		return false
	}
	_, err := repositories.Find(r.Context(), h.d.DB, Repository, repositories.SBOMs)
	switch {
	case err == nil:
		return true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		httpkit.Text(w, http.StatusNotFound, "no such sbom repository '"+Repository+
			`'; create it with PUT /artifacts/api/repositories/`+Repository+` {"type":"sboms"}`)
	default:
		h.fail(w, "finding the sbom repository", err)
	}
	return false
}

func knownType(t string) bool {
	for _, k := range PackageTypes {
		if k == t {
			return true
		}
	}
	return false
}

// fail logs err and answers the family's 500.
func (h *handler) fail(w http.ResponseWriter, what string, err error) {
	h.d.Log.Error(what+" failed", "error", err)
	httpkit.Text(w, http.StatusInternalServerError, "internal sbom store error")
}

// upstreamFailure answers a failed call to the Java service in plain text:
// never a 404, a client reads that as "not published".
func (h *handler) upstreamFailure(w http.ResponseWriter, err error) {
	h.d.Log.Warn("the Java service did not answer an sbom request", "error", err)
	var status *upstream.StatusError
	if errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden) {
		httpkit.Text(w, status.Status, "the Java artifact service refused the credential")
		return
	}
	httpkit.Text(w, http.StatusBadGateway, "the Java artifact service could not answer this request")
}

// find returns the document's row: the local one, or the one made by
// copying the document from the Java service. found is false when neither
// store has it. upstreamErr is set when the Java service could not tell.
func (h *handler) find(r *http.Request, id identity) (row store.SbomDocument, found bool, upstreamErr, err error) {
	ctx := r.Context()
	q := store.New(h.d.DB)
	row, err = q.SbomGetDocument(ctx, id.key())
	if err == nil {
		return row, true, nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil, err
	}
	copied, upErr := h.copyFromJava(r, id)
	if upErr != nil || !copied {
		return row, false, upErr, nil
	}
	row, err = q.SbomGetDocument(ctx, id.key())
	return row, err == nil, nil, err
}

// copyFromJava is Copy for a read: a document that the Java service does
// not have, and an upstream that is off, are "not found", not an error.
func (h *handler) copyFromJava(r *http.Request, id identity) (bool, error) {
	_, _, err := copyDocument(r.Context(), h.d, upstream.CallerOf(r), id)
	if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		return false, nil
	}
	// A lost race is a success too: the caller reads the winner's row.
	return err == nil, err
}

// Copy copies one document from the Java service into this store, with the
// creation time and spec version of the Java listing. It is for the
// backfill; a read does the same on a miss.
//
// copied is false and bytes is 0 when the document is stored here already.
// bytes is what this call fetched from the Java service. The Java service
// does not have it: an error that wraps upstream.ErrNotFound. Upstream off:
// upstream.ErrOff. On an error nothing is stored.
func Copy(ctx context.Context, d *app.Deps, who upstream.Caller, packageType, packageName, version string) (copied bool, bytes int64, err error) {
	id := identity{packageType, packageName, version}
	_, err = store.New(d.DB).SbomGetDocument(ctx, id.key())
	if err == nil {
		return false, 0, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, 0, err
	}
	return copyDocument(ctx, d, who, id)
}

// copyDocument fetches a document that is not here and stores it. This is
// the one place that copies a document from the upstream.
func copyDocument(ctx context.Context, d *app.Deps, who upstream.Caller, id identity) (bool, int64, error) {
	if !d.Upstream.Enabled() {
		return false, 0, upstream.ErrOff
	}
	pkg := wirePackagePath(id.packageType, id.name)
	got, err := d.Upstream.Fetch(ctx, who, pkg+"/-/"+url.PathEscape(id.version), blobfs.WriteOptions{MaxBytes: d.Config.Limits.SBOM})
	if err != nil {
		if errors.Is(err, upstream.ErrNotFound) {
			err = fmt.Errorf("sbom: %s %s version %s: %w", id.packageType, id.name, id.version, err)
		}
		return false, 0, err
	}
	defer got.Temp.Discard()
	size := got.Temp.Size()
	listed, err := javaListing(ctx, d, who, pkg)
	if err != nil {
		return false, size, err
	}
	for _, v := range listed {
		if v.Version != id.version {
			continue
		}
		if v.Digest != "sha256:"+got.Temp.SHA256() {
			return false, size, fmt.Errorf("%w: the listing says %s, the document is sha256:%s", upstream.ErrBroken, v.Digest, got.Temp.SHA256())
		}
		createdAt, err := time.Parse(time.RFC3339Nano, v.CreatedAt)
		if err != nil {
			return false, size, fmt.Errorf("%w: createdAt %q", upstream.ErrBroken, v.CreatedAt)
		}
		spec := v.SpecVersion
		if spec == "" {
			_, params, _ := mime.ParseMediaType(got.Header.Get("Content-Type"))
			spec = params["version"]
		}
		outcome, _, err := storeDocument(ctx, d, got.Temp, id, spec, createdAt, files.SourceUpstream, "")
		// Not Created: another writer stored this identity first.
		return err == nil && outcome == files.Created, size, err
	}
	return false, size, fmt.Errorf("%w: the listing does not name version %s", upstream.ErrBroken, id.version)
}

// wirePackagePath is a package's path on the Java service. Each name segment
// is escaped on its own, so the slashes of a nested name stay slashes.
func wirePackagePath(packageType, name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return Mount + "/" + url.PathEscape(packageType) + "/" + strings.Join(parts, "/")
}

// javaVersion is one entry of the Java service's package listing.
type javaVersion struct {
	Version     string `json:"version"`
	CreatedAt   string `json:"createdAt"`
	SizeBytes   int64  `json:"sizeBytes"`
	SpecVersion string `json:"specVersion"`
	Digest      string `json:"digest"`
}

// javaListing reads the Java service's listing of one package. A package
// the Java service does not know, and an upstream that is off, are an empty
// list.
func javaListing(ctx context.Context, d *app.Deps, who upstream.Caller, packagePath string) ([]javaVersion, error) {
	var listing struct {
		Versions []javaVersion `json:"versions"`
	}
	err := d.Upstream.GetJSON(ctx, who, packagePath, listingCap, &listing)
	if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		return nil, nil
	}
	return listing.Versions, err
}

// storeDocument writes the file, its stored_file row and the sbom_document row in
// one step. The first writer of an identity wins: the outcome says so.
func storeDocument(ctx context.Context, d *app.Deps, temp *blobfs.Temp, id identity, spec string, createdAt time.Time, source, publisher string) (files.Outcome, store.StoredFile, error) {
	path, err := Path(id.packageType, id.name, id.version)
	if err != nil {
		temp.Discard()
		return 0, store.StoredFile{}, err
	}
	sha, size := temp.SHA256(), temp.Size()
	return d.Files.Publish(ctx, temp, files.New{
		Path: path, Repository: Repository, ContentType: mediaType + "; version=" + spec, PublishedBy: publisher, Source: source,
	}, func(q *store.Queries) error {
		return q.SbomInsertDocument(ctx, store.SbomInsertDocumentParams{
			Repository: Repository, PackageType: id.packageType, PackageName: id.name, Version: id.version,
			Path: path, Sha256: sha, SizeBytes: size, SpecVersion: spec, CreatedAt: stamp(createdAt), Source: source,
		})
	})
}

// Path is a document's file on the volume:
// sboms/sboms/<type>/<name segments...>/-/<version>.cdx.json.
func Path(packageType, name, version string) (string, error) {
	segments := append([]string{packageType}, strings.Split(name, "/")...)
	segments = append(segments, "-", version+".cdx.json")
	return repositories.Path(repositories.SBOMs, Repository, segments...)
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, id identity) {
	d, ctx := h.d, r.Context()
	if !h.admit(w, r, id.packageType) {
		return
	}
	row, found, upErr, err := h.find(r, id)
	switch {
	case err != nil:
		h.fail(w, "reading an sbom document's row", err)
		return
	case upErr != nil:
		h.upstreamFailure(w, upErr)
		return
	case !found:
		httpkit.Text(w, http.StatusNotFound, "no such sbom document: "+id.packageType+" "+id.name+" version "+id.version)
		return
	}
	f, _, err := d.Volume.OpenFile(row.Path)
	if errors.Is(err, blobfs.ErrNotFound) {
		httpkit.Text(w, http.StatusNotFound, "the bytes of the sbom for "+id.name+" "+id.version+" are not stored")
		return
	}
	if err != nil {
		h.fail(w, "opening an sbom document", err)
		return
	}
	defer f.Close()
	// HEAD counts as a read too. The GC reads this time.
	if err := store.New(d.DB).SbomTouchDocument(ctx, store.SbomTouchDocumentParams{
		Repository: Repository, PackageType: id.packageType, PackageName: id.name, Version: id.version, Now: stamp(d.Clock()),
	}); err != nil {
		d.Log.Warn("touching an sbom document failed", "error", err)
	}
	w.Header().Set("Content-Type", mediaType+"; version="+row.SpecVersion)
	w.Header().Set("ETag", `"`+row.Sha256+`"`)
	w.Header().Set("Docker-Content-Digest", "sha256:"+row.Sha256)
	w.Header().Set("Cache-Control", cacheForever)
	_ = httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, d.Config.DownloadStallTimeout)
}

// versions is GET .../<type>/<name>: the stored versions, newest first.
// During the migration it adds the versions only the Java service holds.
func (h *handler) versions(w http.ResponseWriter, r *http.Request, packageType, name string) {
	d, ctx := h.d, r.Context()
	if !h.admit(w, r, packageType) {
		return
	}
	rows, err := store.New(d.DB).SbomListVersions(ctx, store.SbomListVersionsParams{Repository: Repository, PackageType: packageType, PackageName: name})
	if err != nil {
		h.fail(w, "listing the sbom versions", err)
		return
	}
	type listed struct {
		at     time.Time
		fields object
	}
	var all []listed
	local := map[string]bool{}
	for _, row := range rows {
		local[row.Version] = true
		all = append(all, listed{row.CreatedAt.Time, object{
			{"version", row.Version}, {"createdAt", httpkit.Instant(row.CreatedAt.Time)}, {"sizeBytes", row.SizeBytes},
			{"specVersion", row.SpecVersion}, {"digest", "sha256:" + row.Sha256},
		}})
	}
	java, err := javaListing(upstream.Listing(ctx), d, upstream.CallerOf(r), wirePackagePath(packageType, name))
	if err != nil && len(rows) > 0 && upstream.Outage(err) {
		// The Java service failed: the versions held here alone.
		d.Log.Warn("sbom: the Java service failed; the list names this store only", "type", packageType, "name", name, "error", err)
		upstream.MarkLocalOnly(w)
		java, err = nil, nil
	}
	if err != nil {
		h.upstreamFailure(w, err)
		return
	}
	for _, v := range java {
		if local[v.Version] {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, v.CreatedAt)
		all = append(all, listed{at, object{
			{"version", v.Version}, {"createdAt", v.CreatedAt}, {"sizeBytes", v.SizeBytes},
			{"specVersion", v.SpecVersion}, {"digest", v.Digest},
		}})
	}
	if len(all) == 0 {
		httpkit.Text(w, http.StatusNotFound, "no such sbom package: "+packageType+" "+name)
		return
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].at.After(all[j].at) })
	out := make([]object, 0, len(all))
	for _, l := range all {
		out = append(out, l.fields)
	}
	writeJSON(w, http.StatusOK, object{{"packageType", packageType}, {"packageName", name}, {"versions", out}})
}

func (h *handler) publish(w http.ResponseWriter, r *http.Request, id identity) {
	d, ctx := h.d, r.Context()
	if !h.admit(w, r, id.packageType) {
		return
	}
	// The document is parsed before anything is stored, so it is read into
	// memory, bounded by the cap while it is read.
	limit := d.Config.Limits.SBOM
	body, err := io.ReadAll(io.LimitReader(httpkit.Upload(w, r, d.Config.UploadIdleTimeout), limit+1))
	switch {
	case err != nil && httpkit.UploadFailure(w, err): // the bare 413 of the global ceiling
		return
	case err != nil:
		httpkit.Text(w, http.StatusBadRequest, "the upload stream failed: "+err.Error())
		return
	case int64(len(body)) > limit:
		httpkit.Close(w)
		httpkit.Text(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the sbom document exceeds qits.artifacts.sbom.max-size (%d bytes)", limit))
		return
	}
	spec, refusal := check(body)
	if refusal != "" {
		httpkit.Text(w, http.StatusBadRequest, refusal)
		return
	}
	already := func(row store.SbomDocument) {
		writeJSON(w, http.StatusOK, append(describe(row), field{"alreadyPublished", true}))
	}
	// A document that only the Java service holds counts as published: it
	// is copied first, and the answer describes it.
	row, found, upErr, err := h.find(r, id)
	switch {
	case err != nil:
		h.fail(w, "reading an sbom document's row", err)
		return
	case upErr != nil:
		h.upstreamFailure(w, upErr) // cannot tell: refuse, do not publish over it
		return
	case found:
		already(row)
		return
	}
	temp, err := d.Volume.Stage(ctx, bytes.NewReader(body), blobfs.WriteOptions{})
	if err != nil {
		h.fail(w, "staging an sbom document", err)
		return
	}
	createdAt := d.Clock().UTC().Truncate(time.Microsecond)
	outcome, _, err := storeDocument(ctx, d, temp, id, spec, createdAt, files.SourcePublish, ingress.Publisher(ctx).Subject)
	if err != nil {
		h.fail(w, "publishing an sbom document", err)
		return
	}
	// Read the row back for both outcomes: the loser of a race answers
	// with the winner's row.
	row, err = store.New(d.DB).SbomGetDocument(ctx, id.key())
	switch {
	case err != nil:
		h.fail(w, "reading the published sbom document", err)
	case outcome == files.Created:
		writeJSON(w, http.StatusCreated, describe(row))
	default:
		already(row)
	}
}

// check validates a document as the Java service does and returns its
// specVersion, or the sentence of the 400.
func check(body []byte) (spec, refusal string) {
	if len(body) == 0 {
		return "", "an empty body is not an sbom document"
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(body, &document); err != nil {
		return "", "the body is not a JSON document: " + err.Error()
	}
	if document == nil { // the literal null
		return "", "the body is not a JSON document: the document is null, not an object"
	}
	if format, isString := text(document["bomFormat"]); !isString || format != "CycloneDX" {
		return "", `not a CycloneDX document: bomFormat must be "CycloneDX", got ` + quote(document["bomFormat"])
	}
	spec, isString := text(document["specVersion"])
	if !isString || !contains(specVersions, spec) {
		return "", "unsupported specVersion " + quote(document["specVersion"]) + "; this store accepts " + strings.Join(specVersions, ", ")
	}
	return spec, ""
}

func contains(list []string, v string) bool {
	for _, l := range list {
		if l == v {
			return true
		}
	}
	return false
}

// text decodes a JSON string value.
func text(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// quote names a refused value: "nothing" for a missing or null one, else the
// value in double quotes (a string without its own quotes, anything else as
// compact JSON).
func quote(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "nothing"
	}
	if s, ok := text(raw); ok {
		return `"` + s + `"`
	}
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		return `"` + string(raw) + `"`
	}
	return `"` + compact.String() + `"`
}

func describe(row store.SbomDocument) object {
	return object{
		{"packageType", row.PackageType}, {"packageName", row.PackageName}, {"version", row.Version},
		{"digest", "sha256:" + row.Sha256}, {"sizeBytes", row.SizeBytes}, {"specVersion", row.SpecVersion},
		{"createdAt", httpkit.Instant(row.CreatedAt.Time)},
	}
}

func stamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

// field is one key of a JSON object; an object keeps its keys in the order
// of the Java service.
type field struct {
	key   string
	value any
}

type object []field

// MarshalJSON writes the keys in their order, compact, without escaping
// "<", ">" and "&" (the Java writer does not).
func (o object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for i, f := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := enc.Encode(f.key); err != nil {
			return nil, err
		}
		buf.Truncate(buf.Len() - 1) // the encoder's newline
		buf.WriteByte(':')
		if err := enc.Encode(f.value); err != nil {
			return nil, err
		}
		buf.Truncate(buf.Len() - 1)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// writeJSON writes the object as the Java wire routes do.
func writeJSON(w http.ResponseWriter, status int, o object) {
	raw, err := o.MarshalJSON()
	if err != nil {
		httpkit.Text(w, http.StatusInternalServerError, "internal sbom store error")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
