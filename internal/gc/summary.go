package gc

import (
	"fmt"
	"strconv"
	"strings"
)

// The summary of a plan (GcSummary): one headline and one line per type,
// for a person. Every sentence is the Java service's.

const excludedNote = "excluded by configuration: no engine is configured for this type, so nothing of it is ever deleted — a decision, not a gap. "

const excludedRule = "excluded: no engine is configured for this type, so nothing of it is ever deleted. A decision, not a gap — the rule it will eventually get is named in its strategy class."

func summarize(configuration []typeConfiguration, types []typePlan, sweep sweepPlan, blockers []string, graceWindow string) planSummary {
	configured := map[string]typeConfiguration{}
	for _, line := range configuration {
		configured[line.Type] = line
	}
	condemned := 0
	lines := make([]string, 0, len(types))
	for _, t := range types {
		condemned += len(t.Dead)
		line, ok := configured[t.Type]
		lines = append(lines, typeLine(t, line, ok))
	}
	return planSummary{
		Executable:            len(blockers) == 0,
		Headline:              headline(blockers, condemned, sweep, graceWindow),
		IdentitiesCondemned:   condemned,
		BlobsSweepable:        sweep.BlobCount,
		ReclaimableBytes:      sweep.ReclaimableBytes,
		Reclaimable:           humanBytes(sweep.ReclaimableBytes),
		WithheldByGraceWindow: sweep.WithheldByGraceWindow,
		Types:                 lines,
	}
}

func headline(blockers []string, condemned int, sweep sweepPlan, graceWindow string) string {
	withheld := ""
	if sweep.WithheldByGraceWindow != 0 {
		withheld = ", with " + strconv.Itoa(sweep.WithheldByGraceWindow) + " blobs (" + humanBytes(sweep.WithheldBytes) + ") withheld by the " + graceWindow + " grace window"
	}
	work := "no type condemned an identity, so nothing would be deleted and no disk would come back"
	if condemned != 0 || sweep.BlobCount != 0 {
		work = strconv.Itoa(condemned) + " identities would be deleted and " + strconv.Itoa(sweep.BlobCount) + " blob files unlinked, reclaiming " + humanBytes(sweep.ReclaimableBytes) + withheld
	}
	if len(blockers) > 0 {
		return "NOT EXECUTABLE: a sweep run now would abort before the census and delete nothing — " + strings.Join(blockers, "; ") +
			". The figures below are what the types that could still plan would do, not what a run tonight would do (" + work + ")."
	}
	return "a sweep run now would execute this plan: " + work + "."
}

func typeLine(t typePlan, configured typeConfiguration, hasLine bool) string {
	var line strings.Builder
	line.WriteString(t.Type)
	if hasLine && configured.Strategy != nil {
		line.WriteString(" (" + *configured.Strategy)
		if configured.Window != nil {
			line.WriteString(", " + *configured.Window)
		}
		line.WriteString(")")
	}
	line.WriteString(": ")
	switch {
	case hasLine && configured.Strategy != nil && *configured.Strategy == "excluded":
		line.WriteString("excluded by configuration, so nothing of it is ever deleted — a decision, not a gap")
	case t.Strategy == nil:
		line.WriteString("no strategy registered, so nothing of it is ever collected")
	case t.Error != nil:
		line.WriteString("refused: " + upTo(*t.Error, " — "))
	default:
		line.WriteString(strconv.Itoa(len(t.Dead)) + " identities condemned, " + strconv.Itoa(len(t.Kept)) + " kept, " +
			strconv.Itoa(t.BlobsSweepable) + " blobs freed, " + humanBytes(t.ReclaimableBytes) + " reclaimable")
	}
	if t.Note != nil && t.Strategy != nil {
		note := strings.TrimPrefix(*t.Note, excludedNote)
		if stop := strings.Index(note, ". "); stop >= 0 {
			note = note[:stop+1]
		}
		line.WriteString(" — " + note)
	}
	return line.String()
}

func upTo(text, separator string) string {
	if stop := strings.Index(text, separator); stop >= 0 {
		return text[:stop]
	}
	return text
}

// humanBytes writes a byte count for a person: "512 B", "1.5 KiB".
func humanBytes(value int64) string {
	if value < 1024 {
		return strconv.FormatInt(value, 10) + " B"
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	scaled := float64(value)
	unit := -1
	for scaled >= 1024 && unit < len(units)-1 {
		scaled /= 1024
		unit++
	}
	return fmt.Sprintf("%.1f %s", scaled, units[unit])
}
