package mirror

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/huggingface"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

type sweepPinsReport struct {
	Supplied bool `json:"supplied"`
	Images   int  `json:"images"`
}

type sweepTypeLine struct {
	Type       string   `json:"type"`
	Window     *string  `json:"window"`
	Condemned  int      `json:"condemned"`
	Superseded int      `json:"superseded"`
	Unpinned   int      `json:"unpinned"`
	Deleted    int      `json:"deleted"`
	Kept       int      `json:"kept"`
	Pinned     int      `json:"pinned"`
	Withheld   int      `json:"withheld"`
	Errors     []string `json:"errors"`
	Failure    *string  `json:"failure"`
	Note       *string  `json:"note"`
}

type sweepBlobsReport struct {
	Reclaimable      int   `json:"reclaimable"`
	ReclaimableBytes int64 `json:"reclaimableBytes"`
	Unlinked         int   `json:"unlinked"`
	ReclaimedBytes   int64 `json:"reclaimedBytes"`
	Withheld         int   `json:"withheld"`
	WithheldBytes    int64 `json:"withheldBytes"`
	StillReferenced  int   `json:"stillReferenced"`
	AlreadyGone      int   `json:"alreadyGone"`
}

type mirrorSweepReport struct {
	StartedAt time.Time        `json:"startedAt"`
	DryRun    bool             `json:"dryRun"`
	Pins      sweepPinsReport  `json:"pins"`
	Types     []sweepTypeLine  `json:"types"`
	Blobs     sweepBlobsReport `json:"blobs"`
	Summary   string           `json:"summary"`
}

const sweepBusyMsg = "another sweep is running now; only one runs at a time"

func (h *handler) sweepGC(w http.ResponseWriter, r *http.Request) error {
	raw, err := readLimitedBody(r.Body, 4<<20)
	if err != nil {
		return &apiError{http.StatusBadRequest, err.Error()}
	}
	req, err := ParseSweepRequest(raw)
	if err != nil {
		return &apiError{http.StatusBadRequest,
			"the sweep body is {\"pins\":{\"images\":[{\"name\":…,\"version\":…},…]},\"dryRun\":…} or absent: " + err.Error()}
	}
	if !h.d.Config.Mirror.EvictionEnabled {
		return &apiError{http.StatusServiceUnavailable, "cache eviction is disabled; nothing swept"}
	}

	if !h.sweepMu.TryLock() {
		return &apiError{http.StatusConflict, sweepBusyMsg}
	}
	defer h.sweepMu.Unlock()

	ctx := r.Context()
	if pool, ok := h.d.DB.(app.Acquirer); ok {
		release, got, err := app.Lock(ctx, pool, engine.SweepLock)
		if err != nil {
			return err
		}
		if !got {
			return &apiError{http.StatusConflict, sweepBusyMsg}
		}
		defer release()
	}

	report, err := h.runSweep(ctx, req)
	if err != nil {
		return err
	}
	httpkit.JSON(w, http.StatusOK, report)
	return nil
}

func (h *handler) runSweep(ctx context.Context, req SweepRequest) (mirrorSweepReport, error) {
	now := h.d.Clock().UTC()
	dryRun := req.DryRun || h.d.Config.Mirror.EvictionDryRun
	grace := h.d.Config.Mirror.EvictionGracePeriod

	repos, err := h.d.Queries().MirrorListRepositories(ctx)
	if err != nil {
		return mirrorSweepReport{}, err
	}
	byType := map[string][]string{}
	for _, r := range repos {
		byType[r.Type] = append(byType[r.Type], r.Name)
	}

	blobs := sweepBlobsReport{}
	goLine := h.sweepGoProxy(ctx, now, grace, dryRun, byType[repositories.GoProxy.Key], &blobs)
	mavenLine := h.sweepMavenProxy(ctx, now, grace, dryRun, byType[repositories.MavenProxy.Key], &blobs)
	npmLine := h.sweepNpmProxy(ctx, now, grace, dryRun, byType[repositories.NPMProxy.Key], &blobs)
	ociLine := h.sweepOciMirror(ctx, now, grace, dryRun, req.Pins, byType[repositories.OCIMirror.Key], &blobs)
	pypiLine := h.sweepPyPIProxy(ctx, now, grace, dryRun, byType[repositories.PyPIProxy.Key], &blobs)
	hfLine := h.sweepHuggingFaceProxy(ctx, now, grace, dryRun, byType[repositories.HuggingFaceProxy.Key], &blobs)

	types := []sweepTypeLine{goLine, mavenLine, npmLine, ociLine, pypiLine, hfLine}
	summary := formatSweepSummary(dryRun, req.Pins, types, blobs)
	if h.d.Log != nil {
		h.d.Log.Info(summary)
	}
	return mirrorSweepReport{
		StartedAt: now,
		DryRun:    dryRun,
		Pins:      sweepPinsReport{Supplied: req.Pins.Supplied, Images: len(req.Pins.Images)},
		Types:     types,
		Blobs:     blobs,
		Summary:   summary,
	}, nil
}

