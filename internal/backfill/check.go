package backfill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// hashUpTo is the largest file whose digest the check reads again.
const hashUpTo = 4 << 20

// typeList is the order of the types in a report: the GC's.
var typeList = func() []repositories.Type {
	out := append([]repositories.Type{}, repositories.Types...)
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}()

// CheckReport is the answer of the pin check.
type CheckReport struct {
	CheckedAt time.Time `json:"checkedAt"`
	Upstream  string    `json:"upstream"`
	// Passed: the pins were read, every type was judged, and nothing is
	// missing. Switch the upstream off only then.
	Passed      bool     `json:"passed"`
	PinFailures []string `json:"pinFailures"`
	// Required counts what must be here; Resolved what is here whole.
	Required int `json:"required"`
	Resolved int `json:"resolved"`
	// Missing is every required item that does not resolve here.
	Missing []MissingJSON `json:"missing"`
	// UnmatchedPins are pins that name nothing in this store (and, with
	// the upstream on, nothing in the old store either). Copying cannot
	// fix them and retiring the old store loses nothing for them, so they
	// do not fail the check. Read them: a typo in a pin shows here.
	UnmatchedPins []string    `json:"unmatchedPins"`
	Types         []CheckType `json:"types"`
}

// MissingJSON is one required item that does not resolve here.
type MissingJSON struct {
	Type       string `json:"type"`
	Repository string `json:"repository"`
	Identity   string `json:"identity"`
	Rule       string `json:"rule"`
	Reason     string `json:"reason"`
}

// CheckType is one type's line.
type CheckType struct {
	Type     string  `json:"type"`
	Required int     `json:"required"`
	Missing  int     `json:"missing"`
	Error    *string `json:"error"`
}

func (w *worker) serveCheck(rw http.ResponseWriter, r *http.Request) {
	_, supplied, ok := suppliedPins(rw, r)
	if !ok {
		return
	}
	report, err := w.check(r.Context(), supplied)
	if err != nil {
		w.d.Fail(rw, "the pin check", err)
		return
	}
	httpkit.JSON(rw, http.StatusOK, report)
}

// check reads the pins and judges every type. It changes nothing: with the
// upstream on it lists the old store, but copies nothing.
func (w *worker) check(ctx context.Context, supplied *pins.Supplied) (CheckReport, error) {
	out := CheckReport{CheckedAt: w.now().UTC(), Upstream: "off", PinFailures: []string{}, Missing: []MissingJSON{}, UnmatchedPins: []string{}, Types: []CheckType{}}
	g := gc.For(w.d)
	p := g.ReadPins(ctx, supplied)
	out.PinFailures = append(out.PinFailures, p.Failures...)
	if !p.Complete() {
		return out, nil
	}
	var inv *inventory
	if w.d.Upstream.Enabled() {
		out.Upstream = "on"
		var err error
		if inv, err = readInventory(ctx, w.d, p, g.GoModulePrefix()); err != nil {
			return out, err
		}
	} else {
		inv = &inventory{foreign: map[string]*engine.Foreign{}, ciBlobs: map[string]map[string][]string{}}
	}
	keeps, err := g.Keeps(ctx, p, inv.foreign)
	if err != nil {
		return out, err
	}
	failedList := map[string]string{}
	for _, f := range inv.failures {
		for _, t := range typeList {
			if strings.Contains(f, "'s "+t.Wire()+" could not be listed") {
				failedList[t.Key] = f
			}
		}
	}
	// What is kept, by type: for the pins that name nothing.
	kept := map[string]map[engine.Key]bool{}
	for _, line := range keeps.Types {
		ct := CheckType{Type: line.Type.Wire()}
		missing := func(key engine.Key, rule, reason string) {
			out.Missing = append(out.Missing, MissingJSON{Type: ct.Type, Repository: key.Repository, Identity: key.Identity, Rule: rule, Reason: reason})
			ct.Missing++
		}
		set := map[engine.Key]bool{}
		kept[line.Type.Key] = set
		why := line.Error
		if why == "" {
			why = failedList[line.Type.Key]
		}
		if why != "" {
			ct.Error = &why
			out.Types = append(out.Types, ct)
			continue
		}
		if line.KeepsAll {
			if err := w.checkCI(ctx, line.Type, inv.ciBlobs[line.Type.Key], &ct, missing); err != nil {
				return out, err
			}
			out.Types = append(out.Types, ct)
			continue
		}
		for _, k := range line.Kept {
			key := engine.Key{Repository: k.Repository, Identity: k.Identity}
			set[key] = true
			ct.Required++
			local, here := line.Local[key]
			if !here {
				missing(key, k.Rule, "only in the old store")
				continue
			}
			if reason, err := w.resolves(ctx, line.Type, local); err != nil {
				return out, err
			} else if reason != "" {
				missing(key, k.Rule, reason)
			}
		}
		out.Types = append(out.Types, ct)
	}
	for _, t := range out.Types {
		out.Required += t.Required
		out.Resolved += t.Required - t.Missing
	}
	out.UnmatchedPins = unmatched(p, kept)
	out.Passed = len(out.Missing) == 0 && len(out.PinFailures) == 0
	for _, t := range out.Types {
		if t.Error != nil {
			out.Passed = false
		}
	}
	return out, nil
}

