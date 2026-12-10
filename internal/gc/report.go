package gc

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// The reports of the GC API (java-surface.md, Part 16 section 1). The field
// order is the wire order; a null in the Java answer is a null here. The
// golden masters and the orchestrator's pact hold these shapes.
//
// What "blob" means here: one file of a plain family, or one blob of the OCI
// store. Its id is the sha256 of its bytes. Two files with the same bytes
// are two blobs with one id (the Java store kept such bytes once).

// planReport is the answer of GET and POST /gc/plan (GcPlanReport).
type planReport struct {
	Summary       planSummary         `json:"summary"`
	GeneratedAt   string              `json:"generatedAt"`
	DryRun        bool                `json:"dryRun"`
	GraceWindow   string              `json:"graceWindow"`
	Executable    bool                `json:"executable"`
	PinFailures   []string            `json:"pinFailures"`
	Pins          []pinSource         `json:"pins"`
	Configuration []typeConfiguration `json:"configuration"`
	Types         []typePlan          `json:"types"`
	Repositories  []repositorySummary `json:"repositories"`
	Sweep         sweepPlan           `json:"sweep"`
	Untouchable   untouchablePool     `json:"untouchable"`
	// Warnings are the broken items the plan worked around (not in the
	// Java report; absent when there are none).
	Warnings []engine.Warning `json:"warnings,omitempty"`
}

// planSummary is GcPlanSummary.
type planSummary struct {
	Executable            bool     `json:"executable"`
	Headline              string   `json:"headline"`
	IdentitiesCondemned   int      `json:"identitiesCondemned"`
	BlobsSweepable        int      `json:"blobsSweepable"`
	ReclaimableBytes      int64    `json:"reclaimableBytes"`
	Reclaimable           string   `json:"reclaimable"`
	WithheldByGraceWindow int      `json:"withheldByGraceWindow"`
	Types                 []string `json:"types"`
}

// pinSource is GcPinSource.
type pinSource struct {
	Source     string   `json:"source"`
	URL        string   `json:"url"`
	Answered   bool     `json:"answered"`
	Outcome    string   `json:"outcome"`
	ReadAt     string   `json:"readAt"`
	TookMillis int64    `json:"tookMillis"`
	PinCount   int      `json:"pinCount"`
	Keeps      []string `json:"keeps"`
}

func pinSources(p *pins.Pins) []pinSource {
	out := make([]pinSource, 0, len(p.Sources))
	for _, s := range p.Sources {
		keeps := s.Keeps
		if keeps == nil {
			keeps = []string{}
		}
		out = append(out, pinSource{
			Source: s.Source, URL: s.URL, Answered: s.Answered, Outcome: s.Outcome,
			ReadAt: httpkit.Instant(s.ReadAt), TookMillis: s.TookMillis, PinCount: s.PinCount, Keeps: keeps,
		})
	}
	return out
}

// typeConfiguration is GcTypeConfiguration.
type typeConfiguration struct {
	Type     string  `json:"type"`
	Strategy *string `json:"strategy"`
	Window   *string `json:"window"`
	Rule     string  `json:"rule"`
}

// typePlan is GcTypePlan.
type typePlan struct {
	Type             string            `json:"type"`
	Strategy         *string           `json:"strategy"`
	Note             *string           `json:"note"`
	Error            *string           `json:"error"`
	Dead             []engine.Identity `json:"dead"`
	Kept             []engine.Identity `json:"kept"`
	BlobsReleased    int               `json:"blobsReleased"`
	BlobsSweepable   int               `json:"blobsSweepable"`
	ReclaimableBytes int64             `json:"reclaimableBytes"`
}

// repositorySummary is GcRepositoryPlanSummary.
type repositorySummary struct {
	Repository            string  `json:"repository"`
	Type                  string  `json:"type"`
	Strategy              *string `json:"strategy"`
	Note                  *string `json:"note"`
	Error                 *string `json:"error"`
	IdentitiesCondemned   int     `json:"identitiesCondemned"`
	IdentitiesKept        int     `json:"identitiesKept"`
	BlobsSweepable        int     `json:"blobsSweepable"`
	ReclaimableBytes      int64   `json:"reclaimableBytes"`
	WithheldByGraceWindow int     `json:"withheldByGraceWindow"`
	WithheldBytes         int64   `json:"withheldBytes"`
}

// sweepPlan is GcSweepPlan: what a sweep run now would remove from the
// volume, the grace window applied. BlobIDs lists the ids of the blobs that
// have one; a file with no row has none and is counted only (see orphans).
type sweepPlan struct {
	BlobCount             int      `json:"blobCount"`
	ReclaimableBytes      int64    `json:"reclaimableBytes"`
	WithheldByGraceWindow int      `json:"withheldByGraceWindow"`
	WithheldBytes         int64    `json:"withheldBytes"`
	BlobIDs               []string `json:"blobIds"`
}