func (h *handler) windowFor(wire string, fallbackDays int) time.Duration {
	if d, ok := h.d.Config.Mirror.EvictionWindows[wire]; ok && d > 0 {
		return d
	}
	return time.Duration(fallbackDays) * 24 * time.Hour
}

func strPtr(s string) *string { return &s }

func (h *handler) sweepNpmProxy(ctx context.Context, now time.Time, grace time.Duration, dryRun bool, repos []string, blobs *sweepBlobsReport) sweepTypeLine {
	win := h.windowFor(repositories.NPMProxy.Wire(), 30)
	cutoff := now.Add(-win)
	line := sweepTypeLine{
		Type:   repositories.NPMProxy.Wire(),
		Window: strPtr(isoDuration(win)),
		Errors: []string{},
	}
	for _, repo := range repos {
		vers, err := npm.RepositoryVersions(ctx, h.d.DB, repo)
		if err != nil {
			line.Failure = strPtr(err.Error())
			return line
		}
		aliveByPkg := map[string]int{}
		for _, v := range vers {
			last := v.StoredAt
			if v.AccessedAt != nil && v.AccessedAt.After(last) {
				last = *v.AccessedAt
			}
			if !last.Before(cutoff) {
				line.Kept++
				aliveByPkg[v.Package]++
				continue
			}
			if grace > 0 && now.Sub(v.StoredAt) < grace {
				line.Withheld++
				aliveByPkg[v.Package]++
				blobs.Withheld++
				blobs.WithheldBytes += v.SizeBytes
				continue
			}
			line.Condemned++
			blobs.Reclaimable++
			blobs.ReclaimableBytes += v.SizeBytes
			if !dryRun {
				if err := npm.DeleteProxyVersion(ctx, h.d, repo, v.Package, v.Version); err != nil {
					line.Errors = append(line.Errors, fmt.Sprintf("%s@%s: %v", v.Package, v.Version, err))
					aliveByPkg[v.Package]++
					continue
				}
				line.Deleted++
				blobs.Unlinked++
				blobs.ReclaimedBytes += v.SizeBytes
			}
		}
		if !dryRun {
			packs, err := h.d.Queries().MirrorListNpmPackuments(ctx, repo)
			if err == nil {
				for _, p := range packs {
					if aliveByPkg[p.PackageName] == 0 && p.FetchedAt.Time.Before(cutoff) {
						_, _ = h.d.Queries().MirrorDeleteNpmPackument(ctx, store.MirrorDeleteNpmPackumentParams{
							Repository: repo, PackageName: p.PackageName,
						})
					}
				}
			}
		}
	}
	return line
}

func (h *handler) sweepMavenProxy(ctx context.Context, now time.Time, grace time.Duration, dryRun bool, repos []string, blobs *sweepBlobsReport) sweepTypeLine {
	win := h.windowFor(repositories.MavenProxy.Wire(), 90)
	cutoff := now.Add(-win)
	line := sweepTypeLine{
		Type:   repositories.MavenProxy.Wire(),
		Window: strPtr(isoDuration(win)),
		Errors: []string{},
	}
	for _, repo := range repos {
		files, err := maven.ListFiles(ctx, h.d.DB, repo)
		if err != nil {
			line.Failure = strPtr(err.Error())
			return line
		}
		for _, f := range files {
			last := f.StoredAt
			if f.AccessedAt != nil && f.AccessedAt.After(last) {
				last = *f.AccessedAt
			}
			if !last.Before(cutoff) {
				line.Kept++
				continue
			}
			if grace > 0 && now.Sub(f.StoredAt) < grace {
				line.Withheld++
				blobs.Withheld++
				blobs.WithheldBytes += f.SizeBytes
				continue
			}
			line.Condemned++
			blobs.Reclaimable++
			blobs.ReclaimableBytes += f.SizeBytes
			if !dryRun {
				if err := maven.DeleteFiles(ctx, h.d, repo, []string{f.Path}, nil); err != nil {
					line.Errors = append(line.Errors, fmt.Sprintf("%s: %v", f.Path, err))
					continue
				}
				line.Deleted++
				blobs.Unlinked++
				blobs.ReclaimedBytes += f.SizeBytes
			}
		}
		if !dryRun {
			metas, err := h.d.Queries().MirrorListMavenMetadata(ctx, repo)
			if err == nil {
				for _, m := range metas {
					if m.FetchedAt.Time.Before(cutoff) {
						_, _ = h.d.Queries().MirrorDeleteMavenMetadata(ctx, store.MirrorDeleteMavenMetadataParams{
							Repository: repo, Path: m.Path,
						})
					}
				}
			}
		}
	}
	return line
}

