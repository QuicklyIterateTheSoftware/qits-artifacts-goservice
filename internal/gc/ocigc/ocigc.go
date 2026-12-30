// Package ocigc is the garbage collection adapter of the image repositories
// (OciImagesGcAdapter; java-surface.md, section 17.2.1).
//
// Two kinds of identity:
//
//   - a tag, "<image>:<tag>". A calver tag is a release.
//   - a manifest that no tag names and no tagged manifest reaches,
//     "<image>@sha256:<hex>". A tagged manifest is no identity of its own:
//     its identity is the tag. A child of a tagged index is none either.
//
// A dead tag frees nothing in the run that removes it. Its manifest row
// stays, so its blobs stay. The next run finds the manifest untagged and
// removes it, and the store then sweeps the blobs nothing names any more.
// One run handles one class of identity, as in the Java service.
//
// What differs from the Java service, and why it is safe:
//
//   - Rows and bytes go through one call, oci.Collect, which holds the store
//     lock. The Java service deleted rows per identity and swept blobs later.
//   - The blob sweep of the store removes every old blob that no manifest
//     names. The Java sweep never removed a blob that no row named. No pin
//     source names a blob by digest since qits-ci retired (qits-3827), so
//     the adapter hands the store no KeepBlobs.
//   - A manifest that an index of the image still names is kept by the
//     store, also when the plan condemned both in one run and the index was
//     withheld. The Java service removed such a child row.
//   - A tag is removed only if it still names the digest the plan saw.
package ocigc

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Strategy is the Java class name. It is on the wire.
const Strategy = "OciImageGcStrategy"

// Note is the strategy's note in the reports. The Java strategy has none.
const Note = ""

// The two keep rules this type derives itself. They are on the wire.
const (
	// KeptNewest keeps the highest calver tag of an image: the next
	// deployment pulls it, and no deployment row can name it yet.
	KeptNewest = "this image's newest release — the next deployment's pull target"
	// KeptLatest keeps a tag named "latest": CI step recipes pull it by name.
	KeptLatest = "the moving 'latest' pointer — CI step recipes pull it by name, and a fresh host's pull 404s without it"
)

// Latest is the one tag name that is a pointer, not a coordinate.
const Latest = "latest"

// DigestPrefix is how an untagged manifest's identity spells its digest.
const DigestPrefix = "@sha256:"

// Java's sentences for an identity that could not be deleted. On the wire.
const (
	goneSincePlanning = "no such tag row — the store moved since planning"
	goneAtCollect     = " to collect — the store moved since the plan was computed"
	stillTagged       = " tag still names it, and a tag whose manifest row is gone is a broken coordinate to every client"
)

// ErrNoPins: Delete was called on an adapter that saw no complete pins.
// Nothing is deleted then: the blob sweep would not know which digests a
// pin names.
var ErrNoPins = errors.New("ocigc: no complete pins were read in this run; nothing is collected")

// calver is the release coordinate, <year>.<month><day>.<time>.
var calver = regexp.MustCompile(`^\d{4}\.\d{1,4}\.\d+$`)

// Adapter implements engine.Adapter and engine.Holder for the OCI_IMAGES
// type. Make one per run: it remembers what Enumerate saw and which pins
// PinnedBy got, and Delete uses both.
type Adapter struct {
	d *app.Deps
	s settings.Settings

	// seen is what Enumerate read; nil before.
	seen *snapshot
	// pins are the pins of the run; nil before PinnedBy.
	pins *pins.Pins
}

// snapshot is one read of every image repository.
type snapshot struct {
	candidates []engine.Candidate
	// digests is the digest each tag identity named.
	digests map[engine.Key]string
	// held are the keys of the blobs that manifests reach which are no
	// candidates: the tagged ones and what they reach.
	held map[string]struct{}
}

// New returns the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

// Type is repositories.OCIImages.
func (a *Adapter) Type() repositories.Type { return repositories.OCIImages }

// Enumerate lists every tag and every untagged manifest of every image in
// every image repository.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	s, err := a.read(ctx)
	if err != nil {
		return nil, err
	}
	a.seen = s
	return s.candidates, nil
}

// Held returns the blobs that stay whatever the plan condemns: everything a
// tagged manifest reaches. A dead tag does not free them, because its
// manifest row stays until the next run. It answers from the same read as
// Enumerate, so a plan is judged against one snapshot.
func (a *Adapter) Held(ctx context.Context) (map[string]struct{}, error) {
	if a.seen != nil {
		return a.seen.held, nil
	}
	s, err := a.read(ctx)
	if err != nil {
		return nil, err
	}
	return s.held, nil
}

