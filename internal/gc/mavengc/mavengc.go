// Package mavengc is the garbage collection adapter of the Maven
// repositories (MavenPackagesGcAdapter and MavenKeepClosure;
// java-surface.md, sections 17.2.3 and 17.3.1).
//
// An identity is a coordinate, not a file: every stored file of one version
// is one identity, groupId:artifactId:version, because half a version is a
// broken resolve. The files of a timestamped snapshot build are their own
// identity (1.0.1-20260802.123456-3); the other files of a -SNAPSHOT
// directory are the identity 1.0.1-SNAPSHOT. A file whose path is not
// <group>/<artifact>/<version>/<file> is its own identity under its path,
// and is never collected.
//
// What is kept, in this order:
//
//  1. a coordinate a pom on some repository's main names (maintenance pin);
//  2. a coordinate the keep closure reaches (closure.go);
//  3. a path this layout cannot read;
//  4. the newest deployable set of every snapshot line: maven-metadata.xml
//     is computed from the stored files and points at it;
//
// and then, by the engine, the newest two releases of every artifact.
//
// A coordinate whose pom, SBOM or jar cannot be read is broken. When the
// closure reaches it, its own closure is unknown: every Maven identity is
// kept that run, the walk still names every broken coordinate, and each is
// a warning. A broken coordinate that nothing keeps is collected as dead,
// and is a warning too. A partial closure is never a deletion.
package mavengc

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
)

// Strategy is the Java class name. It is on the wire.
const Strategy = "MavenPackagesGcStrategy"

// Note is the strategy's note in the reports. It is on the wire.
const Note = "maven-packages keeps a release while something kept still needs it: a manifest pin on some" +
	" repository's main, the closure of the kept set (every hosted coordinate named by a" +
	" kept coordinate's SBOM, its parent pom or imported BOMs, the deployment artifact its" +
	" jar's Quarkus extension descriptor names, and — for a coordinate with no SBOM — its" +
	" non-test pom dependencies), or the last 2 releases per artifact." +
	" Everything else, releases included, goes at the window; the newest deployable set of" +
	" every snapshot line is kept structurally. If the closure cannot be completed — a pom," +
	" SBOM or jar unreadable, a version unresolvable — nothing maven is collected that run," +
	" and every line says why; each broken coordinate is listed under warnings, also one" +
	" that nothing keeps and that is collected. See MavenPackagesGcAdapter."

// The type's own rule sentences. They are on the wire.
const (
	// KeptResolvableSnapshot keeps the newest set of a snapshot line.
	KeptResolvableSnapshot = "the newest deployable set of this snapshot version — what the derived maven-metadata.xml" +
		" resolves to, so a resolver would 404 without it"
	// KeptUnreadablePath keeps a file whose path this layout cannot read.
	KeptUnreadablePath = "this path is not <group>/<artifact>/<version>/<file>, so this adapter cannot say which" +
		" coordinate it belongs to — and a file it cannot name is one it cannot collect without" +
		" risking half a version"
)

// FailClosed is the rule of every Maven identity on a run whose closure
// could not be completed.
func FailClosed(coordinate, reason string) string {
	return "maven collects nothing this run: the keep closure could not be completed at " + coordinate +
		" — " + reason + ". A partial closure is never a deletion, so every maven identity is kept"
}

// Java's sentences of a delete that did not happen.
const (
	goneSincePlanning = "no such coordinate — the store moved since planning"
	leftWhole         = " — the coordinate was left whole, every file of it still a row"
)

// Adapter implements engine.Adapter for the MAVEN_PACKAGES type. Make one
// per run: it remembers the files it listed, so the plan is judged against
// one listing.
type Adapter struct {
	d *app.Deps
	s settings.Settings
	// units are the coordinates of the last Enumerate.
	units map[engine.Key]*unit
	// beforeDelete is nil outside tests. A test moves the store with it
	// between the adapter's last read and its delete.
	beforeDelete func(repository string, paths []string)
	// foreign is set only in a run of the migration (migrating.go).
	foreign *engine.Foreign
	// warnings are the broken coordinates of the last PinnedBy, and
	// read what it read.
	warnings []engine.Warning
	read     *storeDocuments
}