func (h *handler) sweepGoProxy(ctx context.Context, now time.Time, grace time.Duration, dryRun bool, repos []string, blobs *sweepBlobsReport) sweepTypeLine {
	win := h.windowFor(repositories.GoProxy.Wire(), 90)
	cutoff := now.Add(-win)
	line := sweepTypeLine{
		Type:   repositories.GoProxy.Wire(),
		Window: strPtr(isoDuration(win)),
		Errors: []string{},
	}
	for _, repo := range repos {
		vers, err := gomod.ListVersions(ctx, h.d.DB, repo)
		if err != nil {
			line.Failure = strPtr(err.Error())
			return line
		}
		aliveByMod := map[string]int{}
		for _, v := range vers {
			last := v.LastAccessAt()
			if last.IsZero() {
				last = v.StampedAt()
			}
			size := v.SizeBytes()
			if !last.Before(cutoff) {
				line.Kept++
				aliveByMod[v.Module]++
				continue
			}
			if grace > 0 && now.Sub(v.NewestStoredAt()) < grace {
				line.Withheld++
				aliveByMod[v.Module]++
				blobs.Withheld += len(v.Files)
				blobs.WithheldBytes += size
				continue
			}
			line.Condemned++
			blobs.Reclaimable += len(v.Files)
			blobs.ReclaimableBytes += size
			if !dryRun {
				if err := gomod.DeleteVersion(ctx, h.d, repo, v.Module, v.Version); err != nil {
					line.Errors = append(line.Errors, fmt.Sprintf("%s@%s: %v", v.Module, v.Version, err))
					aliveByMod[v.Module]++
					continue
				}
				line.Deleted++
				blobs.Unlinked += len(v.Files)
				blobs.ReclaimedBytes += size
			}
		}
		if !dryRun {
			docs, err := h.d.Queries().MirrorListGoDocuments(ctx, repo)
			if err == nil {
				for _, doc := range docs {
					if aliveByMod[doc.ModulePath] == 0 && doc.FetchedAt.Time.Before(cutoff) {
						_, _ = h.d.Queries().MirrorDeleteGoDocument(ctx, store.MirrorDeleteGoDocumentParams{
							Repository: repo, ModulePath: doc.ModulePath, Name: doc.Name,
						})
					}
				}
			}
		}
	}
	return line
}

func (h *handler) sweepPyPIProxy(ctx context.Context, now time.Time, grace time.Duration, dryRun bool, repos []string, blobs *sweepBlobsReport) sweepTypeLine {
	win := h.windowFor(repositories.PyPIProxy.Wire(), 90)
	cutoff := now.Add(-win)
	line := sweepTypeLine{
		Type:   repositories.PyPIProxy.Wire(),
		Window: strPtr(isoDuration(win)),
		Errors: []string{},
	}
	for _, repo := range repos {
		files, err := h.d.Queries().PypiListStoredFiles(ctx, repo)
		if err != nil {
			line.Failure = strPtr(err.Error())
			return line
		}
		for _, f := range files {
			last := f.StoredAt.Time
			if f.AccessedAt.Valid && f.AccessedAt.Time.After(last) {
				last = f.AccessedAt.Time
			}
			if !last.Before(cutoff) {
				line.Kept++
				continue
			}
			if grace > 0 && now.Sub(f.StoredAt.Time) < grace {
				line.Withheld++
				blobs.Withheld++
				blobs.WithheldBytes += f.SizeBytes
				continue
			}
			line.Condemned++
			blobs.Reclaimable++
			blobs.ReclaimableBytes += f.SizeBytes
			if !dryRun {
				if _, err := h.d.Files.Delete(ctx, f.Path); err != nil {
					line.Errors = append(line.Errors, fmt.Sprintf("%s: %v", f.Path, err))
					continue
				}
				line.Deleted++
				blobs.Unlinked++
				blobs.ReclaimedBytes += f.SizeBytes
			}
		}
		if !dryRun {
			if _, err := h.d.Queries().PypiDeleteOldIndexes(ctx, store.PypiDeleteOldIndexesParams{
				Repository: repo, Cutoff: pgtype.Timestamptz{Time: cutoff, Valid: true},
			}); err != nil {
				line.Errors = append(line.Errors, fmt.Sprintf("the old indexes of %s: %v", repo, err))
			}
		}
	}
	return line
}

