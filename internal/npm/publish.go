package npm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// ContentHashHeader carries the publisher's content hash of the version.
// The contenthash family keeps the ledger.
const ContentHashHeader = contenthash.Header

// errDocumentTooLarge: the publish document passed the route's cap.
var errDocumentTooLarge = errors.New("npm: the publish document is over the cap")

// capped counts the body and fails the read that passes limit.
type capped struct {
	src   io.Reader
	limit int64
	read  int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.src.Read(p)
	c.read += int64(n)
	if c.read > c.limit {
		return n, errDocumentTooLarge
	}
	return n, err
}

// attachment is one _attachments.<key>.data of a publish document. Its
// base64 text went straight to a temp file on the volume while the document
// was read; the text itself was never kept.
type attachment struct {
	temp      *blobfs.Temp // the decoded tarball; nil when it could not be staged
	blank     bool         // the text was empty or only white space
	notBase64 bool
	err       error // another failure of the staging
	// uses counts the versions that still take this attachment.
	uses int
}

// publishDocument is a publish document as it was read: the tree without
// the tarballs, and the tarballs as temp files.
type publishDocument struct {
	root   node
	staged []*attachment
}

func (p *publishDocument) discard() {
	for _, a := range p.staged {
		if a.temp != nil {
			a.temp.Discard()
		}
	}
}

// readPublish reads the publish document from body. Every
// _attachments.<key>.data string is decoded as a stream into a temp file,
// with its SHA-1 and SHA-512 computed on the way. What stays in memory is
// the document without those strings (the manifests, a few kilobytes for a
// real npm publish, and never more than the route's cap) and the buffers of
// one stream. The caller must call discard.
func (h *registry) readPublish(ctx context.Context, body io.Reader) (*publishDocument, error) {
	doc := &publishDocument{}
	hook := func(path []string) func(io.Reader) any {
		if len(path) != 3 || path[0] != "_attachments" || path[1] == arrayLevel || path[2] != "data" {
			return nil
		}
		return func(text io.Reader) any {
			a := &attachment{}
			decoder := newMimeDecoder(text)
			temp, err := h.d.Volume.Stage(ctx, decoder, h.tarballOptions())
			a.blank, a.notBase64 = !decoder.nonBlank, decoder.bad
			switch {
			case err == nil:
				a.temp = temp
			case !a.notBase64:
				a.err = err
			}
			doc.staged = append(doc.staged, a)
			return a
		}
	}
	root, err := readJSON(body, hook)
	doc.root = root
	return doc, err
}

// attachmentOf finds the tarball of a version: under the key
// <full name>-<version>.tgz, else <unscoped name>-<version>.tgz, else the
// only attachment there is.
func attachmentOf(attachments node, pkg packageName, version string) (*attachment, error) {
	if attachments.kind != kObject || attachments.obj.len() == 0 {
		return nil, refuse(http.StatusBadRequest, "the publish document carries no _attachments")
	}
	entry, _ := attachments.member(pkg.full + "-" + version + ".tgz")
	if entry.kind != kObject {
		entry, _ = attachments.member(pkg.tarballFile(version))
	}
	if entry.kind != kObject && attachments.obj.len() == 1 {
		entry = attachments.obj.vals[attachments.obj.keys[0]]
	}
	if entry.kind != kObject {
		return nil, refuse(http.StatusBadRequest, "no attachment for version "+version)
	}
	data, _ := entry.member("data")
	a, _ := data.ref.(*attachment)
	if data.kind != kStream || a == nil || a.blank {
		return nil, refuse(http.StatusBadRequest, "the attachment for version "+version+" carries no data")
	}
	return a, nil
}

