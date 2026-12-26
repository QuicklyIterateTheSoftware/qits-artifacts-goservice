package gc

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// The reports of the GC API (java-surface.md, Part 16 section 1). A null in the
// Java answer is a nil here. answers.go makes the answers of docs/openapi.yml
// of them.
//
// What "blob" means here: one file of a plain family, or one blob of the OCI
// store. Its id is the sha256 of its bytes. Two files with the same bytes
// are two blobs with one id (the Java store kept such bytes once).

// planReport is the answer of GET and POST /gc/plan (GcPlanReport).
type planReport struct {
	Summary       planSummary
	GeneratedAt   string
	DryRun        bool
	GraceWindow   string
	Executable    bool
	PinFailures   []string
	Pins          []pinSource
	Configuration []typeConfiguration
	Types         []typePlan
	Repositories  []repositorySummary
	Sweep         sweepPlan
	Untouchable   untouchablePool
	// Warnings are the broken items the plan found (not in the
	// Java report; absent when there are none).
	Warnings []engine.Warning
}

// planSummary is GcPlanSummary.
type planSummary struct {
	Executable            bool
	Headline              string
	IdentitiesCondemned   int
	BlobsSweepable        int
	ReclaimableBytes      int64
	Reclaimable           string
	WithheldByGraceWindow int
	Types                 []string
}

// pinSource is GcPinSource.
type pinSource struct {
	Source     string
	URL        string
	Answered   bool
	Outcome    string
	ReadAt     string
	TookMillis int64
	PinCount   int
	Keeps      []string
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
	Type     string
	Strategy *string
	Window   *string
	Rule     string
}

// typePlan is GcTypePlan.
type typePlan struct {
	Type     string
	Strategy *string
	Note     *string
	Error    *string
	Dead     []engine.Identity
	Kept     []engine.Identity
	// DeadCount and KeptCount are set when Dead and Kept are cut short (ci-baselines).
	DeadCount, KeptCount *int32
	BlobsReleased        int
	BlobsSweepable       int
	ReclaimableBytes     int64
}

func (t typePlan) dead() int { return whole(t.DeadCount, t.Dead) }
func (t typePlan) kept() int { return whole(t.KeptCount, t.Kept) }

func whole(count *int32, list []engine.Identity) int {
	if count != nil {
		return int(*count)
	}
	return len(list)
}

func number(n int) *int32 {
	out := int32(n)
	return &out
}

// repositorySummary is GcRepositoryPlanSummary.
type repositorySummary struct {
	Repository            string
	Type                  string
	Strategy              *string
	Note                  *string
	Error                 *string
	IdentitiesCondemned   int
	IdentitiesKept        int
	BlobsSweepable        int
	ReclaimableBytes      int64
	WithheldByGraceWindow int
	WithheldBytes         int64
}

// sweepPlan is GcSweepPlan: what a sweep run now would remove from the
// volume, the grace window applied. BlobIDs lists the ids of the blobs that
// have one; a file with no row has none and is counted only (see orphans).
// The blobs of ci-baselines are counted only, too.
type sweepPlan struct {
	BlobCount             int
	ReclaimableBytes      int64
	WithheldByGraceWindow int
	WithheldBytes         int64
	BlobIDs               []string
}

// untouchablePool is GcUntouchablePool. In the Java store it listed the
// blobs no row named, which no sweep ever removed. This store has no such
// pool: a file with no row is removed by the orphan sweep. What is left for
// the pool is the opposite fault: rows whose file is missing. They are
// reported here and never dropped. Orphans is the orphan sweep's own figures;
// it is absent on an aborted run.
type untouchablePool struct {
	Reason    string
	BlobCount int
	Bytes     int64
	BlobIDs   []string
	Orphans   *orphanReport
}

// orphanReport is what the orphan sweep found on the volume of the plain
// families (not in the Java report).
type orphanReport struct {
	// FilesWithoutRow: files on the volume that no stored_file row names.
	FilesWithoutRow      int
	FilesWithoutRowBytes int64
	// Removed: those of them removed (a sweep) or that a sweep now would
	// remove (a plan): older than the grace window.
	Removed      int
	RemovedBytes int64
	// Withheld: younger than the grace window; a publish may be on its way.
	WithheldByGraceWindow int
	WithheldBytes         int64
	// Unowned: files in a directory that belongs to no repository row. They
	// are never removed: nothing says whose they are.
	Unowned      int
	UnownedBytes int64
	// RemovedPaths and RowsWithoutFile are volume paths, sorted, at most
	// reportedPaths each; Truncated says that there are more.
	RemovedPaths    []string
	RowsWithoutFile []string
	Truncated       bool
	// Error is set when the walk failed; the figures are then partial.
	Error *string
}

// repositoriesReport is the answer of /gc/repositories (GcRepositoriesPlanResponse).
type repositoriesReport struct {
	GeneratedAt  string
	Executable   bool
	PinFailures  []string
	GraceWindow  string
	Repositories []repositorySummary
}

// sweepReport is the answer of POST /gc/sweep (GcSweepReport).
type sweepReport struct {
	ExecutedAt  string
	DryRun      bool
	GraceWindow string
	Aborted     *string
	Pins        []pinSource
	Types       []typeSweepResult
	Sweep       sweepOutcome
	Disk        *diskReport
	Untouchable untouchablePool
	RunID       string
	// Warnings are the broken items the run found, and what it did about
	// each (not in the Java report; absent when there are none). The orchestrator fails its step on any of them.
	Warnings []engine.Warning
}

// typeSweepResult is GcTypeSweepResult.
type typeSweepResult struct {
	Type                  string
	Strategy              *string
	Note                  *string
	Error                 *string
	Deleted               []engine.Identity
	WithheldByGraceWindow []engine.Identity
	// The counts of ci-baselines, whose two lists are cut short. Remaining
	// ones are dead too and go in a later run.
	DeletedCount, WithheldCount, KeptCount, RemainingCount *int32
}

// sweepOutcome is GcSweepOutcome: what the run removed from the volume.
// BlobsUnlinked and BytesReclaimed count every file and OCI blob removed,
// the files with no row too. UnlinkedBlobIDs has the ids of those that have
// one, in id order, without those of ci-baselines.
type sweepOutcome struct {
	BlobsUnlinked         int
	BytesReclaimed        int64
	WithheldByGraceWindow int
	WithheldBytes         int64
	StillReferenced       int
	AlreadyGone           int
	UnlinkedBlobIDs       []string
}

// diskReport is GcDiskReport. The Java store kept bytes in Postgres and
// compacted its tables after a sweep. Here a removed file gives its space
// back at once, so there is nothing to compact: State is always "COMPACTED"
// (readers know that word), the two blob-table figures are the used bytes of
// the volume before and after the run, the two database figures are the size
// of the metadata database, and the segment figures are zero.
type diskReport struct {
	State                 string
	BlobTablesBytesBefore int64
	BlobTablesBytesAfter  int64
	DatabaseBytesBefore   int64
	DatabaseBytesAfter    int64
	SegmentsDrained       int
	SegmentsDropped       int
	SegmentsHeld          int
	BytesMoved            int64
}

func text(s string) *string { return &s }

// optional is nil for "".
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