func (h *handler) sweepHuggingFaceProxy(ctx context.Context, now time.Time, grace time.Duration, dryRun bool, repos []string, blobs *sweepBlobsReport) sweepTypeLine {
	win := h.windowFor(repositories.HuggingFaceProxy.Wire(), 90)
	cutoff := now.Add(-win)
	line := sweepTypeLine{
		Type:   repositories.HuggingFaceProxy.Wire(),
		Window: strPtr(isoDuration(win)),
		Errors: []string{},
	}
	pins := []string{} // not nil: to the query that is NULL, which no commit matches
	for _, pin := range h.d.Config.Mirror.EvictionHuggingFacePins {
		if err := huggingface.CheckPin(pin); err != nil {
			line.Errors = append(line.Errors, err.Error())
			continue
		}
		pins = append(pins, pin)
	}
	for _, repo := range repos {
		files, err := h.d.Queries().HfListStoredFiles(ctx, store.HfListStoredFilesParams{Repository: repo, Pins: pins})
		if err != nil {
			line.Failure = strPtr(err.Error())
			return line
		}
		for _, f := range files {
			last := f.StoredAt.Time
			if f.AccessedAt.Valid && f.AccessedAt.Time.After(last) {
				last = f.AccessedAt.Time
			}
			if f.Pinned || !last.Before(cutoff) {
				line.Kept++
				if f.Pinned {
					line.Pinned++
				}
				continue
			}
			if grace > 0 && now.Sub(f.StoredAt.Time) < grace {
				line.Withheld++
				blobs.Withheld++
				blobs.WithheldBytes += f.SizeBytes
				continue
			}
			line.Condemned++
			blobs.Reclaimable++
			blobs.ReclaimableBytes += f.SizeBytes
			if !dryRun {
				if _, err := h.d.Files.Delete(ctx, f.Path); err != nil {
					line.Errors = append(line.Errors, fmt.Sprintf("%s: %v", f.Path, err))
					continue
				}
				line.Deleted++
				blobs.Unlinked++
				blobs.ReclaimedBytes += f.SizeBytes
			}
		}
		if !dryRun {
			if _, err := h.d.Queries().HfDeleteOldCommits(ctx, store.HfDeleteOldCommitsParams{
				Repository: repo, Cutoff: pgtype.Timestamptz{Time: cutoff, Valid: true}, Pins: pins,
			}); err != nil {
				line.Errors = append(line.Errors, fmt.Sprintf("the old commits of %s: %v", repo, err))
			}
		}
	}
	return line
}