// publish answers PUT /artifacts/npm/<repository>/<pkg>: the document that
// npm publish sends. The guard has let only a CI run in.
func (h *registry) publish(w http.ResponseWriter, r *http.Request, repository, rawPkg string) error {
	limit := h.d.Config.Limits.NPMPublish
	if r.ContentLength > limit {
		return tooLarge("the publish document", limit)
	}
	if err := h.repository(r, repository); err != nil {
		return err
	}
	pkg, err := parsePackage(rawPkg)
	if err != nil {
		return err
	}
	// The content hash is checked for its shape before anything is stored.
	contentHash := ""
	if values := r.Header.Values(ContentHashHeader); len(values) > 0 {
		contentHash = values[0]
		if !contenthash.Valid(contentHash) {
			return refuse(http.StatusBadRequest, contenthash.MalformedMessage(contentHash))
		}
	}

	ctx := r.Context()
	body := &capped{src: httpkit.Upload(w, r, h.d.Config.UploadIdleTimeout), limit: limit}
	doc, err := h.readPublish(ctx, body)
	defer doc.discard()
	if err == nil {
		// Jackson stops after the first value; the cap still counts the rest.
		_, err = io.Copy(io.Discard, body)
		if err != nil && !errors.Is(err, errDocumentTooLarge) && !errors.Is(err, httpkit.ErrCeiling) {
			err = nil
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, errDocumentTooLarge):
		return tooLarge("the publish document", limit)
	case errors.Is(err, httpkit.ErrCeiling):
		httpkit.UploadFailure(w, err)
		return errAnswered
	case errors.Is(err, errEmpty) && body.read == 0:
		return refuse(http.StatusBadRequest, "the publish request carried no body")
	case errors.Is(err, errEmpty):
		return refuse(http.StatusBadRequest, "the publish document is not a JSON object")
	default: // bad JSON, or the upload stopped
		return refuse(http.StatusBadRequest, "the publish document is not valid JSON")
	}
	root := doc.root
	if root.kind != kObject {
		return refuse(http.StatusBadRequest, "the publish document is not a JSON object")
	}
	if declared, ok := root.text("name"); ok && !blank(declared) && declared != pkg.full {
		return refuse(http.StatusBadRequest, "the document names "+declared+" but was PUT under "+pkg.full)
	}
	versions, _ := root.member("versions")
	if versions.kind != kObject || versions.obj.len() == 0 {
		return refuse(http.StatusBadRequest, "the publish document carries no versions")
	}
	attachments, _ := root.member("_attachments")
	// One attachment may serve several versions (the "only attachment"
	// rule): count, so each version gets its own temp file.
	for _, version := range versions.obj.keys {
		if a, err := attachmentOf(attachments, pkg, version); err == nil {
			a.uses++
		}
	}

	// A version that only the Java service holds counts as published, and
	// its latest tag counts for the forward rule: read it before any write.
	java, err := h.javaPackument(ctx, upstream.CallerOf(r), repository, pkg,
		"it is not known whether "+pkg.full+" is published there; nothing was published")
	if err != nil {
		return err
	}
	publisher := ""
	if claims := ingress.Publisher(ctx); claims != nil {
		publisher = claims.Subject
	}
	// Each version commits on its own, in the document's order: when one
	// fails, the ones before it stay published.
	for _, version := range versions.obj.keys {
		v := newVersion{
			repository: repository, pkg: pkg, version: version, manifest: versions.obj.vals[version],
			tags: tagsNaming(root, version), contentHash: contentHash, publisher: publisher, who: upstream.CallerOf(r),
		}
		if err := h.publishOne(ctx, v, attachments, java); err != nil {
			return err
		}
	}
	var ok bytes.Buffer
	ok.WriteString(`{"ok":true,"id":`)
	writeString(&ok, pkg.full)
	ok.WriteByte('}')
	sendJSON(w, http.StatusCreated, ok.Bytes())
	return nil
}

// tagsNaming are the dist-tags a publish moves onto version: the tags of the
// document that name it, or "latest" when none does.
func tagsNaming(root node, version string) []string {
	var tags []string
	if declared, ok := root.member("dist-tags"); ok && declared.kind == kObject {
		for _, tag := range declared.obj.keys {
			if named, ok := declared.text(tag); ok && named == version {
				tags = append(tags, tag)
			}
		}
	}
	if len(tags) == 0 {
		tags = []string{"latest"}
	}
	return tags
}

type newVersion struct {
	repository  string
	pkg         packageName
	version     string
	manifest    node
	tags        []string
	contentHash string
	publisher   string
	who         upstream.Caller
}

