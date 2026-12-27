package oci

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// PublicPrefix is the third prefix this service claims on qits-public, the
// platform's public host https://public.qits.<domain>/, as
// .config/qits/public.yml declares it (qits-2749). main claims it with
// qits-integrations-golib publicclaim, beside the APK and CLI prefixes, also
// at the public ingress (.config/qits/endpoints.yml, qits-5347).
const PublicPrefix = "/artifacts/public/companion"

// PublicRepository and PublicImage name the one image that is public: the
// network-access service image, which a workstation runs with its companion
// entrypoint. A fresh workstation joining with `qits onboarding` has no
// tunnel and no session, so it loads the companion from here (owner,
// 2026-12-20). The name is a constant, not a setting: no other image, and no
// explicit version, is reachable here.
const (
	PublicRepository = "qits"
	PublicImage      = "qits-network-access-goservice"
)

const (
	publicLatest     = PublicPrefix + "/latest"
	publicLatestJSON = publicLatest + ".json"
	// publicCache: "latest" moves with every release, so a cache asks again.
	publicCache = "no-cache"
	// publicPlatform is the one platform a workstation loads.
	publicOS, publicArch = "linux", "amd64"
	// maxManifestRead bounds a manifest document read from the store (the
	// registry's own cap on a manifest PUT).
	maxManifestRead = 4 << 20
)

// releaseTag is a release coordinate, <year>.<month><day>.<time>: the tags
// the platform's releases push. Every other tag (latest, a commit) is not a
// release and never public.
var releaseTag = regexp.MustCompile(`^\d{4}\.\d{1,4}\.\d+$`)

// PublicImageName is the image's name as a workstation pulls it:
// registry.qits.<domain>/qits/qits-network-access-goservice.
func PublicImageName(domain string) string {
	return "registry.qits." + domain + "/" + PublicRepository + "/" + PublicImage
}

// PublicURL is the absolute public address of the image archive:
// https://<host>/artifacts/public/companion/latest.
// host is the request's: an installed client refuses a download whose url has
// another host or port than its request. publicclaim sets it from a closed
// list, so a caller cannot choose it.
func PublicURL(host string) string {
	return "https://" + host + publicLatest
}

// companionLatest is the answer of latest.json.
type companionLatest struct {
	Name      string `json:"name"`
	Image     string `json:"image"`
	Version   string `json:"version"`
	Reference string `json:"reference"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"sizeBytes"`
	URL       string `json:"url"`
}

// Public answers the public routes, anonymously. publicclaim strips every
// credential before a request reaches it, so it serves only these two routes,
// never the registry:
//
//	GET, HEAD PublicPrefix/latest        the newest release as an image archive
//	GET, HEAD PublicPrefix/latest.json   what that archive is
//
// The newest release is the highest release tag of qits/PublicImage by the
// release order (<year>.<month><day>.<time>, by number). The archive is what
// `docker load` reads: a tar that is a docker-archive (manifest.json with
// RepoTags) and an OCI image layout at once, of the linux/amd64 image when the
// tag names an index. It is built the same way every time, so its sha256 and
// size in latest.json match the bytes /latest sends. Everything else under the
// prefix, and every other method, is 404.
//
// Every answer carries Access-Control-Allow-Origin: *, as the APK prefix
// does. Nothing here is credentialed.
func Public(d *app.Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		path := r.URL.EscapedPath()
		if (path != publicLatest && path != publicLatestJSON) || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		g, err := For(d)
		if err != nil {
			d.Fail(w, r, "opening the image store", err)
			return
		}
		a, err := g.companionArchive(r.Context(), d.Config.Domain)
		var missing notPublic
		switch {
		case errors.As(err, &missing):
			httpkit.Text(w, http.StatusNotFound, string(missing))
			return
		case err != nil:
			d.Fail(w, r, "reading the newest "+PublicImage+" release", err)
			return
		}
		if path == publicLatestJSON {
			sum, err := a.sum(g)
			if err != nil {
				d.Fail(w, r, "summing the archive of "+a.reference, err)
				return
			}
			w.Header().Set("Cache-Control", publicCache)
			httpkit.JSON(w, http.StatusOK, companionLatest{
				Name: PublicImage, Image: PublicImageName(d.Config.Domain), Version: a.version, Reference: a.reference,
				SHA256: sum, SizeBytes: a.size, URL: PublicURL(r.Host),
			})
			return
		}
		h := w.Header()
		h.Set("Content-Type", "application/x-tar")
		h.Set("Content-Length", strconv.FormatInt(a.size, 10))
		h.Set("Content-Disposition", `attachment; filename="`+PublicImage+`-`+a.version+`.tar"`)
		h.Set("Cache-Control", publicCache)
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		fw := newFileWriter(w, g.stall)
		fw.WriteHeader(http.StatusOK)
		if err := a.write(fw, g, false); err != nil {
			// The status is out: the client sees a short body.
			d.Log.Warn("oci: the public image archive broke off", "reference", a.reference, "error", err)
		}
	})
}