// Warnings are the broken coordinates the last PinnedBy found (engine.Warner).
func (a *Adapter) Warnings() []engine.Warning { return a.warnings }

// Probe names the dead coordinates whose documents are broken
// (engine.Prober). They go all the same.
func (a *Adapter) Probe(_ context.Context, dead []engine.Dead) []engine.Warning {
	out := []engine.Warning{}
	if a.read == nil || a.foreign != nil {
		return out
	}
	for _, d := range dead {
		if u := a.units[engine.Key{Repository: d.Repository, Identity: d.Identity.Identity}]; u == nil || !u.parsed {
			continue
		}
		if reason := Probe(a.read, d.Identity.Identity); reason != "" {
			out = append(out, engine.Warning{
				Type: repositories.MavenPackages.Wire(), Repository: d.Repository, Identity: d.Identity.Identity,
				Problem: reason, Action: engine.CollectedBroken,
			})
		}
	}
	return out
}

// New returns the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

// Type is repositories.MavenPackages.
func (a *Adapter) Type() repositories.Type { return repositories.MavenPackages }

// unit is one coordinate: the stored files that are one identity.
type unit struct {
	repository, identity, group string
	// parsed is false for a path the layout cannot read. groupID and
	// artifactID are then empty.
	parsed              bool
	groupID, artifactID string
	released            bool
	// files are sorted by path.
	files        []maven.File
	lastAccessAt time.Time
	stampedAt    time.Time
}

func (u *unit) add(f maven.File) {
	u.files = append(u.files, f)
	access := f.StoredAt
	if f.AccessedAt != nil && f.AccessedAt.After(access) {
		access = *f.AccessedAt
	}
	// The NEWEST read of any file: reading the pom is resolving the
	// version, so one warm file keeps the set whole.
	if u.lastAccessAt.Before(access) {
		u.lastAccessAt = access
	}
	// The stamp is the newest file's: one file deployed a minute ago makes
	// the whole set young.
	if u.stampedAt.Before(f.StoredAt) {
		u.stampedAt = f.StoredAt
	}
}

func (u *unit) blobs() []engine.Blob {
	out := make([]engine.Blob, 0, len(u.files))
	for _, f := range u.files {
		out = append(out, engine.FileBlob(f.VolumePath, f.SHA256, f.SizeBytes, f.StoredAt))
	}
	return out
}