func (a *Adapter) read(ctx context.Context) (*snapshot, error) {
	g, err := oci.For(a.d)
	if err != nil {
		return nil, err
	}
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	s := &snapshot{candidates: []engine.Candidate{}, digests: map[engine.Key]string{}, held: map[string]struct{}{}}
	for _, repository := range rows {
		if repository.Type != repositories.OCIImages.Key {
			continue
		}
		images, err := g.Images(ctx, repository.Name)
		if err != nil {
			return nil, err
		}
		for _, listed := range images {
			im, err := readImage(ctx, g, repository.Name, listed.Name)
			if err != nil {
				return nil, err
			}
			im.collect(s)
		}
	}
	return s, nil
}

// image is the rows of one image, read once.
type image struct {
	repository, name string
	tags             []oci.Tag
	manifests        []oci.Manifest
	byDigest         map[string]oci.Manifest
}

func readImage(ctx context.Context, g *oci.Registry, repository, name string) (*image, error) {
	// The manifests first: a tag pushed between the two reads then has no
	// manifest here and counts for no blobs, and its manifest is no candidate
	// either. Read the other way round, a manifest pushed in between would
	// look untagged.
	manifests, err := g.Manifests(ctx, repository, name)
	if err != nil {
		return nil, err
	}
	tags, err := g.Tags(ctx, repository, name)
	if err != nil {
		return nil, err
	}
	im := &image{repository: repository, name: name, tags: tags, manifests: manifests, byDigest: map[string]oci.Manifest{}}
	for _, m := range manifests {
		im.byDigest[m.Digest] = m
	}
	return im, nil
}

// group is what the release rule counts within: one image of one repository.
func group(repository, image string) string { return repository + "/" + image }

// blobs is the footprint of a manifest as engine blobs, by digest.
//
// StoredAt: the Go store has no row per blob, so no "stored at" as the Java
// service had. For a manifest of the image (the manifest itself, or a child
// of an index) it is pushed_at, the last PUT of that manifest: a PUT of the
// same bytes again is a push in flight, and created_at does not move then.
// For a config or a layer it is zero (not known): the store's own sweep
// reads the age of the files and of the links to them.
func (im *image) blobs(m oci.Manifest) []engine.Blob {
	digests := make([]string, 0, len(m.Blobs))
	for d := range m.Blobs {
		digests = append(digests, d)
	}
	sort.Strings(digests)
	out := make([]engine.Blob, 0, len(digests))
	for _, d := range digests {
		var storedAt time.Time
		if row, ok := im.byDigest[d]; ok {
			storedAt = row.PushedAt
		}
		out = append(out, engine.OCIBlob(hexOf(d), m.Blobs[d], storedAt))
	}
	return out
}

// hexOf is a digest without "sha256:".
func hexOf(digest string) string { return strings.TrimPrefix(digest, "sha256:") }

// latest: the publish counts as the first read.
func latest(created time.Time, accessed *time.Time) time.Time {
	if accessed == nil || accessed.Before(created) {
		return created
	}
	return *accessed
}

// TagShell is the identity of a tag as Enumerate names it, with no blobs.
func TagShell(repository, image, tag string) engine.Candidate {
	return engine.Candidate{
		Repository: repository, Identity: image + ":" + tag, Group: group(repository, image),
		Released: calver.MatchString(tag),
	}
}

// tagCandidate is the identity of one tag. ok is false when the manifest the
// tag names has no row: the tag then holds no blobs.
func (im *image) tagCandidate(t oci.Tag) engine.Candidate {
	c := TagShell(im.repository, im.name, t.Tag)
	c.LastAccessAt, c.Blobs, c.StampedAt = latest(t.UpdatedAt, t.AccessedAt), []engine.Blob{}, t.UpdatedAt
	if m, ok := im.byDigest[t.Digest]; ok {
		c.Blobs = im.blobs(m)
		// The later of the two pushes this identity comes from.
		if m.CreatedAt.After(c.StampedAt) {
			c.StampedAt = m.CreatedAt
		}
	}
	return c
}

func (im *image) manifestCandidate(m oci.Manifest) engine.Candidate {
	return engine.Candidate{
		Repository: im.repository, Identity: im.name + "@" + m.Digest, Group: group(im.repository, im.name),
		Released: false, LastAccessAt: latest(m.CreatedAt, m.AccessedAt),
		Blobs: im.blobs(m), StampedAt: m.CreatedAt,
	}
}