// resolves reads one kept identity of this store: every file it holds is on
// the volume with its size, and a small file has its digest. It answers ""
// when it resolves, else why not.
func (w *worker) resolves(ctx context.Context, t repositories.Type, c engine.Candidate) (string, error) {
	if t.Key == repositories.OCIImages.Key && len(c.Blobs) == 0 {
		return "the manifest it names is not here", nil
	}
	for _, b := range c.Blobs {
		var path string
		switch {
		case strings.HasPrefix(b.Key, "file:"):
			path = strings.TrimPrefix(b.Key, "file:")
		case strings.HasPrefix(b.Key, "oci:"):
			var err error
			if path, err = oci.BlobFile(b.ID); err != nil {
				return "a blob id is not a digest: " + b.ID, nil
			}
		default:
			return "it holds a blob this check cannot read: " + b.Key, nil
		}
		if reason, err := w.fileResolves(ctx, path, b.Size, b.ID); err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// fileResolves checks one file of the volume. size is not checked when it
// is 0 (an OCI manifest's own size is not in its row).
func (w *worker) fileResolves(ctx context.Context, path string, size int64, sha string) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	f, info, err := w.d.Volume.OpenFile(path)
	if errors.Is(err, blobfs.ErrNotFound) {
		return "the file " + path + " is not on the volume", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if size > 0 && info.Size != size {
		return "the file " + path + " has " + itoa(int(info.Size)) + " bytes, its row says " + itoa(int(size)), nil
	}
	if info.Size <= hashUpTo && sha != "" {
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != sha {
			return "the file " + path + " does not have the digest of its row", nil
		}
	}
	return "", nil
}

// checkCI checks a CI type: every record here has its file, and with the
// upstream on every blob there is here too.
func (w *worker) checkCI(ctx context.Context, t repositories.Type, there map[string][]string, ct *CheckType, missing func(engine.Key, string, string)) error {
	rows, err := w.d.Queries().ListRepositories(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Type != t.Key {
			continue
		}
		records, err := blobs.List(ctx, w.d.DB, row.Name)
		if err != nil {
			return err
		}
		here := map[string]bool{}
		for _, rec := range records {
			if here[rec.BlobID] {
				continue
			}
			here[rec.BlobID] = true
			ct.Required++
			key := engine.Key{Repository: row.Name, Identity: rec.BlobID}
			if rec.Path == "" {
				missing(key, RuleKeepsAll, "its record is here, its bytes are not")
				continue
			}
			if reason, err := w.fileResolves(ctx, rec.Path, rec.SizeBytes, rec.BlobID); err != nil {
				return err
			} else if reason != "" {
				missing(key, RuleKeepsAll, reason)
			}
		}
		for _, id := range there[row.Name] {
			if !here[id] {
				here[id] = true
				ct.Required++
				missing(engine.Key{Repository: row.Name, Identity: id}, RuleKeepsAll, "only in the old store")
			}
		}
	}
	return nil
}

// unmatched lists the pins that name no kept identity.
func unmatched(p *pins.Pins, kept map[string]map[engine.Key]bool) []string {
	has := func(t repositories.Type, match func(engine.Key) bool) bool {
		for key := range kept[t.Key] {
			if match(key) {
				return true
			}
		}
		return false
	}
	byIdentity := func(t repositories.Type, identity string) bool {
		return has(t, func(k engine.Key) bool { return k.Identity == identity })
	}
	fullImage := func(name string) bool { // "<repository>/<image>:<tag>"
		repo, rest, ok := strings.Cut(name, "/")
		return ok && kept[repositories.OCIImages.Key][engine.Key{Repository: repo, Identity: rest}]
	}
	var out []string
	note := func(what string, ok bool) {
		if !ok {
			out = append(out, what)
		}
	}
	for image, tags := range p.Deployments {
		for tag := range tags {
			note("deployment image "+image+":"+tag, byIdentity(repositories.OCIImages, image+":"+tag))
		}
	}
	for v := range p.DaemonVersions {
		note("CI daemon "+p.DaemonName+"@"+v, byIdentity(repositories.DaemonBinaries, p.DaemonName+"@"+v))
	}
	for c := range p.MavenDependencies {
		note("maven "+c, byIdentity(repositories.MavenPackages, c))
	}
	for c := range p.NpmDependencies {
		note("npm "+c, byIdentity(repositories.NPMPackages, c))
	}
	for c := range p.GoDependencies {
		note("go "+c, byIdentity(repositories.GoModules, c))
	}
	for c := range p.DaemonDependencies {
		note("daemon "+c, byIdentity(repositories.DaemonBinaries, c))
	}
	for name := range p.ManifestImages {
		note("image "+name, fullImage(name))
	}
	for name := range p.WorkspaceLaunchImages {
		note("workspace launch image "+name, fullImage(name))
	}
	for name := range p.ProjectLaunchImages {
		note("project launch image "+name, fullImage(name))
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}