func (u *unit) paths() []string {
	out := make([]string, 0, len(u.files))
	for _, f := range u.files {
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out
}

func (u *unit) candidate() engine.Candidate {
	return engine.Candidate{
		Repository: u.repository, Identity: u.identity, Group: u.group, Released: u.released,
		LastAccessAt: u.lastAccessAt, Blobs: u.blobs(), StampedAt: u.stampedAt,
	}
}

// snapshotTail is the rest of a timestamped snapshot file name, after
// "<artifact>-<base version>-". It is the Java layout's pattern.
var snapshotTail = regexp.MustCompile(`^(\d{8}\.\d{6})-(\d+)(?:-(.+))?\.([A-Za-z0-9]+)$`)

// identityOf returns the coordinate a client names this file's set by.
//
// The family's ParseTimestampedSnapshot answers "not a timestamped file"
// for a build number that does not fit an int. The Java service fails on
// such a name, and with it the whole type's plan. This returns an error
// then: folding that file into the literal -SNAPSHOT set would be a guess.
func identityOf(p maven.ArtifactPath) (string, error) {
	coordinate := p.GroupID + ":" + p.ArtifactID + ":"
	if !maven.IsSnapshotVersion(p.Version) {
		return coordinate + p.Version, nil
	}
	base := strings.TrimSuffix(p.Version, "-SNAPSHOT")
	if timestamped, ok := maven.ParseTimestampedSnapshot(p.ArtifactID, p.Version, p.File); ok {
		return coordinate + timestamped.Value(base), nil
	}
	if tail, has := strings.CutPrefix(p.File, p.ArtifactID+"-"+base+"-"); has && !strings.ContainsAny(tail, "\n\r\u0085  ") {
		if snapshotTail.MatchString(tail) {
			return "", fmt.Errorf("the snapshot file %s has a build number that is not a 32-bit number; maven collects nothing while it is stored", p.Path)
		}
	}
	return coordinate + p.Version, nil
}

// groupOf is what the "newest 2 releases" rule counts within: the artifact
// for a release, the version line for a snapshot. The two never collide: a
// version directory that ends with -SNAPSHOT separates them.
func groupOf(repository string, p maven.ArtifactPath) string {
	artifact := repository + "/" + p.GroupID + ":" + p.ArtifactID
	if maven.IsSnapshotVersion(p.Version) {
		return artifact + ":" + p.Version
	}
	return artifact
}

// versionOf is the version part of group:artifact:version. A raw path is
// returned whole.
func versionOf(identity string) string {
	return identity[strings.LastIndexByte(identity, ':')+1:]
}

// fold makes coordinates of the files of one repository. The result is in
// the order of each coordinate's first file.
func fold(repository string, files []maven.File) ([]*unit, error) {
	sorted := append([]maven.File{}, files...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	byIdentity := map[string]*unit{}
	var units []*unit
	for _, f := range sorted {
		// The path is parsed here, with the Java layout's rule, and not
		// read from the file's stored coordinates.
		parsed, ok := maven.ParsePath(f.Path)
		identity, group := f.Path, repository
		if ok {
			var err error
			if identity, err = identityOf(parsed); err != nil {
				return nil, err
			}
			group = groupOf(repository, parsed)
		}
		u := byIdentity[identity]
		if u == nil {
			u = &unit{repository: repository, identity: identity, group: group}
			byIdentity[identity] = u
			units = append(units, u)
		}
		u.parsed, u.groupID, u.artifactID = ok, parsed.GroupID, parsed.ArtifactID
		u.released = ok && !maven.IsSnapshotVersion(parsed.Version)
		u.add(f)
	}
	return units, nil
}

// Enumerate lists one candidate per stored coordinate of every Maven
// repository. Only repositories of the type MAVEN_PACKAGES are read.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	out := []engine.Candidate{}
	a.units = map[engine.Key]*unit{}
	for _, repository := range rows {
		if repository.Type != repositories.MavenPackages.Key {
			continue
		}
		files, err := maven.ListFiles(ctx, a.d.DB, repository.Name)
		if err != nil {
			return nil, err
		}
		units, err := fold(repository.Name, files)
		if err != nil {
			return nil, err
		}
		for _, u := range units {
			a.units[engine.Key{Repository: u.repository, Identity: u.identity}] = u
			out = append(out, u.candidate())
		}
	}
	return out, nil
}

// unreadable: the candidate is a file whose path the layout could not
// parse. Its group is the repository name.
func unreadable(c engine.Candidate) bool { return c.Group == c.Repository }

// moreRecentSnapshot orders two snapshot coordinates of one line, as a
// resolver is sent to them: a literal -SNAPSHOT coordinate is below every
// timestamped one; timestamped ones compare by their stamp, then by the
// build number AS A NUMBER (build 10 is after build 9). It returns <0, 0, >0.
func moreRecentSnapshot(a, b string) int {
	literal := func(identity string) int {
		if strings.HasSuffix(identity, "-SNAPSHOT") {
			return 0
		}
		return 1
	}
	if c := literal(a) - literal(b); c != 0 {
		return c
	}
	stamp := func(identity string) (string, int64) {
		version := versionOf(identity)
		dash := strings.LastIndexByte(version, '-')
		if dash < 0 {
			return version, 0
		}
		build, err := strconv.ParseInt(version[dash+1:], 10, 64)
		if err != nil {
			build = 0
		}
		return version[:dash], build
	}
	aStamp, aBuild := stamp(a)
	bStamp, bBuild := stamp(b)
	if c := compareUTF16(aStamp, bStamp); c != 0 {
		return c
	}
	switch {
	case aBuild < bBuild:
		return -1
	case aBuild > bBuild:
		return 1
	}
	return 0
}

// PinnedBy returns the type's keeps: the maintenance pin, the closure, a
// path the layout cannot read, and the newest set of every snapshot line.
// The engine asks for the newest two releases after this.
//
// The closure is computed once, here, over the candidates of the run. Its
// seeds are the snapshot sets kept below, the engine's own newest releases
// (engine.LastReleases, so the seeds and the engine's rule are one answer)
// and every pinned coordinate.
func (a *Adapter) PinnedBy(ctx context.Context, candidates []engine.Candidate, p *pins.Pins) (engine.Pinned, error) {
	if a.units == nil {
		// PinnedBy before Enumerate: read the files now. The candidates
		// given stay the ones that are judged.
		if _, err := a.Enumerate(ctx); err != nil {
			return nil, err
		}
	}
	if err := orderable(candidates); err != nil {
		return nil, err
	}
	newestPerLine := map[string]string{}
	hosted := map[string]struct{}{}
	var hostedInOrder []string
	for _, c := range candidates {
		// An unreadable path is no coordinate, so nothing can reach it.
		if !unreadable(c) {
			if _, has := hosted[c.Identity]; !has {
				hosted[c.Identity] = struct{}{}
				hostedInOrder = append(hostedInOrder, c.Identity)
			}
		}
		// A snapshot line is a group whose version directory ends with
		// -SNAPSHOT: the layout's own rule.
		if !strings.HasSuffix(c.Group, "-SNAPSHOT") {
			continue
		}
		if held, has := newestPerLine[c.Group]; !has || moreRecentSnapshot(held, c.Identity) < 0 {
			newestPerLine[c.Group] = c.Identity
		}
	}

	belt := map[string]struct{}{}
	for i := range engine.LastReleases(candidates, a.Less) {
		belt[candidates[i].Identity] = struct{}{}
	}
	seeds := map[string]struct{}{}
	for _, identity := range newestPerLine {
		seeds[identity] = struct{}{}
	}
	for identity := range belt {
		seeds[identity] = struct{}{}
	}
	for _, coordinate := range hostedInOrder {
		if p.PinsMavenCoordinate(coordinate) != "" {
			seeds[coordinate] = struct{}{}
		}
	}

	documents, err := a.documents(ctx, candidates)
	if err != nil {
		return nil, err
	}
	closed, incomplete := From(seeds, hosted, documents)
	a.read, a.warnings = documents, nil
	if err := ctx.Err(); err != nil {
		return nil, err // a cancelled read is no finding about the store
	}
	if err := documents.migration.failed(); err != nil {
		// The old store could not be read: nothing is known about the type.
		return nil, err
	}

	if incomplete == nil && len(closed.Broken) > 0 {
		incomplete = &closed.Broken[0].Incomplete
		a.warnings = warningsOf(candidates, closed.Broken)
	} else if incomplete != nil {
		a.warnings = []engine.Warning{{
			Type: repositories.MavenPackages.Wire(), Identity: incomplete.Coordinate,
			Problem: incomplete.Reason, Action: engine.KeptWholeType(repositories.MavenPackages.Wire()),
		}}
	}
	if incomplete != nil {
		everything := FailClosed(incomplete.Coordinate, incomplete.Reason)
		return func(c engine.Candidate) string {
			if byManifest := p.PinsMavenCoordinate(c.Identity); byManifest != "" {
				return byManifest
			}
			if unreadable(c) {
				return KeptUnreadablePath
			}
			if newest, has := newestPerLine[c.Group]; has && c.Identity == newest {
				return KeptResolvableSnapshot
			}
			return everything
		}, nil
	}

	keeps := func(c engine.Candidate) string {
		if byManifest := p.PinsMavenCoordinate(c.Identity); byManifest != "" {
			return byManifest
		}
		if byClosure, has := closed.Reached[c.Identity]; has {
			return byClosure
		}
		if unreadable(c) {
			return KeptUnreadablePath
		}
		if newest, has := newestPerLine[c.Group]; has && c.Identity == newest {
			return KeptResolvableSnapshot
		}
		return ""
	}
	if len(closed.DeadEnds) == 0 {
		return keeps, nil
	}
	// A dead end is always kept by something: an edge reached it, or it is
	// a seed. Its line carries the note. When only the engine's rule of the
	// newest releases keeps it, this returns that sentence itself, so the
	// note has a line to stand on.
	return func(c engine.Candidate) string {
		rule := keeps(c)
		if _, dead := closed.DeadEnds[c.Identity]; !dead {
			return rule
		}
		if _, belted := belt[c.Identity]; rule == "" && belted {
			rule = engine.KeptRelease
		}
		if rule == "" {
			return ""
		}
		return rule + "; " + NotXML
	}, nil
}

// warningsOf makes one warning per broken place of the walk.
func warningsOf(candidates []engine.Candidate, broken []Broken) []engine.Warning {
	repositoryOf := map[string]string{}
	for _, c := range candidates {
		if _, has := repositoryOf[c.Identity]; !has {
			repositoryOf[c.Identity] = c.Repository
		}
	}
	out := []engine.Warning{}
	for _, b := range broken {
		problem := b.Reason
		if b.Coordinate != b.Referrer {
			problem = b.Coordinate + ", which " + b.Referrer + " builds on: " + b.Reason
		}
		out = append(out, engine.Warning{
			Type: repositories.MavenPackages.Wire(), Repository: repositoryOf[b.Referrer], Identity: b.Referrer,
			Problem: problem, Action: engine.KeptWholeType(repositories.MavenPackages.Wire()),
		})
	}
	return out
}

// orderable refuses a release version the Java version order fails on,
// when that version must be compared (its artifact has another release).
//
// The family's CompareVersions differs from MavenVersionOrder in two
// places: it compares a number too long for 64 bits (Java fails), and it
// takes only ASCII digits as a number (Java takes every Unicode digit). In
// both, the Java service's plan for the type fails and nothing dies, or the
// newest two are others than here. So nothing is collected while such a
// version is stored.
func orderable(candidates []engine.Candidate) error {
	releases := map[string]int{}
	for _, c := range candidates {
		if c.Released {
			releases[c.Group]++
		}
	}
	for _, c := range candidates {
		if !c.Released || releases[c.Group] < 2 {
			continue
		}
		main, _, _ := strings.Cut(versionOf(c.Identity), "-")
		for _, r := range main {
			if r > unicode.MaxASCII && unicode.IsDigit(r) {
				return fmt.Errorf("the version of %s has a digit that is not 0-9; this port does not order it as the Java service does, so maven collects nothing while it is stored", c.Identity)
			}
		}
		tokens := strings.Split(main, ".")
		numeric := main != ""
		for _, token := range tokens {
			if token == "" || strings.Trim(token, "0123456789") != "" {
				// Not dotted numbers: both orders sort the version last
				// and parse no number of it. ("1." is a close call
				// between them, and has no number to overflow.)
				numeric = false
			}
		}
		const maxLong = "9223372036854775807"
		for _, token := range tokens {
			digits := strings.TrimLeft(token, "0")
			if numeric && (len(digits) > len(maxLong) || (len(digits) == len(maxLong) && digits > maxLong)) {
				return fmt.Errorf("the version of %s has a number that does not fit 64 bits; the Java service fails on it, so maven collects nothing while it is stored", c.Identity)
			}
		}
	}
	return nil
}

// Less orders two coordinates, oldest release first, by Maven's version
// order as the Java service has it (maven.CompareVersions). A version it
// cannot order sorts LAST: it takes one of the two newest places. That
// keeps more, not less. Ties compare by identity.
func (a *Adapter) Less(left, right engine.Candidate) bool {
	if c := maven.CompareVersions(versionOf(left.Identity), versionOf(right.Identity)); c != 0 {
		return c < 0
	}
	return compareUTF16(left.Identity, right.Identity) < 0
}

// stored names one stored file to read.
type stored struct {
	repository, path, sha256 string
}

// storeDocuments is the closure's view of the store: the pom, the main jar
// and the SBOM of each coordinate, found once per plan and read only when
// the walk reaches the coordinate.
type storeDocuments struct {
	ctx         context.Context
	d           *app.Deps
	poms, jars  map[string]stored
	sboms       map[string]sbom.Entry
	sbomsFailed error
	// The migration (migrating.go): nil outside it.
	migration *migration
}

// documents finds the pom and the main jar of every candidate, and every
// Maven SBOM. The pom is the file a client resolves for the coordinate:
// <artifactId>-<version>.pom, with the timestamped value for a timestamped
// snapshot. A pom or jar with a classifier does not count.
func (a *Adapter) documents(ctx context.Context, candidates []engine.Candidate) (*storeDocuments, error) {
	docs := &storeDocuments{ctx: ctx, d: a.d, poms: map[string]stored{}, jars: map[string]stored{}, sboms: map[string]sbom.Entry{}}
	docs.migration = a.migrationOf(candidates)
	for _, c := range candidates {
		if u := a.units[c.Key()]; u != nil {
			docs.index(u)
		}
	}
	if err := docs.loadSBOMs(); err != nil {
		return nil, err
	}
	return docs, nil
}

// index notes where the pom and the main jar of one coordinate are.
func (s *storeDocuments) index(u *unit) {
	if !u.parsed {
		return
	}
	stem := u.artifactID + "-" + versionOf(u.identity)
	for _, f := range u.files {
		at := stored{repository: u.repository, path: f.Path, sha256: f.SHA256}
		switch f.Name {
		case stem + ".pom":
			if _, has := s.poms[u.identity]; !has {
				s.poms[u.identity] = at
			}
		case stem + ".jar":
			if _, has := s.jars[u.identity]; !has {
				s.jars[u.identity] = at
			}
		}
	}
}

// loadSBOMs lists every Maven SBOM. The SBOM of a coordinate is the "maven"
// document named groupId:artifactId at the coordinate's version, in any
// SBOM repository.
func (s *storeDocuments) loadSBOMs() error {
	rows, err := s.d.Queries().ListRepositories(s.ctx)
	if err != nil {
		return err
	}
	for _, repository := range rows {
		if repository.Type != repositories.SBOMs.Key {
			continue
		}
		entries, err := sbom.List(s.ctx, s.d.DB, repository.Name)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.PackageType != "maven" {
				continue
			}
			if _, has := s.sboms[e.PackageName+":"+e.Version]; !has {
				s.sboms[e.PackageName+":"+e.Version] = e
			}
		}
	}
	return nil
}