// reachable are the digests the tagged manifests of the image reach, and
// tagged the digests a tag names.
func (im *image) reachable() (tagged, reached map[string]struct{}) {
	tagged, reached = map[string]struct{}{}, map[string]struct{}{}
	for _, t := range im.tags {
		tagged[t.Digest] = struct{}{}
		for d := range im.byDigest[t.Digest].Blobs {
			reached[d] = struct{}{}
		}
	}
	return tagged, reached
}

// collect adds the image's identities to s: every tag, then every manifest
// that no tag names and no tagged manifest reaches.
func (im *image) collect(s *snapshot) {
	tagged, reached := im.reachable()
	for _, t := range im.tags {
		c := im.tagCandidate(t)
		s.candidates = append(s.candidates, c)
		s.digests[c.Key()] = t.Digest
	}
	for d := range reached {
		s.held[engine.OCIBlob(hexOf(d), 0, time.Time{}).Key] = struct{}{}
	}
	for _, m := range im.manifests {
		_, isTagged := tagged[m.Digest]
		_, isReached := reached[m.Digest]
		if isTagged || isReached {
			continue
		}
		s.candidates = append(s.candidates, im.manifestCandidate(m))
	}
}

func isManifest(identity string) bool { return strings.Contains(identity, DigestPrefix) }

// tagOf is the tag of an "image:tag" identity. A manifest identity has none
// and answers whole.
func tagOf(identity string) string {
	if isManifest(identity) {
		return identity
	}
	return identity[strings.LastIndex(identity, ":")+1:]
}

// PinnedBy returns the keeps of this type. For a tag, in the Java order: a deployment (joined on the bare image name), a Dockerfile on main,
// a workspace launch, a project launch, a runner image a target is pinned to
// or runs (qits-4786; these four on the full name "<repository>/<image>"),
// an image a node has, by this tag or by the digest it names (qits-5958),
// the tag "latest", the image's highest calver tag.
//
// A manifest is an identity only while no tag reaches it. It stays when a
// container on a target uses it by digest (qits-5448), and so does what such
// an index names. Its config and layers stay with it, as those of any manifest.
// A pin of the runner images by digest keeps no tag: the tag may go, the image
// still pulls by digest. A digest of the nodes keeps every tag that names it, in
// every repository: a node tells one name of an image that has several.
func (a *Adapter) PinnedBy(_ context.Context, candidates []engine.Candidate, p *pins.Pins) (engine.Pinned, error) {
	a.pins = p
	newest := map[string]string{}
	for _, c := range candidates {
		if !c.Released {
			continue
		}
		tag := tagOf(c.Identity)
		if held, ok := newest[c.Group]; !ok || compareCalver(tag, held) > 0 {
			newest[c.Group] = tag
		}
	}
	// The manifests in use, and the footprint of each: of an index that is its
	// children too. Only manifests are looked up in it.
	inUse := map[string]string{}
	for _, c := range candidates {
		at := strings.LastIndex(c.Identity, DigestPrefix)
		if at < 0 {
			continue
		}
		rule := cmp.Or(p.PinsDigest(c.Group, c.Identity[at+1:]), p.PinsNodeDigest(c.Identity[at+1:]))
		if rule == "" {
			continue
		}
		for _, b := range c.Blobs {
			if at := c.Group + DigestPrefix + b.ID; inUse[at] != pins.ByDigestInUse {
				inUse[at] = rule
			}
		}
	}
	return func(c engine.Candidate) string {
		if at := strings.LastIndex(c.Identity, DigestPrefix); at >= 0 {
			return inUse[c.Group+c.Identity[at:]]
		}
		colon := strings.LastIndex(c.Identity, ":")
		if colon < 0 {
			return ""
		}
		image, tag := c.Identity[:colon], c.Identity[colon+1:]
		if rule := p.PinsImageTag(image, tag); rule != "" {
			return rule
		}
		full := group(c.Repository, image)
		if rule := p.PinsManifestImage(full, tag); rule != "" {
			return rule
		}
		if rule := p.PinsWorkspaceLaunchImage(full, tag); rule != "" {
			return rule
		}
		if rule := p.PinsProjectLaunchImage(full, tag); rule != "" {
			return rule
		}
		if rule := p.PinsRunnerImage(full, tag); rule != "" {
			return rule
		}
		if rule := p.PinsNodeImage(full, tag); rule != "" {
			return rule
		}
		if a.seen != nil {
			if rule := p.PinsNodeDigest(a.seen.digests[c.Key()]); rule != "" {
				return rule
			}
		}
		if tag == Latest {
			return KeptLatest
		}
		if held, ok := newest[c.Group]; ok && held == tag {
			return KeptNewest
		}
		return ""
	}, nil
}

