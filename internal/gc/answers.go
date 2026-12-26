package gc

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
)

// The reports as docs/openapi.yml has them.

// instant is a time as httpkit.Instant writes it, in JSON.
func instant(text string) apigen.Instant { return apigen.Instant(`"` + text + `"`) }

// each converts a list. It stays null when it was.
func each[From, To any](in []From, convert func(From) To) []To {
	if in == nil {
		return nil
	}
	out := make([]To, 0, len(in))
	for _, v := range in {
		out = append(out, convert(v))
	}
	return out
}

func orNull[From, To any](in *From, convert func(From) To) *To {
	if in == nil {
		return nil
	}
	out := convert(*in)
	return &out
}

func planReportOf(r planReport) apigen.GcPlanReport {
	return apigen.GcPlanReport{
		Summary:       planSummaryOf(r.Summary),
		GeneratedAt:   instant(r.GeneratedAt),
		DryRun:        r.DryRun,
		GraceWindow:   r.GraceWindow,
		Executable:    r.Executable,
		PinFailures:   r.PinFailures,
		Pins:          each(r.Pins, pinSourceOf),
		Configuration: each(r.Configuration, typeConfigurationOf),
		Types:         each(r.Types, typePlanOf),
		Repositories:  each(r.Repositories, repositorySummaryOf),
		Sweep:         sweepPlanOf(r.Sweep),
		Untouchable:   untouchablePoolOf(r.Untouchable),
		Warnings:      r.Warnings,
	}
}

func planSummaryOf(r planSummary) apigen.GcPlanSummary {
	return apigen.GcPlanSummary{
		Executable:            r.Executable,
		Headline:              r.Headline,
		IdentitiesCondemned:   int32(r.IdentitiesCondemned),
		BlobsSweepable:        int32(r.BlobsSweepable),
		ReclaimableBytes:      r.ReclaimableBytes,
		Reclaimable:           r.Reclaimable,
		WithheldByGraceWindow: int32(r.WithheldByGraceWindow),
		Types:                 r.Types,
	}
}

func pinSourceOf(r pinSource) apigen.GcPinSource {
	return apigen.GcPinSource{
		Source:     r.Source,
		URL:        r.URL,
		Answered:   r.Answered,
		Outcome:    r.Outcome,
		ReadAt:     instant(r.ReadAt),
		TookMillis: r.TookMillis,
		PinCount:   int32(r.PinCount),
		Keeps:      r.Keeps,
	}
}

func typeConfigurationOf(r typeConfiguration) apigen.GcTypeConfiguration {
	return apigen.GcTypeConfiguration{
		Type:     r.Type,
		Strategy: r.Strategy,
		Window:   r.Window,
		Rule:     r.Rule,
	}
}

func typePlanOf(r typePlan) apigen.GcTypePlan {
	return apigen.GcTypePlan{
		Type:             r.Type,
		Strategy:         r.Strategy,
		Note:             r.Note,
		Error:            r.Error,
		Dead:             r.Dead,
		Kept:             r.Kept,
		DeadCount:        r.DeadCount,
		KeptCount:        r.KeptCount,
		BlobsReleased:    int32(r.BlobsReleased),
		BlobsSweepable:   int32(r.BlobsSweepable),
		ReclaimableBytes: r.ReclaimableBytes,
	}
}

func repositorySummaryOf(r repositorySummary) apigen.GcRepositoryPlanSummary {
	return apigen.GcRepositoryPlanSummary{
		Repository:            r.Repository,
		Type:                  r.Type,
		Strategy:              r.Strategy,
		Note:                  r.Note,
		Error:                 r.Error,
		IdentitiesCondemned:   int32(r.IdentitiesCondemned),
		IdentitiesKept:        int32(r.IdentitiesKept),
		BlobsSweepable:        int32(r.BlobsSweepable),
		ReclaimableBytes:      r.ReclaimableBytes,
		WithheldByGraceWindow: int32(r.WithheldByGraceWindow),
		WithheldBytes:         r.WithheldBytes,
	}
}

func sweepPlanOf(r sweepPlan) apigen.GcSweepPlan {
	return apigen.GcSweepPlan{
		BlobCount:             int32(r.BlobCount),
		ReclaimableBytes:      r.ReclaimableBytes,
		WithheldByGraceWindow: int32(r.WithheldByGraceWindow),
		WithheldBytes:         r.WithheldBytes,
		BlobIds:               r.BlobIDs,
	}
}