// readWhole reads a document, MaxDocumentBytes at most. A longer one is an
// error: it is not a document this rule understands.
func readWhole(f *os.File, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, MaxDocumentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxDocumentBytes {
		return nil, fmt.Errorf("blob %s is larger than %d bytes", name, MaxDocumentBytes)
	}
	return data, nil
}

// Pom reads the coordinate's pom. Reading does not count as an access.
func (s *storeDocuments) Pom(coordinate string) ([]byte, bool, error) {
	if err := s.complete(coordinate); err != nil {
		return nil, true, err
	}
	at, has := s.poms[coordinate]
	if !has {
		return nil, false, nil
	}
	f, err := maven.Open(s.ctx, s.d, at.repository, at.path)
	if err != nil {
		return nil, true, err
	}
	defer f.Close()
	data, err := readWhole(f, at.sha256)
	return data, true, err
}

// SBOM reads the coordinate's stored SBOM.
func (s *storeDocuments) SBOM(coordinate string) ([]byte, bool, error) {
	if err := s.complete(coordinate); err != nil {
		return nil, true, err
	}
	entry, has := s.sboms[coordinate]
	if !has {
		return nil, false, nil
	}
	f, err := sbom.Open(s.d, entry)
	if err != nil {
		return nil, true, err
	}
	defer f.Close()
	data, err := readWhole(f, entry.SHA256)
	return data, true, err
}

