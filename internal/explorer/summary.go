package explorer

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// summaryJSON is the Java StoreSummary: fourteen numbers, always all there.
// The four figures of the pull-through caches are always 0: this service has
// no cache type (qits-mirror reports its own).
type summaryJSON struct {
	// OciPerImageSumBytes adds the size of every image: a layer that two
	// images share counts twice.
	OciPerImageSumBytes int64 `json:"ociPerImageSumBytes"`
	// OciUnionBytes is every blob an OCI manifest reaches, counted once.
	OciUnionBytes  int64 `json:"ociUnionBytes"`
	OciMirrorBytes int64 `json:"ociMirrorBytes"`
	// OrphanBytes is always 0 here (package comment).
	OrphanBytes            int64 `json:"orphanBytes"`
	NpmPublishedBytes      int64 `json:"npmPublishedBytes"`
	NpmProxyTarballBytes   int64 `json:"npmProxyTarballBytes"`
	NpmProxyPackumentBytes int64 `json:"npmProxyPackumentBytes"`
	MavenPublishedBytes    int64 `json:"mavenPublishedBytes"`
	MavenProxyBytes        int64 `json:"mavenProxyBytes"`
	DaemonBinaryBytes      int64 `json:"daemonBinaryBytes"`
	DocsBytes              int64 `json:"docsBytes"`
	SbomBytes              int64 `json:"sbomBytes"`
	GoModuleBytes          int64 `json:"goModuleBytes"`
	// DiskTotalBytes is every stored file plus OciUnionBytes. The three CI
	// types have no figure of their own and count only here.
	DiskTotalBytes int64 `json:"diskTotalBytes"`
}

// summary is getStoreSummary.
//
// Cost: it reads rows only, never the volume. One read of the repository
// list; per repository the figure of its type as the repository list shows
// it (app.Counter: one or two aggregate queries, each over that repository's
// rows); per OCI repository three more reads of its image rows (oci.Images);
// one sum over stored_file. With the ten seeded repositories that is about
// 20 queries. No figure is cached: two processes serve one store.
func (h *handlers) summary(w http.ResponseWriter, r *http.Request) {
	out, err := h.localSummary(r)
	if err == nil && h.d.Upstream.Enabled() { // upstream
		out, err = h.unionSummary(w, r, out)
	}
	h.finish(w, "summing the store", out, err)
}

func (h *handlers) localSummary(r *http.Request) (summaryJSON, error) {
	ctx := r.Context()
	var out summaryJSON
	field := map[string]*int64{
		repositories.OCIImages.Key:      &out.OciUnionBytes,
		repositories.NPMPackages.Key:    &out.NpmPublishedBytes,
		repositories.MavenPackages.Key:  &out.MavenPublishedBytes,
		repositories.DaemonBinaries.Key: &out.DaemonBinaryBytes,
		repositories.Docs.Key:           &out.DocsBytes,
		repositories.SBOMs.Key:          &out.SbomBytes,
		repositories.GoModules.Key:      &out.GoModuleBytes,
	}
	q := h.d.Queries()
	rows, err := q.ListRepositories(ctx)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		sum, count := field[row.Type], h.d.CounterOf(row.Type)
		if sum == nil || count == nil {
			continue // a CI type, or a family that is not served
		}
		_, bytes, err := count(ctx, row.Name)
		if err != nil {
			return out, err
		}
		*sum += bytes
		if row.Type != repositories.OCIImages.Key {
			continue
		}
		g, err := oci.For(h.d)
		if err != nil {
			return out, err
		}
		images, err := g.Images(ctx, row.Name)
		if err != nil {
			return out, err
		}
		for _, i := range images {
			out.OciPerImageSumBytes += i.SizeBytes
		}
	}
	files, err := q.ExplorerStoredBytes(ctx)
	out.DiskTotalBytes = files + out.OciUnionBytes
	return out, err
}