func untouchablePoolOf(r untouchablePool) apigen.GcUntouchablePool {
	return apigen.GcUntouchablePool{
		Reason:    r.Reason,
		BlobCount: int32(r.BlobCount),
		Bytes:     r.Bytes,
		BlobIds:   r.BlobIDs,
		Orphans:   orNull(r.Orphans, orphanReportOf),
	}
}

func orphanReportOf(r orphanReport) apigen.GcOrphanReport {
	return apigen.GcOrphanReport{
		FilesWithoutRow:       int32(r.FilesWithoutRow),
		FilesWithoutRowBytes:  r.FilesWithoutRowBytes,
		Removed:               int32(r.Removed),
		RemovedBytes:          r.RemovedBytes,
		WithheldByGraceWindow: int32(r.WithheldByGraceWindow),
		WithheldBytes:         r.WithheldBytes,
		Unowned:               int32(r.Unowned),
		UnownedBytes:          r.UnownedBytes,
		RemovedPaths:          r.RemovedPaths,
		RowsWithoutFile:       r.RowsWithoutFile,
		Truncated:             r.Truncated,
		Error:                 r.Error,
	}
}

func repositoriesReportOf(r repositoriesReport) apigen.GcRepositoriesPlanResponse {
	return apigen.GcRepositoriesPlanResponse{
		GeneratedAt:  instant(r.GeneratedAt),
		Executable:   r.Executable,
		PinFailures:  r.PinFailures,
		GraceWindow:  r.GraceWindow,
		Repositories: each(r.Repositories, repositorySummaryOf),
	}
}

func sweepReportOf(r sweepReport) apigen.GcSweepReport {
	return apigen.GcSweepReport{
		ExecutedAt:  instant(r.ExecutedAt),
		DryRun:      r.DryRun,
		GraceWindow: r.GraceWindow,
		Aborted:     r.Aborted,
		Pins:        each(r.Pins, pinSourceOf),
		Types:       each(r.Types, typeSweepResultOf),
		Sweep:       sweepOutcomeOf(r.Sweep),
		Disk:        orNull(r.Disk, diskReportOf),
		Untouchable: untouchablePoolOf(r.Untouchable),
		RunID:       r.RunID,
		Warnings:    r.Warnings,
	}
}

func typeSweepResultOf(r typeSweepResult) apigen.GcTypeSweepResult {
	return apigen.GcTypeSweepResult{
		Type:                  r.Type,
		Strategy:              r.Strategy,
		Note:                  r.Note,
		Error:                 r.Error,
		Deleted:               r.Deleted,
		WithheldByGraceWindow: r.WithheldByGraceWindow,
		DeletedCount:          r.DeletedCount,
		WithheldCount:         r.WithheldCount,
		KeptCount:             r.KeptCount,
		RemainingCount:        r.RemainingCount,
	}
}

func sweepOutcomeOf(r sweepOutcome) apigen.GcSweepOutcome {
	return apigen.GcSweepOutcome{
		BlobsUnlinked:         int32(r.BlobsUnlinked),
		BytesReclaimed:        r.BytesReclaimed,
		WithheldByGraceWindow: int32(r.WithheldByGraceWindow),
		WithheldBytes:         r.WithheldBytes,
		StillReferenced:       int32(r.StillReferenced),
		AlreadyGone:           int32(r.AlreadyGone),
		UnlinkedBlobIds:       r.UnlinkedBlobIDs,
	}
}

func diskReportOf(r diskReport) apigen.GcDiskReport {
	return apigen.GcDiskReport{
		State:                 r.State,
		BlobTablesBytesBefore: r.BlobTablesBytesBefore,
		BlobTablesBytesAfter:  r.BlobTablesBytesAfter,
		DatabaseBytesBefore:   r.DatabaseBytesBefore,
		DatabaseBytesAfter:    r.DatabaseBytesAfter,
		SegmentsDrained:       int32(r.SegmentsDrained),
		SegmentsDropped:       int32(r.SegmentsDropped),
		SegmentsHeld:          int32(r.SegmentsHeld),
		BytesMoved:            r.BytesMoved,
	}
}