// Descriptor reads the Quarkus extension descriptor out of the coordinate's
// main jar. The jar is read from its file as a zip; it is never held in
// memory.
//
// Bytes that are not a zip are "no descriptor", not an error: nothing could
// load an extension from them. The Java service reads the jar as a stream
// of entries; this reads the zip's directory. Where the two could differ,
// the answer is an error, and the caller keeps everything:
//
//   - the file starts as a zip but its directory cannot be read (a jar cut
//     short): the Java service may still find the entry;
//   - the jar has the entry more than once.
func (s *storeDocuments) Descriptor(coordinate string) ([]byte, bool, error) {
	if err := s.complete(coordinate); err != nil {
		return nil, false, err
	}
	at, has := s.jars[coordinate]
	if !has {
		return nil, false, nil
	}
	f, err := maven.Open(s.ctx, s.d, at.repository, at.path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	jar, err := zip.NewReader(f, info.Size())
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		head := make([]byte, 4)
		if n, readErr := f.ReadAt(head, 0); readErr != nil && readErr != io.EOF {
			return nil, false, readErr
		} else if !bytes.Equal(head[:n], []byte("PK\x03\x04")) {
			// Not a zip from its first bytes on: no entry, for both readers.
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("the jar %s starts as a zip but cannot be read as one: %w", at.path, err)
	}
	var entry *zip.File
	for _, candidate := range jar.File {
		if candidate.Name != ExtensionDescriptor {
			continue
		}
		if entry != nil {
			return nil, false, fmt.Errorf("the jar %s has %s more than once", at.path, ExtensionDescriptor)
		}
		entry = candidate
	}
	if entry == nil {
		return nil, false, nil
	}
	content, err := entry.Open()
	if err != nil {
		return nil, false, err
	}
	defer content.Close()
	data, err := io.ReadAll(io.LimitReader(content, MaxDocumentBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > MaxDocumentBytes {
		return nil, false, fmt.Errorf("the %s in blob %s is larger than %d bytes", ExtensionDescriptor, at.sha256, MaxDocumentBytes)
	}
	return data, true, nil
}

// Delete removes the dead coordinates of the plan, each one whole: every
// file of it, its rows and its content-hash row, through maven.DeleteFiles
// (one transaction per coordinate).
//
// Each coordinate is built again from the rows right before: a coordinate
// that got a file since the plan is removed whole or not at all. One young
// file withholds the whole coordinate: deleting the old files and keeping
// the young one would leave the half version this type exists to prevent.
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		a.deleteOne(ctx, dead, grace, &applied)
	}
	return applied, nil
}

// current builds one coordinate again from the rows as they are now. nil
// when no file of it is left.
func (a *Adapter) current(ctx context.Context, key engine.Key) (*unit, error) {
	find := func(files []maven.File) (*unit, error) {
		units, err := fold(key.Repository, files)
		if err != nil {
			return nil, err
		}
		for _, u := range units {
			if u.identity == key.Identity {
				return u, nil
			}
		}
		return nil, nil
	}
	// The files of the one artifact are enough when the plan's listing
	// knows the coordinate. Else, and when that finds nothing, the whole
	// repository is read: "gone" is never said from the short listing alone.
	if known := a.units[key]; known != nil && known.parsed {
		files, err := maven.ListArtifactFiles(ctx, a.d.DB, key.Repository, known.groupID, known.artifactID)
		if err != nil {
			return nil, err
		}
		if u, err := find(files); err != nil || u != nil {
			return u, err
		}
	}
	files, err := maven.ListFiles(ctx, a.d.DB, key.Repository)
	if err != nil {
		return nil, err
	}
	return find(files)
}

func (a *Adapter) deleteOne(ctx context.Context, dead engine.Dead, grace engine.Grace, applied *engine.Applied) {
	identity := dead.Identity.Identity
	line := func(message string) { applied.Errors = append(applied.Errors, identity+": "+message) }
	u, err := a.current(ctx, engine.Key{Repository: dead.Repository, Identity: identity})
	if err != nil {
		line(err.Error())
		return
	}
	if u == nil {
		line(goneSincePlanning)
		applied.AlreadyGone++
		return
	}
	// Young when the newest file row is, or any file is: the stamps are
	// the fresh ones, of the rows read just now.
	blobs := u.blobs()
	if grace.Holds(u.stampedAt, blobs) {
		applied.Withheld = append(applied.Withheld, dead.Identity)
		return
	}
	paths := u.paths()
	// The content-hash row goes with the files, in the same transaction. Its
	// key is groupId:artifactId and the version: the identity, cut at its
	// last colon. A raw path has no such row.
	var hash *maven.HashKey
	if colon := strings.LastIndexByte(identity, ':'); colon >= 0 {
		hash = &maven.HashKey{Name: identity[:colon], Version: identity[colon+1:]}
	}
	if a.beforeDelete != nil {
		a.beforeDelete(dead.Repository, paths)
	}
	if err := maven.DeleteFiles(ctx, a.d, dead.Repository, paths, hash); err != nil {
		// DeleteFiles puts its own marker after Java's sentence of a path
		// that is gone; the report line has Java's sentence only.
		line(strings.TrimSuffix(err.Error(), ": "+maven.ErrMoved.Error()) + leftWhole)
		return
	}
	applied.Deleted = append(applied.Deleted, dead.Identity)
	applied.Freed = append(applied.Freed, blobs...)
}