// publishOne checks and stores one version of a publish document.
func (h *registry) publishOne(ctx context.Context, v newVersion, attachments node, java *javaPackage) error {
	name := v.pkg.full + "@" + v.version
	if v.manifest.kind != kObject {
		return refuse(http.StatusBadRequest, "the manifest for "+v.version+" is not a JSON object")
	}
	a, err := attachmentOf(attachments, v.pkg, v.version)
	if err != nil {
		return err
	}
	a.uses--
	switch {
	case a.notBase64:
		return refuse(http.StatusBadRequest, "the attachment for version "+v.version+" is not base64")
	case a.err != nil || a.temp == nil:
		return a.err
	}
	// The hashes are computed from the bytes and must equal what the client
	// claims, when it claims any.
	shasum, integrity := a.temp.Sum(blobfs.SHA1), integrityOf(a.temp)
	dist, _ := v.manifest.member("dist")
	for _, claim := range []struct{ what, computed string }{{"shasum", shasum}, {"integrity", integrity}} {
		if claimed, ok := dist.text(claim.what); ok && !blank(claimed) && claimed != claim.computed {
			return refuse(http.StatusBadRequest, "the tarball of "+name+" does not match its claimed "+claim.what+
				" (claimed "+claimed+", computed "+claim.computed+")")
		}
	}
	path, err := tarballPath(v.repository, v.pkg, v.version)
	if err != nil {
		// The Java service takes any version text; a file name cannot.
		return refuse(http.StatusBadRequest, "cannot publish "+name+": the version cannot be part of the tarball's file name "+
			strconv.Quote(v.pkg.tarballFile(v.version)))
	}
	temp := a.temp
	if a.uses > 0 {
		// Another version takes the same attachment: publish a copy.
		if temp, err = h.copyOf(ctx, a.temp); err != nil {
			return err
		}
	}
	sha256 := temp.SHA256()
	immutable := refuse(http.StatusForbidden, "cannot publish over the existing "+name+
		" — published versions are immutable; bump the version")
	key := store.NpmGetTombstoneParams{Repository: v.repository, PackageName: v.pkg.full, Version: v.version}

	// The stored_file row, the version row and the tags are one
	// transaction. The first writer of the path wins; a refusal
	// inside (the tombstone, the latest rule) undoes the whole version.
	outcome, _, err := h.d.Files.Publish(ctx, temp, files.New{
		Path: path, Repository: v.repository, ContentType: tarballType, PublishedBy: v.publisher,
	}, func(q *store.Queries) error {
		if err := q.NpmLockPackage(ctx, store.NpmLockPackageParams{Repository: v.repository, PackageName: v.pkg.full}); err != nil {
			return err
		}
		stone, err := q.NpmGetTombstone(ctx, key)
		switch {
		case err == nil:
			// Deleted here before. The same bytes restore it; no others may.
			if stone.TarballSha256 == nil || *stone.TarballSha256 != sha256 {
				return refuse(http.StatusForbidden, tombstoneMessage(name, stone))
			}
			if err := q.NpmDeleteTombstone(ctx, store.NpmDeleteTombstoneParams(key)); err != nil {
				return err
			}
		case !isNoRows(err):
			return err
		default:
			if _, held := java.version(v.version); held {
				return immutable // it lives in the Java store
			}
		}
		inserted, err := q.NpmInsertVersion(ctx, store.NpmInsertVersionParams{
			Repository: v.repository, PackageName: v.pkg.full, Version: v.version, TarballPath: path,
			Integrity: integrity, Shasum: shasum, ManifestJson: v.manifest.compact(),
		})
		if err != nil {
			return err
		}
		if inserted == 0 {
			return immutable
		}
		for _, tag := range v.tags {
			if err := moveTag(ctx, q, v.repository, v.pkg.full, tag, v.version, java); err != nil {
				return err
			}
		}
		return nil
	})
	switch {
	case err != nil:
		return err
	case outcome != files.Created:
		// The tarball's path is taken: the version is published. The same
		// bytes again are refused too, as in the Java service.
		return immutable
	}
	if v.contentHash == "" {
		return nil
	}
	// The first content hash of a version wins. Another value is a 409, and
	// as in the Java service the version stays published.
	err = contenthash.Record(ctx, h.d, v.who, contenthash.Entry{
		Repository: v.repository, Ecosystem: contenthash.NPM, Name: v.pkg.full, Version: v.version, Value: v.contentHash,
	})
	var conflict *contenthash.ConflictError
	switch {
	case errors.As(err, &conflict):
		return refuse(http.StatusConflict, conflict.Error())
	case err != nil:
		return javaError(err, name+" is published, its content hash is not recorded")
	}
	return nil
}

func tombstoneMessage(name string, stone store.NpmGetTombstoneRow) string {
	why := "; a name may be restored with the bytes it had and with no others, and these are different bytes. Bump the version"
	if stone.TarballSha256 == nil {
		why = "; the bytes it held were not recorded, so nothing can be shown to be a restore of them. Bump the version"
	}
	return "cannot publish " + name + " — that version was published here and later removed by garbage collection on " +
		httpkit.Instant(stone.CollectedAt.Time) + why
}

// copyOf stages a second temp file with the bytes of t.
func (h *registry) copyOf(ctx context.Context, t *blobfs.Temp) (*blobfs.Temp, error) {
	f, err := t.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return h.d.Volume.Stage(ctx, f, h.tarballOptions())
}
