package backfill

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/daemonsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/docsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/gogc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/mavengc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/npmgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/ocigc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/sbomgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// The inventory of the old store: what the Java service holds, read from
// its list APIs, in the GC's spelling (engine.Foreign per type), and how to
// copy one item of it here (the families' Copy functions).
//
// What the Java service cannot list:
//   - Go modules: it has no list of modules. The names come from this
//     store, from the Go pins, and from the go.mod files of the versions
//     here. A pass after a copy finds the modules a copied go.mod requires.
//   - SBOMs: it has no list of packages. The names come from every artifact
//     of the other types, here or there (sbomgc.PackageOf).
//   - Go versions have no times there, so "read inside the window" never
//     keeps a Go version that is only there.

// listBytes caps one Java list answer. It is held in memory.
const listBytes = 64 << 20

// copier copies one item here: the family's Copy function.
type copier func(ctx context.Context, key engine.Key) (copied bool, bytes int64, err error)

// inventory is the old store, read once per pass.
type inventory struct {
	// foreign are the identities of the old store by type key.
	foreign map[string]*engine.Foreign
	// copy copies one identity of a type here, by type key.
	copy map[string]copier
	// ciBlobs are the blob ids of each CI repository there, by type key,
	// then repository.
	ciBlobs map[string]map[string][]string
	// failures has one sentence per list that could not be read. A type
	// with a failure is not complete in this pass.
	failures []string
}

// reader reads the Java lists of one pass.
type reader struct {
	d   *app.Deps
	who upstream.Caller
	inv *inventory
	// repos are this store's repositories by type key; the Java service
	// has the same seeded ones.
	repos map[string][]string
}

// readInventory reads the old store. p names the pinned Go modules; goPrefix
// is the prefix of the platform's own modules.
func readInventory(ctx context.Context, d *app.Deps, p *pins.Pins, goPrefix string) (*inventory, error) {
	rows, err := d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	r := &reader{d: d, who: upstream.Service(), repos: map[string][]string{},
		inv: &inventory{foreign: map[string]*engine.Foreign{}, copy: map[string]copier{}, ciBlobs: map[string]map[string][]string{}}}
	for _, row := range rows {
		r.repos[row.Type] = append(r.repos[row.Type], row.Name)
	}
	steps := []struct {
		t    repositories.Type
		read func(ctx context.Context) error
	}{
		{repositories.DaemonBinaries, r.daemons},
		{repositories.Docs, r.docs},
		{repositories.NPMPackages, r.npm},
		{repositories.MavenPackages, r.maven},
		{repositories.OCIImages, r.oci},
		{repositories.GoModules, func(ctx context.Context) error { return r.gomod(ctx, p, goPrefix) }},
	}
	for _, step := range steps {
		if err := step.read(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.fail(step.t, err)
		}
	}
	// The SBOMs last: their names come from the other types.
	if err := r.sboms(ctx, goPrefix); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r.fail(repositories.SBOMs, err)
	}
	for _, t := range []repositories.Type{repositories.CIBaselines, repositories.CIScreenshots, repositories.CIVideos} {
		if err := r.ci(ctx, t); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.fail(t, err)
		}
	}
	return r.inv, nil
}

// fail notes a list that could not be read, and forgets what was read of
// the type: half a list is never taken for the whole.
func (r *reader) fail(t repositories.Type, err error) {
	delete(r.inv.foreign, t.Key)
	delete(r.inv.copy, t.Key)
	delete(r.inv.ciBlobs, t.Key)
	r.inv.failures = append(r.inv.failures, "the old store's "+t.Wire()+" could not be listed: "+err.Error())
}

// list reads one Java list into v. A 404 is an empty list.
func (r *reader) list(ctx context.Context, path string, v any) error {
	err := r.d.Upstream.GetJSON(ctx, r.who, path, listBytes, v)
	if errors.Is(err, upstream.ErrNotFound) {
		return nil
	}
	return err
}

// apiPath is an explorer path of the Java service. Each name segment is
// escaped on its own, so a name with slashes keeps them.
func apiPath(repository string, parts ...string) string {
	out := "/artifacts/api/repositories/" + url.PathEscape(repository)
	for _, p := range parts {
		for _, seg := range strings.Split(p, "/") {
			out += "/" + url.PathEscape(seg)
		}
	}
	return out
}