func (h *handler) sweepOciMirror(ctx context.Context, now time.Time, grace time.Duration, dryRun bool, pins ImagePins, repos []string, blobs *sweepBlobsReport) sweepTypeLine {
	win := h.windowFor(repositories.OCIMirror.Wire(), 30)
	cutoff := now.Add(-win)
	line := sweepTypeLine{
		Type:   repositories.OCIMirror.Wire(),
		Window: strPtr(isoDuration(win)),
		Errors: []string{},
	}
	reg, err := oci.For(h.d)
	if err != nil {
		line.Failure = strPtr(err.Error())
		return line
	}

	repoSet := make(map[string]bool, len(repos))
	hubRepo := ""
	ups, _ := h.d.Queries().MirrorListOciUpstreams(ctx)
	for _, u := range ups {
		if u.Domain == "docker.io" {
			hubRepo = u.Repository
			break
		}
	}
	for _, r := range repos {
		repoSet[r] = true
		if hubRepo == "" && r == "hub" {
			hubRepo = "hub"
		}
	}

	pinnedTags := map[MirrorTagRef]bool{}
	for _, raw := range h.d.Config.Mirror.EvictionOCIConfigPins {
		p, err := ParseConfigPin(raw)
		if err != nil {
			line.Errors = append(line.Errors, err.Error())
			continue
		}
		if ref, ok := ResolveMirrorTag(p, repoSet, hubRepo); ok {
			pinnedTags[ref] = true
		}
	}
	if pins.Supplied {
		for _, p := range pins.Images {
			if ref, ok := ResolveMirrorTag(p, repoSet, hubRepo); ok {
				pinnedTags[ref] = true
			}
		}
	}

	var col oci.Collection
	col.Grace = grace
	col.TagDigests = map[oci.TagRef]string{}
	condemnedBlobs := map[string]int64{}
	survivingBlobs := map[string]int64{}

	for _, repo := range repos {
		imgs, err := reg.Images(ctx, repo)
		if err != nil {
			line.Failure = strPtr(err.Error())
			return line
		}
		for _, img := range imgs {
			tags, err := reg.Tags(ctx, repo, img.Name)
			if err != nil {
				line.Errors = append(line.Errors, fmt.Sprintf("%s/%s tags: %v", repo, img.Name, err))
				continue
			}
			survivingDigests := map[string]bool{}
			for _, t := range tags {
				ref := MirrorTagRef{Repository: repo, Image: img.Name, Tag: t.Tag}
				isPinned := pinnedTags[ref]
				keep := false
				if pins.Supplied {
					keep = isPinned
				} else {
					last := t.UpdatedAt
					if t.AccessedAt != nil && t.AccessedAt.After(last) {
						last = *t.AccessedAt
					}
					keep = isPinned || !last.Before(cutoff)
				}
				if keep {
					line.Kept++
					if isPinned {
						line.Pinned++
					}
					survivingDigests[t.Digest] = true
					continue
				}
				if grace > 0 && now.Sub(t.UpdatedAt) < grace {
					line.Withheld++
					survivingDigests[t.Digest] = true
					continue
				}
				line.Condemned++
				if pins.Supplied {
					line.Unpinned++
				}
				tagRef := oci.TagRef{Repository: repo, Image: img.Name, Tag: t.Tag}
				col.Tags = append(col.Tags, tagRef)
				col.TagDigests[tagRef] = t.Digest
			}

			manifests, err := reg.Manifests(ctx, repo, img.Name)
			if err != nil {
				line.Errors = append(line.Errors, fmt.Sprintf("%s/%s manifests: %v", repo, img.Name, err))
				continue
			}
			for _, m := range manifests {
				recordBlobs := func(dst map[string]int64) {
					dst[m.Digest] = m.DocumentBytes
					for d, sz := range m.Blobs {
						dst[d] = sz
					}
				}
				if survivingDigests[m.Digest] {
					recordBlobs(survivingBlobs)
					continue
				}
				last := m.PushedAt
				if m.AccessedAt != nil && m.AccessedAt.After(last) {
					last = *m.AccessedAt
				}
				if !pins.Supplied && !last.Before(cutoff) {
					recordBlobs(survivingBlobs)
					continue
				}
				if grace > 0 && now.Sub(m.PushedAt) < grace {
					recordBlobs(survivingBlobs)
					continue
				}
				line.Superseded++
				col.Manifests = append(col.Manifests, oci.ManifestRef{
					Repository: repo, Image: img.Name, Digest: m.Digest,
				})
				recordBlobs(condemnedBlobs)
			}
		}
	}

	for d, sz := range condemnedBlobs {
		if _, ok := survivingBlobs[d]; !ok {
			blobs.Reclaimable++
			blobs.ReclaimableBytes += sz
		}
	}

	if !dryRun && (len(col.Tags) > 0 || len(col.Manifests) > 0) {
		res, err := reg.Collect(ctx, col)
		if err != nil {
			line.Errors = append(line.Errors, fmt.Sprintf("oci collect: %v", err))
			return line
		}
		for _, t := range res.Tags {
			_, _ = h.d.Queries().MirrorDeleteOciTagCheck(ctx, store.MirrorDeleteOciTagCheckParams{
				Repository: t.Repository, ImageName: t.Image, Tag: t.Tag,
			})
		}
		line.Deleted = len(res.Tags)
		blobs.Unlinked += len(res.Blobs)
		blobs.ReclaimedBytes += res.BlobBytes
	}
	return line
}

func formatSweepSummary(dryRun bool, pins ImagePins, types []sweepTypeLine, blobs sweepBlobsReport) string {
	mode := "applied"
	if dryRun {
		mode = "dry-run"
	}
	parts := make([]string, 0, len(types))
	for _, t := range types {
		parts = append(parts, fmt.Sprintf("%s condemned=%d deleted=%d kept=%d withheld=%d",
			t.Type, t.Condemned, t.Deleted, t.Kept, t.Withheld))
	}
	return fmt.Sprintf("mirror gc sweep (%s, pins=%v/%d): %s; blobs unlinked=%d reclaimed=%d",
		mode, pins.Supplied, len(pins.Images), strings.Join(parts, ", "), blobs.Unlinked, blobs.ReclaimedBytes)
}