// notPublic is a 404 with its reason: nothing to serve.
type notPublic string

func (n notPublic) Error() string { return string(n) }

// archive is the image archive of one release: its entries in order, and
// its exact size.
type archive struct {
	version, reference string
	// manifest is the digest of the image manifest the archive holds (the
	// linux/amd64 child when the tag names an index).
	manifest digest.Digest
	entries  []archiveEntry
	size     int64
}

// archiveEntry is a directory, a blob of the store, or a document built here.
type archiveEntry struct {
	name string
	dir  bool
	blob digest.Digest // a blob's bytes, streamed from the store
	data []byte        // a document's bytes
	size int64
}

// archiveTime is every entry's modification time: fixed, so two builds of
// one release are the same bytes.
var archiveTime = time.Unix(0, 0).UTC()

// companionArchive plans the archive of the newest release.
func (g *Registry) companionArchive(ctx context.Context, domain string) (*archive, error) {
	tags, err := g.queries().OciListTags(ctx, store.OciListTagsParams{Repository: PublicRepository, Image: PublicImage})
	if err != nil {
		return nil, err
	}
	newest, ok := newestRelease(tags)
	if !ok {
		return nil, notPublic("no " + PublicImage + " release is stored")
	}
	top, err := digest.Parse(newest.Digest)
	if err != nil {
		return nil, err
	}
	raw, err := g.readDocument(top)
	if err != nil {
		return nil, err
	}
	manifestDigest, manifestRaw, err := g.platformManifest(top, raw)
	if err != nil {
		return nil, err
	}
	var doc struct {
		MediaType string       `json:"mediaType"`
		Config    descriptor   `json:"config"`
		Layers    []descriptor `json:"layers"`
	}
	if err := json.Unmarshal(manifestRaw, &doc); err != nil {
		return nil, fmt.Errorf("oci: the manifest %s is not JSON: %w", manifestDigest, err)
	}
	mediaType := doc.MediaType
	if mediaType == "" {
		mediaType = typeOCIManifest
	}
	if mediaType != typeOCIManifest && mediaType != typeDockerManifest {
		return nil, fmt.Errorf("oci: %s is a %s, not an image manifest", manifestDigest, mediaType)
	}
	reference := PublicImageName(domain) + ":" + newest.Tag
	a := &archive{version: newest.Tag, reference: reference, manifest: manifestDigest}
	blobDir := "blobs/sha256/"
	a.add(archiveEntry{name: "blobs/", dir: true})
	a.add(archiveEntry{name: blobDir, dir: true})
	written := map[digest.Digest]bool{}
	addBlob := func(d descriptor) (string, error) {
		dgst, err := digest.Parse(d.Digest)
		if err != nil || dgst.Algorithm() != digest.SHA256 {
			return "", fmt.Errorf("oci: %q is not a sha256 digest", d.Digest)
		}
		name := blobDir + dgst.Encoded()
		if written[dgst] {
			return name, nil
		}
		st, err := os.Stat(g.blobFile(dgst))
		if err != nil {
			return "", fmt.Errorf("oci: the blob %s of %s: %w", dgst, reference, err)
		}
		if st.Size() != d.Size {
			return "", fmt.Errorf("oci: the blob %s has %d bytes, its manifest says %d", dgst, st.Size(), d.Size)
		}
		written[dgst] = true
		a.add(archiveEntry{name: name, blob: dgst, size: d.Size})
		return name, nil
	}
	configName, err := addBlob(doc.Config)
	if err != nil {
		return nil, err
	}
	layerNames := make([]string, 0, len(doc.Layers))
	for _, l := range doc.Layers {
		if foreignLayers[l.MediaType] {
			return nil, fmt.Errorf("oci: %s names a foreign layer %s", manifestDigest, l.Digest)
		}
		name, err := addBlob(l)
		if err != nil {
			return nil, err
		}
		layerNames = append(layerNames, name)
	}
	a.add(archiveEntry{name: blobDir + manifestDigest.Encoded(), data: manifestRaw})
	// index.json and oci-layout make the tar an OCI image layout; manifest.json
	// makes it a docker-archive, which every docker load reads.
	index, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     typeOCIIndex,
		"manifests": []map[string]any{{
			"mediaType": mediaType, "digest": manifestDigest.String(), "size": len(manifestRaw),
			"annotations": map[string]string{
				"io.containerd.image.name":          reference,
				"org.opencontainers.image.ref.name": newest.Tag,
			},
		}},
	})
	if err != nil {
		return nil, err
	}
	dockerManifest, err := json.Marshal([]map[string]any{{
		"Config": configName, "RepoTags": []string{reference}, "Layers": layerNames,
	}})
	if err != nil {
		return nil, err
	}
	a.add(archiveEntry{name: "index.json", data: index})
	a.add(archiveEntry{name: "manifest.json", data: dockerManifest})
	a.add(archiveEntry{name: "oci-layout", data: []byte(`{"imageLayoutVersion":"1.0.0"}`)})
	a.size += 2 * tarBlock // the end of the archive
	return a, nil
}