// packagePath is the path segment of an npm package name. The Java gate
// takes a scoped name only as "@scope%2fname".
func packagePath(name string) string {
	if scope, rest, ok := strings.Cut(name, "/"); ok && strings.HasPrefix(scope, "@") {
		return "@" + url.PathEscape(scope[1:]) + "%2f" + url.PathEscape(rest)
	}
	return url.PathEscape(name)
}

// when parses a Java instant; zero when absent or unreadable.
func when(text string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}
	}
	return t
}

// lastRead is the later of the publish time and the last read, as the GC
// sets LastAccessAt.
func lastRead(published string, accessed *string) time.Time {
	t := when(published)
	if accessed != nil {
		if a := when(*accessed); a.After(t) {
			t = a
		}
	}
	return t
}

func (r *reader) add(t repositories.Type, c engine.Candidate) *engine.Foreign {
	f := r.inv.foreign[t.Key]
	if f == nil {
		f = &engine.Foreign{}
		r.inv.foreign[t.Key] = f
	}
	f.Candidates = append(f.Candidates, c)
	return f
}

// ensure makes the type known with no identities: the old store holds none.
func (r *reader) ensure(t repositories.Type) {
	if r.inv.foreign[t.Key] == nil {
		r.inv.foreign[t.Key] = &engine.Foreign{}
	}
}