// untouchablePool is GcUntouchablePool. In the Java store it listed the
// blobs no row named, which no sweep ever removed. This store has no such
// pool: a file with no row is removed by the orphan sweep. What is left for
// the pool is the opposite fault: rows whose file is missing. They are
// reported here and never dropped. Orphans is the orphan sweep's own figures;
// it is absent on an aborted run.
type untouchablePool struct {
	Reason    string        `json:"reason"`
	BlobCount int           `json:"blobCount"`
	Bytes     int64         `json:"bytes"`
	BlobIDs   []string      `json:"blobIds"`
	Orphans   *orphanReport `json:"orphans,omitempty"`
}

// orphanReport is what the orphan sweep found on the volume of the plain
// families (not in the Java report).
type orphanReport struct {
	// FilesWithoutRow: files on the volume that no stored_file row names.
	FilesWithoutRow      int   `json:"filesWithoutRow"`
	FilesWithoutRowBytes int64 `json:"filesWithoutRowBytes"`
	// Removed: those of them removed (a sweep) or that a sweep now would
	// remove (a plan): older than the grace window.
	Removed      int   `json:"removed"`
	RemovedBytes int64 `json:"removedBytes"`
	// Withheld: younger than the grace window; a publish may be on its way.
	WithheldByGraceWindow int   `json:"withheldByGraceWindow"`
	WithheldBytes         int64 `json:"withheldBytes"`
	// Unowned: files in a directory that belongs to no repository row. They
	// are never removed: nothing says whose they are.
	Unowned      int   `json:"unowned"`
	UnownedBytes int64 `json:"unownedBytes"`
	// RemovedPaths and RowsWithoutFile are volume paths, sorted, at most
	// reportedPaths each; Truncated says that there are more.
	RemovedPaths    []string `json:"removedPaths"`
	RowsWithoutFile []string `json:"rowsWithoutFile"`
	Truncated       bool     `json:"truncated"`
	// Error is set when the walk failed; the figures are then partial.
	Error *string `json:"error"`
}

// repositoriesReport is the answer of /gc/repositories (GcRepositoriesPlanResponse).
type repositoriesReport struct {
	GeneratedAt  string              `json:"generatedAt"`
	Executable   bool                `json:"executable"`
	PinFailures  []string            `json:"pinFailures"`
	GraceWindow  string              `json:"graceWindow"`
	Repositories []repositorySummary `json:"repositories"`
}

// sweepReport is the answer of POST /gc/sweep (GcSweepReport).
type sweepReport struct {
	ExecutedAt  string            `json:"executedAt"`
	DryRun      bool              `json:"dryRun"`
	GraceWindow string            `json:"graceWindow"`
	Aborted     *string           `json:"aborted"`
	Pins        []pinSource       `json:"pins"`
	Types       []typeSweepResult `json:"types"`
	Sweep       sweepOutcome      `json:"sweep"`
	Disk        *diskReport       `json:"disk"`
	Untouchable untouchablePool   `json:"untouchable"`
	RunID       string            `json:"runId"`
	// Warnings are the broken items the run repaired or worked around
	// instead of refusing a type (not in the Java report; absent when there
	// are none). The orchestrator fails its step on any of them.
	Warnings []engine.Warning `json:"warnings,omitempty"`
}

// typeSweepResult is GcTypeSweepResult.
type typeSweepResult struct {
	Type                  string            `json:"type"`
	Strategy              *string           `json:"strategy"`
	Note                  *string           `json:"note"`
	Error                 *string           `json:"error"`
	Deleted               []engine.Identity `json:"deleted"`
	WithheldByGraceWindow []engine.Identity `json:"withheldByGraceWindow"`
}

// sweepOutcome is GcSweepOutcome: what the run removed from the volume.
// BlobsUnlinked and BytesReclaimed count every file and OCI blob removed,
// the files with no row too. UnlinkedBlobIDs has the ids of those that have
// one, in id order.
type sweepOutcome struct {
	BlobsUnlinked         int      `json:"blobsUnlinked"`
	BytesReclaimed        int64    `json:"bytesReclaimed"`
	WithheldByGraceWindow int      `json:"withheldByGraceWindow"`
	WithheldBytes         int64    `json:"withheldBytes"`
	StillReferenced       int      `json:"stillReferenced"`
	AlreadyGone           int      `json:"alreadyGone"`
	UnlinkedBlobIDs       []string `json:"unlinkedBlobIds"`
}

// diskReport is GcDiskReport. The Java store kept bytes in Postgres and
// compacted its tables after a sweep. Here a removed file gives its space
// back at once, so there is nothing to compact: State is always "COMPACTED"
// (readers know that word), the two blob-table figures are the used bytes of
// the volume before and after the run, the two database figures are the size
// of the metadata database, and the segment figures are zero.
type diskReport struct {
	State                 string `json:"state"`
	BlobTablesBytesBefore int64  `json:"blobTablesBytesBefore"`
	BlobTablesBytesAfter  int64  `json:"blobTablesBytesAfter"`
	DatabaseBytesBefore   int64  `json:"databaseBytesBefore"`
	DatabaseBytesAfter    int64  `json:"databaseBytesAfter"`
	SegmentsDrained       int    `json:"segmentsDrained"`
	SegmentsDropped       int    `json:"segmentsDropped"`
	SegmentsHeld          int    `json:"segmentsHeld"`
	BytesMoved            int64  `json:"bytesMoved"`
}

func text(s string) *string { return &s }

// optional is nil for "".
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