// descriptor is a content descriptor of a manifest document.
type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform,omitempty"`
}

const tarBlock = 512

// add appends an entry and counts its bytes as archive/tar writes them in the
// ustar format: a header block, the data padded to whole blocks.
func (a *archive) add(e archiveEntry) {
	if e.data != nil {
		e.size = int64(len(e.data))
	}
	a.entries = append(a.entries, e)
	a.size += tarBlock + (e.size+tarBlock-1)/tarBlock*tarBlock
}

// newestRelease is the highest release tag.
func newestRelease(tags []store.OciTag) (store.OciTag, bool) {
	var newest store.OciTag
	found := false
	for _, t := range tags {
		if !releaseTag.MatchString(t.Tag) {
			continue
		}
		if !found || compareRelease(t.Tag, newest.Tag) > 0 {
			newest, found = t, true
		}
	}
	return newest, found
}

// compareRelease compares two release tags by their three numbers, as the
// GC's release order does (ocigc compareCalver; that package imports this one).
func compareRelease(left, right string) int {
	lp, rp := strings.Split(left, "."), strings.Split(right, ".")
	for i := range lp {
		l, r := strings.TrimLeft(lp[i], "0"), strings.TrimLeft(rp[i], "0")
		if len(l) != len(r) {
			return len(l) - len(r)
		}
		if c := strings.Compare(l, r); c != 0 {
			return c
		}
	}
	return 0
}