func (r *reader) daemons(ctx context.Context) error {
	t := repositories.DaemonBinaries
	r.ensure(t)
	for _, repo := range r.repos[t.Key] {
		var names struct {
			Daemons []struct {
				Name string `json:"name"`
			} `json:"daemons"`
		}
		if err := r.list(ctx, apiPath(repo, "daemons"), &names); err != nil {
			return err
		}
		for _, n := range names.Daemons {
			var versions struct {
				Versions []struct {
					Version     string  `json:"version"`
					Digest      string  `json:"digest"`
					PublishedAt string  `json:"publishedAt"`
					AccessedAt  *string `json:"accessedAt"`
				} `json:"versions"`
			}
			if err := r.list(ctx, apiPath(repo, "daemons")+"/"+url.PathEscape(n.Name)+"/versions", &versions); err != nil {
				return err
			}
			for _, v := range versions.Versions {
				c := daemonsgc.Shell(repo, n.Name, v.Version, strings.TrimPrefix(v.Digest, "sha256:"))
				c.LastAccessAt = lastRead(v.PublishedAt, v.AccessedAt)
				r.add(t, c)
			}
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		name, version, _ := strings.Cut(key.Identity, "@")
		return daemons.Copy(ctx, r.d, r.who, name, version)
	}
	return nil
}

func (r *reader) docs(ctx context.Context) error {
	t := repositories.Docs
	r.ensure(t)
	for _, repo := range r.repos[t.Key] {
		var sites struct {
			Sites []struct {
				Name string `json:"name"`
			} `json:"sites"`
		}
		if err := r.list(ctx, apiPath(repo, "docs"), &sites); err != nil {
			return err
		}
		for _, s := range sites.Sites {
			// Changelog sites are left out, as the GC leaves them out
			// (docsgc.Enumerate): it never judges or deletes one, and its
			// local list never names one, so a changelog version from here
			// could never resolve in the check. They are copied on read;
			// on 2026-12-10 every one the Java service held was copied.
			if strings.HasPrefix(s.Name, docsgc.ChangelogScope) {
				continue
			}
			var versions struct {
				Versions []struct {
					Version     string  `json:"version"`
					PublishedAt string  `json:"publishedAt"`
					AccessedAt  *string `json:"accessedAt"`
				} `json:"versions"`
			}
			if err := r.list(ctx, apiPath(repo, "docs", s.Name, "versions"), &versions); err != nil {
				return err
			}
			for _, v := range versions.Versions {
				c := docsgc.Shell(repo, s.Name, v.Version)
				c.LastAccessAt = lastRead(v.PublishedAt, v.AccessedAt)
				r.add(t, c)
			}
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		at := strings.LastIndex(key.Identity, "@")
		return docs.Copy(ctx, r.d, r.who, key.Repository, key.Identity[:at], key.Identity[at+1:])
	}
	return nil
}

func (r *reader) npm(ctx context.Context) error {
	t := repositories.NPMPackages
	f := &engine.Foreign{Labels: map[engine.Key][]string{}}
	r.inv.foreign[t.Key] = f
	for _, repo := range r.repos[t.Key] {
		var packages struct {
			Packages []struct {
				Name string `json:"name"`
			} `json:"packages"`
		}
		if err := r.list(ctx, apiPath(repo, "packages"), &packages); err != nil {
			return err
		}
		for _, p := range packages.Packages {
			var versions struct {
				Versions []struct {
					Version     string   `json:"version"`
					PublishedAt string   `json:"publishedAt"`
					AccessedAt  *string  `json:"accessedAt"`
					DistTags    []string `json:"distTags"`
				} `json:"versions"`
			}
			if err := r.list(ctx, apiPath(repo, "packages")+"/"+packagePath(p.Name)+"/versions", &versions); err != nil {
				return err
			}
			for _, v := range versions.Versions {
				c := npmgc.Shell(repo, p.Name, v.Version)
				c.LastAccessAt = lastRead(v.PublishedAt, v.AccessedAt)
				r.add(t, c)
				if len(v.DistTags) > 0 {
					f.Labels[c.Key()] = v.DistTags
				}
			}
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		at := strings.LastIndex(key.Identity, "@")
		return npm.CopyVersion(ctx, r.d, r.who, key.Repository, key.Identity[:at], key.Identity[at+1:])
	}
	return nil
}

func (r *reader) maven(ctx context.Context) error {
	t := repositories.MavenPackages
	r.ensure(t)
	// The paths of each coordinate there: a copy copies each file.
	paths := map[engine.Key][]string{}
	for _, repo := range r.repos[t.Key] {
		var packages struct {
			Packages []struct {
				Name string `json:"name"`
			} `json:"packages"`
		}
		if err := r.list(ctx, apiPath(repo, "maven-packages"), &packages); err != nil {
			return err
		}
		var all []string
		published := map[string]time.Time{}
		for _, p := range packages.Packages {
			group, artifact, ok := strings.Cut(p.Name, ":")
			if !ok {
				continue
			}
			var versions struct {
				Versions []struct {
					Version     string   `json:"version"`
					Files       []string `json:"files"`
					PublishedAt string   `json:"publishedAt"`
				} `json:"versions"`
			}
			if err := r.list(ctx, apiPath(repo, "maven-packages")+"/"+url.PathEscape(p.Name)+"/versions", &versions); err != nil {
				return err
			}
			dir := strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/"
			for _, v := range versions.Versions {
				published[group+":"+artifact+":"+v.Version] = when(v.PublishedAt)
				for _, name := range v.Files {
					all = append(all, dir+v.Version+"/"+name)
				}
			}
		}
		shells, err := mavengc.Shells(repo, all)
		if err != nil {
			return err
		}
		for _, s := range shells {
			c := s.Candidate
			c.LastAccessAt = published[c.Identity]
			r.add(t, c)
			paths[c.Key()] = s.Paths
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		var copied bool
		var total int64
		for _, path := range paths[key] {
			got, n, err := maven.Copy(ctx, r.d, r.who, key.Repository, path)
			total += n
			copied = copied || got
			if err != nil && !errors.Is(err, maven.ErrDerived) {
				return copied, total, fmt.Errorf("%s: %w", path, err)
			}
		}
		return copied, total, nil
	}
	return nil
}

func (r *reader) oci(ctx context.Context) error {
	t := repositories.OCIImages
	r.ensure(t)
	for _, repo := range r.repos[t.Key] {
		var images struct {
			Images []struct {
				Name string `json:"name"`
			} `json:"images"`
		}
		if err := r.list(ctx, apiPath(repo, "images"), &images); err != nil {
			return err
		}
		for _, im := range images.Images {
			var tags struct {
				Tags []struct {
					Tag        string  `json:"tag"`
					CreatedAt  string  `json:"createdAt"`
					AccessedAt *string `json:"accessedAt"`
				} `json:"tags"`
			}
			if err := r.list(ctx, apiPath(repo, "images", im.Name, "tags"), &tags); err != nil {
				return err
			}
			for _, tag := range tags.Tags {
				c := ocigc.TagShell(repo, im.Name, tag.Tag)
				c.LastAccessAt = lastRead(tag.CreatedAt, tag.AccessedAt)
				r.add(t, c)
			}
			var manifests struct {
				Manifests []struct {
					Digest     string   `json:"digest"`
					CreatedAt  string   `json:"createdAt"`
					AccessedAt *string  `json:"accessedAt"`
					Tags       []string `json:"tags"`
				} `json:"manifests"`
			}
			if err := r.list(ctx, apiPath(repo, "images", im.Name, "manifests"), &manifests); err != nil {
				return err
			}
			for _, m := range manifests.Manifests {
				if len(m.Tags) > 0 {
					continue // its tags name it
				}
				c := ocigc.ManifestShell(repo, im.Name, m.Digest)
				c.LastAccessAt = lastRead(m.CreatedAt, m.AccessedAt)
				r.add(t, c)
			}
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		image, reference := key.Identity, ""
		if at := strings.Index(image, "@"); at >= 0 {
			image, reference = image[:at], image[at+1:]
		} else {
			colon := strings.LastIndex(image, ":")
			image, reference = image[:colon], image[colon+1:]
		}
		return oci.CopyImage(ctx, r.d, r.who, key.Repository+"/"+image, reference)
	}
	return nil
}

// gomod reads the versions of every module this run knows by name.
func (r *reader) gomod(ctx context.Context, p *pins.Pins, prefix string) error {
	t := repositories.GoModules
	r.ensure(t)
	modules := map[string]bool{}
	for coordinate := range p.GoDependencies {
		if module, _, ok := strings.Cut(coordinate, "@"); ok {
			modules[module] = true
		}
	}
	for _, repo := range r.repos[t.Key] {
		versions, err := gomod.ListVersions(ctx, r.d.DB, repo)
		if err != nil {
			return err
		}
		for _, v := range versions {
			modules[v.Module] = true
			requires, err := gomod.Requirements(ctx, r.d, repo, v.Module, v.Version)
			if err != nil {
				continue // a version without a readable go.mod requires nothing here
			}
			for _, c := range requires {
				if prefix != "" && strings.HasPrefix(c.Module, prefix+"/") {
					modules[c.Module] = true
				}
			}
		}
		for module := range modules {
			list, err := r.goList(ctx, repo, module)
			if err != nil {
				return err
			}
			for _, version := range list {
				r.add(t, gogc.Shell(repo, module, version))
			}
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		at := strings.LastIndex(key.Identity, "@")
		return gomod.CopyVersion(ctx, r.d, r.who, key.Repository, key.Identity[:at], key.Identity[at+1:])
	}
	return nil
}

// goList reads GET <module>/@v/list there: one version per line.
func (r *reader) goList(ctx context.Context, repo, module string) ([]string, error) {
	got, err := r.d.Upstream.Fetch(ctx, r.who, gomod.Mount+"/"+url.PathEscape(repo)+"/"+gomod.Escape(module)+"/@v/list",
		blobfs.WriteOptions{MaxBytes: 1 << 20})
	if errors.Is(err, upstream.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer got.Temp.Discard()
	f, err := got.Temp.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		if v := strings.TrimSpace(lines.Text()); v != "" {
			out = append(out, v)
		}
	}
	return out, lines.Err()
}

// sboms reads the SBOM versions of every artifact name of the other types,
// here and there.
func (r *reader) sboms(ctx context.Context, goPrefix string) error {
	t := repositories.SBOMs
	r.ensure(t)
	sbomRepos := r.repos[t.Key]
	if len(sbomRepos) == 0 {
		return nil
	}
	repo := sbomRepos[0]
	type pkg struct{ packageType, name string }
	wanted := map[pkg]bool{}
	note := func(typ repositories.Type, repository, name string) {
		if packageType, packageName, ok := sbomgc.PackageOf(typ, repository, name, goPrefix); ok {
			wanted[pkg{packageType, packageName}] = true
		}
	}
	// There.
	for _, typ := range []repositories.Type{repositories.MavenPackages, repositories.NPMPackages, repositories.OCIImages, repositories.DaemonBinaries, repositories.GoModules} {
		if f := r.inv.foreign[typ.Key]; f != nil {
			for _, c := range f.Candidates {
				note(typ, c.Repository, nameOf(typ, c.Identity))
			}
		}
	}
	// Here.
	if err := r.localNames(ctx, note); err != nil {
		return err
	}
	for p := range wanted {
		var listing struct {
			Versions []struct {
				Version   string `json:"version"`
				CreatedAt string `json:"createdAt"`
			} `json:"versions"`
		}
		path := sbom.Mount + "/" + url.PathEscape(p.packageType)
		for _, seg := range strings.Split(p.name, "/") {
			path += "/" + url.PathEscape(seg)
		}
		if err := r.list(ctx, path, &listing); err != nil {
			return err
		}
		for _, v := range listing.Versions {
			c := sbomgc.Shell(repo, p.packageType, p.name, v.Version)
			c.LastAccessAt = when(v.CreatedAt)
			r.add(t, c)
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		packageType, rest, _ := strings.Cut(key.Identity, "/")
		at := strings.LastIndex(rest, "@")
		return sbom.Copy(ctx, r.d, r.who, packageType, rest[:at], rest[at+1:])
	}
	return nil
}

// localNames calls note with the artifact names of this store.
func (r *reader) localNames(ctx context.Context, note func(t repositories.Type, repository, name string)) error {
	for _, repo := range r.repos[repositories.MavenPackages.Key] {
		files, err := maven.ListFiles(ctx, r.d.DB, repo)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.Parsed {
				note(repositories.MavenPackages, repo, f.GroupID+":"+f.ArtifactID)
			}
		}
	}
	for _, repo := range r.repos[repositories.NPMPackages.Key] {
		packages, err := npm.Packages(ctx, r.d.DB, repo)
		if err != nil {
			return err
		}
		for _, p := range packages {
			note(repositories.NPMPackages, repo, p.Name)
		}
	}
	for _, repo := range r.repos[repositories.OCIImages.Key] {
		g, err := oci.For(r.d)
		if err != nil {
			return err
		}
		images, err := g.Images(ctx, repo)
		if err != nil {
			return err
		}
		for _, im := range images {
			note(repositories.OCIImages, repo, im.Name)
		}
	}
	for _, repo := range r.repos[repositories.DaemonBinaries.Key] {
		names, err := daemons.Names(ctx, r.d.DB, repo)
		if err != nil {
			return err
		}
		for _, name := range names {
			note(repositories.DaemonBinaries, repo, name)
		}
	}
	for _, repo := range r.repos[repositories.GoModules.Key] {
		modules, err := gomod.ListModules(ctx, r.d.DB, repo)
		if err != nil {
			return err
		}
		for _, m := range modules {
			note(repositories.GoModules, repo, m.Path)
		}
	}
	return nil
}

// nameOf is the artifact name of an identity of a type: what sbomgc.PackageOf takes.
func nameOf(t repositories.Type, identity string) string {
	switch t.Key {
	case repositories.MavenPackages.Key:
		if parts := strings.Split(identity, ":"); len(parts) == 3 {
			return parts[0] + ":" + parts[1]
		}
		return identity
	case repositories.OCIImages.Key:
		if at := strings.Index(identity, "@"); at >= 0 {
			return identity[:at]
		}
		return identity[:strings.LastIndex(identity, ":")]
	default:
		return identity[:strings.LastIndex(identity, "@")]
	}
}

// ci reads the blob ids of every CI repository there.
func (r *reader) ci(ctx context.Context, t repositories.Type) error {
	byRepo := map[string][]string{}
	r.inv.ciBlobs[t.Key] = byRepo
	for _, repo := range r.repos[t.Key] {
		var list struct {
			Records []struct {
				ID string `json:"id"`
			} `json:"records"`
		}
		if err := r.list(ctx, apiPath(repo, "blobs"), &list); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, rec := range list.Records {
			if !seen[rec.ID] {
				seen[rec.ID] = true
				byRepo[repo] = append(byRepo[repo], rec.ID)
			}
		}
	}
	r.inv.copy[t.Key] = func(ctx context.Context, key engine.Key) (bool, int64, error) {
		return blobs.Import(ctx, r.d, r.who, key.Repository, key.Identity)
	}
	return nil
}

// importRecords copies the Java records of every CI repository: once per
// pass, so that each blob's copy fetches only its bytes.
func importRecords(ctx context.Context, d *app.Deps, inv *inventory) error {
	for _, byRepo := range inv.ciBlobs {
		for repo := range byRepo {
			if _, err := blobs.ImportRecords(ctx, d, upstream.Service(), repo); err != nil {
				return fmt.Errorf("the records of %s: %w", repo, err)
			}
		}
	}
	return nil
}