// Less orders by the calver of the tag, oldest first, then by identity
// (byAge). Only releases are ordered with it.
func (a *Adapter) Less(x, y engine.Candidate) bool {
	if c := compareCalver(tagOf(x.Identity), tagOf(y.Identity)); c != 0 {
		return c < 0
	}
	return x.Identity < y.Identity
}

// compareCalver is BY_CALVER: two calver versions compare by their three
// numbers; a text that is no calver sorts below every calver; two such
// texts compare as texts.
func compareCalver(left, right string) int {
	l, r := calver.MatchString(left), calver.MatchString(right)
	if !l || !r {
		switch {
		case l == r:
			return strings.Compare(left, right)
		case l:
			return 1
		default:
			return -1
		}
	}
	lp, rp := strings.Split(left, "."), strings.Split(right, ".")
	for i := range lp {
		if c := compareNumber(lp[i], rp[i]); c != 0 {
			return c
		}
	}
	return 0
}

// compareNumber compares two texts of digits as numbers, of any length.
func compareNumber(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// outcome is what became of one dead identity.
type outcome int

const (
	pending  outcome = iota // sent to the store, no answer (the call failed)
	deleted                 // gone
	withheld                // left whole for the next run
	failed                  // an error line was written
	kept                    // the store kept it; nothing to say
)

// Delete removes the dead tags and the dead manifests with ONE call of the
// store's Collect, which also sweeps the blobs nothing names any more. It
// runs also when nothing is dead: it then only sweeps.
//
// Before the call it reads every dead identity again. Gone: an error line.
// Young, or a tag that names another digest than the plan saw: withheld.
// The store checks each tag once more under its lock (TagDigests), so a
// push between this read and the removal keeps its tag.
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	if a.pins == nil || !a.pins.Complete() {
		return applied, ErrNoPins
	}
	g, err := oci.For(a.d)
	if err != nil {
		return applied, err
	}

	// Tags first, then manifests, each in plan order (Java's order).
	var order []int
	for i, dead := range plan.Dead {
		if !isManifest(dead.Identity.Identity) {
			order = append(order, i)
		}
	}
	for i, dead := range plan.Dead {
		if isManifest(dead.Identity.Identity) {
			order = append(order, i)
		}
	}

	images := map[string]*image{}
	fresh := func(repository, name string) (*image, error) {
		key := group(repository, name)
		if im, ok := images[key]; ok {
			return im, nil
		}
		im, err := readImage(ctx, g, repository, name)
		if err == nil {
			images[key] = im
		}
		return im, err
	}

	results := make(map[int]outcome, len(order))
	fail := func(i int, message string) {
		applied.Errors = append(applied.Errors, plan.Dead[i].Identity.Identity+": "+message)
		results[i] = failed
	}
	collection := oci.Collection{Grace: grace.Period, TagDigests: map[oci.TagRef]string{}}
	sentTags, sentManifests := map[oci.TagRef]int{}, map[oci.ManifestRef]int{}

	for _, i := range order {
		dead := plan.Dead[i].Identity
		if !isManifest(dead.Identity) {
			// An image name has no colon, so the last one starts the tag.
			colon := strings.LastIndex(dead.Identity, ":")
			if colon < 0 {
				fail(i, "not a tag identity")
				continue
			}
			name, tag := dead.Identity[:colon], dead.Identity[colon+1:]
			im, err := fresh(dead.Repository, name)
			if err != nil {
				fail(i, err.Error())
				continue
			}
			row, found := findTag(im, tag)
			if !found {
				fail(i, goneSincePlanning)
				applied.AlreadyGone++
				continue
			}
			// A tag that moved since the plan is a new push: no pin can
			// name it yet. The plan judged another image under this name.
			if a.seen != nil {
				if planned, ok := a.seen.digests[engine.Key{Repository: dead.Repository, Identity: dead.Identity}]; ok && planned != row.Digest {
					results[i] = withheld
					continue
				}
			}
			now := im.tagCandidate(row)
			// Deleting a tag removes only the tag pointer, never its manifest or
			// blobs. Check only the tag's own stamp (max(t.UpdatedAt, m.CreatedAt)):
			// checking now.Blobs would read oci_manifest.pushed_at, which resets on
			// every re-push of an identical digest under a newer tag and permanently
			// withholds older tags pointing to that digest.
			if grace.Young(now.StampedAt) {
				results[i] = withheld
				continue
			}
			ref := oci.TagRef{Repository: dead.Repository, Image: name, Tag: tag}
			collection.Tags = append(collection.Tags, ref)
			collection.TagDigests[ref] = row.Digest
			sentTags[ref] = i
			continue
		}
		at := strings.LastIndex(dead.Identity, DigestPrefix)
		name, hex := dead.Identity[:at], dead.Identity[at+len(DigestPrefix):]
		im, err := fresh(dead.Repository, name)
		if err != nil {
			fail(i, err.Error())
			continue
		}
		row, found := im.byDigest["sha256:"+hex]
		if !found {
			fail(i, "no such manifest "+name+DigestPrefix+hex+goneAtCollect)
			applied.AlreadyGone++
			continue
		}
		now := im.manifestCandidate(row)
		if grace.Holds(now.StampedAt, now.Blobs) {
			results[i] = withheld
			continue
		}
		if len(row.Tags) > 0 {
			fail(i, "refusing to collect "+name+DigestPrefix+hex+" — the "+row.Tags[0]+stillTagged)
			continue
		}
		ref := oci.ManifestRef{Repository: dead.Repository, Image: name, Digest: row.Digest}
		collection.Manifests = append(collection.Manifests, ref)
		sentManifests[ref] = i
	}

	collected, collectErr := g.Collect(ctx, collection)

	for _, ref := range collected.Tags {
		if i, ok := sentTags[ref]; ok {
			results[i] = deleted
		}
	}
	for _, ref := range collected.Manifests {
		if i, ok := sentManifests[ref]; ok {
			results[i] = deleted
		}
	}
	for _, k := range collected.Kept {
		switch {
		case k.Tag != nil:
			i, ok := sentTags[*k.Tag]
			if !ok {
				continue
			}
			switch k.Reason {
			case oci.KeptTagMoved, oci.KeptTagYoung:
				results[i] = withheld
			case "no such tag in the store":
				fail(i, "no such tag "+k.Tag.Image+":"+k.Tag.Tag+goneAtCollect)
				applied.AlreadyGone++
			default:
				fail(i, k.Reason)
			}
		case k.Manifest != nil:
			i, ok := sentManifests[*k.Manifest]
			if !ok {
				continue
			}
			spelled := k.Manifest.Image + "@" + k.Manifest.Digest
			tag, tagged := strings.CutPrefix(k.Reason, "the tag ")
			tag, stillNames := strings.CutSuffix(tag, " still names it")
			switch {
			case k.Reason == "no such manifest in the store":
				fail(i, "no such manifest "+spelled+goneAtCollect)
				applied.AlreadyGone++
			case tagged && stillNames:
				fail(i, "refusing to collect "+spelled+" — the "+tag+stillTagged)
			case strings.HasPrefix(k.Reason, "the index "):
				// An index of the image still names it (the index was
				// withheld, or is new). It goes in the run after the index.
				results[i] = kept
				applied.StillReferenced++
			case k.Reason == "pushed within the grace period":
				results[i] = withheld
			default:
				fail(i, k.Reason)
			}
		}
	}
	for _, i := range order {
		switch results[i] {
		case deleted:
			applied.Deleted = append(applied.Deleted, plan.Dead[i].Identity)
		case withheld:
			applied.Withheld = append(applied.Withheld, plan.Dead[i].Identity)
		}
	}
	for _, b := range collected.Blobs {
		applied.Freed = append(applied.Freed, engine.OCIBlob(hexOf(b.Digest), b.SizeBytes, time.Time{}))
	}
	applied.Warnings = warningsOf(collected.Broken)
	return applied, collectErr
}

// warningsOf makes one warning per manifest the store's sweep could not read.
func warningsOf(broken []oci.BrokenManifest) []engine.Warning {
	out := []engine.Warning{}
	for _, b := range broken {
		repository, image, _ := strings.Cut(b.Name, "/")
		action := "kept, because " + b.KeptBecause
		if b.Removed {
			action = "its revision link was removed: no tag, index, pin or young push keeps it, and it cannot be served"
		}
		out = append(out, engine.Warning{
			Type: repositories.OCIImages.Wire(), Repository: repository, Identity: image + "@" + b.Digest,
			Problem: "the manifest cannot be read: " + b.Problem,
			Action:  action + "; every blob of " + b.Name + " is kept this run",
		})
	}
	return out
}

func findTag(im *image, tag string) (oci.Tag, bool) {
	for _, t := range im.tags {
		if t.Tag == tag {
			return t, true
		}
	}
	return oci.Tag{}, false
}