// readDocument reads a manifest document from the store and checks its digest.
func (g *Registry) readDocument(dgst digest.Digest) ([]byte, error) {
	f, err := os.Open(g.blobFile(dgst))
	if err != nil {
		return nil, fmt.Errorf("oci: the manifest %s: %w", dgst, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxManifestRead+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxManifestRead {
		return nil, fmt.Errorf("oci: the manifest %s is larger than %d bytes", dgst, maxManifestRead)
	}
	if digest.FromBytes(raw) != dgst {
		return nil, fmt.Errorf("oci: the manifest %s does not match its digest", dgst)
	}
	return raw, nil
}

// platformManifest returns the image manifest of linux/amd64: the document
// itself when it is one, else that child of the index.
func (g *Registry) platformManifest(dgst digest.Digest, raw []byte) (digest.Digest, []byte, error) {
	var doc struct {
		MediaType string       `json:"mediaType"`
		Manifests []descriptor `json:"manifests"`
		Layers    []descriptor `json:"layers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", nil, fmt.Errorf("oci: the manifest %s is not JSON: %w", dgst, err)
	}
	index := doc.MediaType == typeOCIIndex || doc.MediaType == typeDockerList ||
		(doc.MediaType == "" && doc.Manifests != nil && doc.Layers == nil)
	if !index {
		return dgst, raw, nil
	}
	for _, m := range doc.Manifests {
		if m.Platform == nil || m.Platform.OS != publicOS || m.Platform.Architecture != publicArch {
			continue
		}
		child, err := digest.Parse(m.Digest)
		if err != nil {
			return "", nil, err
		}
		childRaw, err := g.readDocument(child)
		return child, childRaw, err
	}
	return "", nil, notPublic("the newest " + PublicImage + " release has no " + publicOS + "/" + publicArch + " image")
}

// write writes the archive. With verify, it checks each blob against its
// digest on the way (the sum pass); the stream to a client does not.
func (a *archive) write(w io.Writer, g *Registry, verify bool) error {
	tw := tar.NewWriter(w)
	for _, e := range a.entries {
		h := &tar.Header{Name: e.name, ModTime: archiveTime, Format: tar.FormatUSTAR}
		if e.dir {
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		} else {
			h.Typeflag, h.Mode, h.Size = tar.TypeReg, 0o644, e.size
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		switch {
		case e.data != nil:
			if _, err := tw.Write(e.data); err != nil {
				return err
			}
		case e.blob != "":
			if err := copyBlob(tw, g.blobFile(e.blob), e.blob, e.size, verify); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

func copyBlob(w io.Writer, file string, dgst digest.Digest, size int64, verify bool) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	if !verify {
		_, err = io.CopyN(w, f, size)
		return err
	}
	v := dgst.Verifier()
	if _, err := io.CopyN(io.MultiWriter(w, v), f, size); err != nil {
		return err
	}
	if !v.Verified() {
		return fmt.Errorf("oci: the blob %s does not match its digest", dgst)
	}
	return nil
}

// archiveSums holds the sha256 of each archive built, by its manifest digest
// and reference. An archive's bytes follow from those two (the blobs are
// content-addressed), so an entry never goes stale; only the newest release is
// asked for, so a few entries are plenty.
var archiveSums = struct {
	sync.Mutex
	m map[string]*archiveSum
}{m: map[string]*archiveSum{}}

const maxArchiveSums = 8

type archiveSum struct {
	once sync.Once
	sha  string
	err  error
}

// sum is the sha256 of the archive: one pass over its bytes, once per
// release and process. Two requests at once share the pass.
func (a *archive) sum(g *Registry) (string, error) {
	key := a.manifest.String() + " " + a.reference
	archiveSums.Lock()
	s, ok := archiveSums.m[key]
	if !ok {
		if len(archiveSums.m) >= maxArchiveSums {
			archiveSums.m = map[string]*archiveSum{}
		}
		s = &archiveSum{}
		archiveSums.m[key] = s
	}
	archiveSums.Unlock()
	s.once.Do(func() {
		h := sha256.New()
		counted := &countingWriter{w: h}
		if err := a.write(counted, g, true); err != nil {
			s.err = err
			return
		}
		if counted.n != a.size {
			s.err = fmt.Errorf("oci: the archive of %s has %d bytes, its plan says %d", a.reference, counted.n, a.size)
			return
		}
		s.sha = hex.EncodeToString(h.Sum(nil))
	})
	if s.err != nil {
		// Do not keep a failure: the next request tries again.
		archiveSums.Lock()
		if archiveSums.m[key] == s {
			delete(archiveSums.m, key)
		}
		archiveSums.Unlock()
	}
	return s.sha, s.err
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}
