package explorer

import (
	"context"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// summaryJSON is the Java StoreSummary: fourteen numbers, always all there.
// The four figures of the pull-through caches are always 0: this service has
// no cache type (qits-mirror reports its own).
type summaryJSON = apigen.StoreSummary

// GetStoreSummary is the figures of the store.
//
// Cost: it reads rows only, never the volume. One read of the repository
// list; per repository the figure of its type as the repository list shows
// it (app.Counter: one or two aggregate queries, each over that repository's
// rows); per OCI repository three more reads of its image rows (oci.Images);
// one sum over stored_file. With the ten seeded repositories that is about
// 20 queries. No figure is cached: two processes serve one store.
func (h *handlers) GetStoreSummary(ctx context.Context, _ apigen.GetStoreSummaryCall) (none apigen.GetStoreSummaryAnswer, _ error) {
	out, err := h.localSummary(ctx)
	if err != nil {
		return none, &app.Failure{What: "summing the store", Err: err}
	}
	return apigen.GetStoreSummary200(out), nil
}

func (h *handlers) localSummary(ctx context.Context) (summaryJSON, error) {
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
