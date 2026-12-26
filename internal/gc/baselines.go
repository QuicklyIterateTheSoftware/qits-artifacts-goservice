package gc

import (
	"context"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// THE BASELINES RULE (qits-5380): a test baseline stays while the git host
// names it in a .ref file of a kept release or a branch. The rest goes. There
// is no access window and no "newest 2": a baseline is not a release.
//
// The git host's answer comes with the request, as the pin "baselines".
// Without it every baseline is kept.
//
// THE RACE WITH A RELEASE. An automation run asks HEAD for each baseline and
// uploads those the store lacks. Only then it pushes the commit whose .ref
// files name them (qits-release-service, internal/automations). Until the
// push no answer names the blob. The grace period covers that gap:
//
//   - HEAD and an upload both record a use before they answer, and a use is
//     never read as older than it was (blobs.Use.LastUse).
//   - The grace period counts back from when the git host answered, not from
//     now. So the time between that answer and the delete costs nothing.
//
// So a blob is safe when the commit lands within one whole grace period of
// the check. The use is looked at again in the step that deletes
// (blobs.DeleteUnused).

const (
	// baselinesARun is how many baselines one sweep deletes at most. The first
	// sweeps have tens of thousands to delete. The caller waits for its answer,
	// and the types after this one wait too; the next run goes on.
	baselinesARun = 5000
	// baselineErrors ends the deletes of a run: the database or the volume is
	// broken then, not one blob.
	baselineErrors = 20
	// baselinesListed is how many identities of this type a report lists. The
	// orchestrator stores every report.
	baselinesListed = 200
)

const (
	baselinesRule       = "pinned: keep what a .baselines/**/*.ref file names in a kept release or on a branch; delete the rest once it was not uploaded or read for the grace period. No access window and no newest releases: a baseline is not a release."
	baselineUnnamed     = "no .baselines/**/*.ref file of a kept release or a branch names it"
	baselineNoPins      = "kept: the request brought no baseline pins"
	baselineOff         = "kept: the rule is switched off"
	baselinesNoPinsNote = "every baseline is kept: the request brought no baseline pins (pins.baselines, the git host's answer)."
	baselinesOffNote    = "the rule is switched off, so every baseline is kept."
)

// baselines is the strategy of ci-baselines in one run.
type baselines struct {
	d        *app.Deps
	settings settings.Settings
	limit    int
	caption  string
	// asOf is the time the pins speak of; plan sets it.
	asOf time.Time
}

func newBaselines(d *app.Deps, s settings.Settings) *baselines {
	return &baselines{d: d, settings: s, limit: baselinesARun}
}

func (b *baselines) name() string           { return "CiBaselinesGcStrategy" }
func (b *baselines) typ() repositories.Type { return repositories.CIBaselines }

// readsPins: the git host judged the releases with the same pins.
func (b *baselines) readsPins() bool { return true }
func (b *baselines) note() string    { return b.caption }

func (b *baselines) plan(ctx context.Context, p *pins.Pins) (engine.Plan, error) {
	wire := b.typ().Wire()
	entry, err := b.settings.Of(wire)
	if err != nil {
		return engine.Plan{}, illegalState{err.Error()}
	}
	named := p.Baselines
	keepAll := baselineNoPins // the rule when named is nil
	b.caption = baselinesNoPinsNote
	if entry.Strategy == settings.Excluded {
		named, keepAll, b.caption = nil, baselineOff, baselinesOffNote
	}
	if named != nil && named.Problem != "" {
		return engine.Plan{}, illegalState{"refusing to plan " + wire + ": " + named.Problem}
	}
	names, err := repositoriesOf(ctx, b.d, b.typ())
	if err != nil {
		return engine.Plan{}, err
	}
	now := b.d.Clock()
	b.asOf = now
	if named != nil && named.At.Before(now) {
		b.asOf = named.At
	}
	plan := engine.NothingDies()
	stored := 0 // of the named ones
	for _, repository := range names {
		uses, err := blobs.Uses(ctx, b.d.DB, repository)
		if err != nil {
			return engine.Plan{}, err
		}
		if named != nil && len(named.Blobs) == 0 && len(uses) > 0 {
			return engine.Plan{}, illegalState{"refusing to plan " + wire + ": the git host names no baseline at all, and " + repository +
				" holds " + strconv.Itoa(len(uses)) + "; refusing it rather than reading it as nothing pinned"}
		}
		for _, use := range uses {
			id := engine.Identity{Repository: repository, Identity: "sha256:" + use.BlobID}
			switch {
			case named == nil:
				id.Rule = keepAll
			case named.Blobs.Has(use.BlobID):
				id.Rule = pins.ByBaselineRef
				stored++
			default:
				id.Rule = baselineUnnamed
				// The run's grace period starts at now, this rule's at asOf:
				// the stamp is moved by the difference.
				dead := engine.Dead{Identity: id, StampedAt: use.LastUse.Add(now.Sub(b.asOf))}
				if use.Path != "" {
					dead.Blobs = []engine.Blob{engine.FileBlob(use.Path, use.BlobID, use.SizeBytes, time.Time{})}
				}
				plan.Dead = append(plan.Dead, dead)
				continue
			}
			plan.Kept = append(plan.Kept, id)
		}
	}
	if named != nil {
		b.caption = strconv.Itoa(len(named.Blobs)) + " baselines are named on " + strconv.FormatInt(named.Refs, 10) +
			" branches and kept tags, and " + strconv.Itoa(len(named.Blobs)-stored) + " of them are not in the store. One sweep deletes at most " +
			strconv.Itoa(b.limit) + "; a report lists at most " + strconv.Itoa(baselinesListed) + " of each kind."
	}
	return plan, nil
}

// apply deletes up to the limit. Each blob is its own transaction, so a run
// that is cut short has only done less, and the next one goes on.
func (b *baselines) apply(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	since := engine.GraceAt(b.asOf, grace.Period).StartsAt
	var out engine.Applied
	for _, dead := range plan.Dead {
		if grace.Young(dead.StampedAt) {
			out.Withheld = append(out.Withheld, dead.Identity)
			continue
		}
		if len(out.Deleted) >= b.limit || len(out.Errors) >= baselineErrors {
			out.Remaining++
			continue
		}
		id := dead.Identity.Identity
		did, err := blobs.DeleteUnused(ctx, b.d, dead.Repository, strings.TrimPrefix(id, "sha256:"), since)
		if err != nil {
			out.Errors = append(out.Errors, dead.Repository+" "+id+": "+err.Error())
		}
		switch did {
		case blobs.Removed:
			out.Deleted = append(out.Deleted, dead.Identity)
			if err == nil {
				out.Freed = append(out.Freed, dead.Blobs...)
			}
		case blobs.InUse:
			out.Withheld = append(out.Withheld, dead.Identity)
		case blobs.Gone:
			if err == nil {
				out.AlreadyGone++
			}
		}
	}
	return out, nil
}

// firstOf cuts a list for a report.
func firstOf(list []engine.Identity) []engine.Identity {
	return list[:min(len(list), baselinesListed)]
}
