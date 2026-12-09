package explorer

// Everything in this file exists for the migration from the Java service.
// To remove the migration: delete this file and the calls marked "upstream"
// in the other files of the package.
//
// While the Java service is the upstream, a browse list must show what is
// here together with what is still only there. Each route asks the Java
// service for its own answer to the same path, with this service's own
// bearer (a GET; nothing is written there or here), and merges it with the local
// rows. When the Java service fails (down, refusing this service's bearer,
// a broken answer, or no answer within upstream.ShortTimeout) the route
// lists what is here alone, and logs a warning.
//
// The merge rests on two facts. A publish never goes to the Java service, so
// what was published here (source "publish") is not there. A copy (source
// "upstream") came from there, so the Java service lists it too.
//
//   - A row that names one thing (a tag, a manifest, a version): in both
//     places it is shown once. The local row wins when it was published
//     here; for a copy the Java row wins (it has the true times and the
//     full size) with the later of the two access times.
//   - A row that sums many things (an image, a package, a daemon, a site,
//     the store summary): in both places it is the Java row plus what was
//     published here. Counts are then exact as long as a publish here made
//     a new thing. Two cases count one thing twice: an image tag that the
//     Java service has and that was pushed here again, and a Maven
//     -SNAPSHOT version that both have. Sizes add up, so bytes that both
//     hold under one row count twice: an upper bound of the union.

import (
	"errors"
	"net/http"
	"sort"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// javaBytes caps one answer of the Java explorer.
const javaBytes = 32 << 20

// java reads the Java service's answer to the same path into v. The query
// is left out: a filter is applied here, after the merge. A 404 means the
// Java service has no such repository: v stays empty. So does a failure of
// the Java service (upstream.Outage): the route lists this store alone. On
// any other failure java writes the answer and returns errAnswered.
func (h *handlers) java(w http.ResponseWriter, r *http.Request, v any) error {
	err := h.d.Upstream.GetJSON(upstream.Listing(r.Context()), upstream.CallerOf(r), r.URL.EscapedPath(), javaBytes, v)
	if err == nil || errors.Is(err, upstream.ErrNotFound) {
		return nil
	}
	if upstream.Outage(err) {
		h.d.Log.Warn("explorer: the Java service failed; the list names this store only", "path", r.URL.Path, "error", err)
		upstream.MarkLocalOnly(w)
		return nil
	}
	status := upstream.WriteError(w, err)
	h.d.Log.Warn("explorer: the Java service did not answer a browse read", "path", r.URL.Path, "status", status, "error", err)
	return errAnswered
}

// later is the later of two access times; nil is "never".
func later(a, b *instant) *instant {
	if a == nil || b != nil && b.After(a.Time) {
		return b
	}
	return a
}

// --- images ---

func (h *handlers) unionImages(w http.ResponseWriter, r *http.Request, g *oci.Registry, repo string, local []imageJSON) ([]imageJSON, error) {
	var doc struct {
		Images []imageJSON `json:"images"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	theirs := map[string]imageJSON{}
	for _, i := range doc.Images {
		theirs[i.Name] = i
	}
	out := make([]imageJSON, 0, len(local)+len(doc.Images))
	for _, mine := range local {
		j, both := theirs[mine.Name]
		if !both {
			out = append(out, mine)
			continue
		}
		delete(theirs, mine.Name)
		// The Java figures plus what was pushed here.
		tags, err := g.Tags(r.Context(), repo, mine.Name)
		if err != nil {
			return nil, err
		}
		manifests, err := g.Manifests(r.Context(), repo, mine.Name)
		if err != nil {
			return nil, err
		}
		for _, t := range tags {
			if t.Source == oci.SourcePublish {
				j.TagCount++
			}
		}
		pushed := map[string]int64{}
		for _, m := range manifests {
			if m.Source != oci.SourcePublish {
				continue
			}
			j.ManifestCount++
			for digest, size := range m.Blobs {
				pushed[digest] = size
			}
		}
		for _, size := range pushed {
			j.SizeBytes += size
		}
		out = append(out, j)
	}
	for _, j := range theirs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (h *handlers) unionTags(w http.ResponseWriter, r *http.Request, rows []oci.Tag) ([]tagJSON, error) {
	var doc struct {
		Tags []tagJSON `json:"tags"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	byTag := map[string]tagJSON{}
	for _, t := range doc.Tags {
		byTag[t.Tag] = t
	}
	for _, row := range rows {
		mine := tagOf(row)
		// A copy names the digest the Java service names. A tag that was
		// moved here names another one: then the local row is the truth.
		if j, both := byTag[row.Tag]; both && row.Source != oci.SourcePublish && j.Digest == row.Digest {
			j.AccessedAt = later(j.AccessedAt, mine.AccessedAt)
			mine = j
		}
		byTag[row.Tag] = mine
	}
	out := make([]tagJSON, 0, len(byTag))
	for _, t := range byTag {
		out = append(out, t)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Tag < out[b].Tag })
	return out, nil
}

func (h *handlers) unionManifests(w http.ResponseWriter, r *http.Request, rows []oci.Manifest) ([]manifestJSON, error) {
	var doc struct {
		Manifests []manifestJSON `json:"manifests"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	// The tags known here win: a tag that was moved here no longer names
	// the digest the Java service lists it under.
	digestOf := map[string]string{}
	for _, row := range rows {
		for _, tag := range row.Tags {
			digestOf[tag] = row.Digest
		}
	}
	byDigest := map[string]manifestJSON{}
	for _, m := range doc.Manifests {
		tags := []string{}
		for _, tag := range m.Tags {
			if here, moved := digestOf[tag]; !moved || here == m.Digest {
				tags = append(tags, tag)
			}
		}
		m.Tags = tags
		byDigest[m.Digest] = m
	}
	for _, row := range rows {
		mine := manifestOf(row)
		if j, both := byDigest[row.Digest]; both {
			tags := map[string]bool{}
			for _, tag := range append(j.Tags, mine.Tags...) {
				tags[tag] = true
			}
			if row.Source != oci.SourcePublish {
				j.AccessedAt = later(j.AccessedAt, mine.AccessedAt)
				mine = j
			}
			mine.Tags = make([]string, 0, len(tags))
			for tag := range tags {
				mine.Tags = append(mine.Tags, tag)
			}
			sort.Strings(mine.Tags)
		}
		byDigest[row.Digest] = mine
	}
	out := make([]manifestJSON, 0, len(byDigest))
	for _, m := range byDigest {
		out = append(out, m)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Digest < out[b].Digest })
	return out, nil
}

// --- npm ---

func (h *handlers) unionNpmPackages(w http.ResponseWriter, r *http.Request, repo string, local []packageJSON) ([]packageJSON, error) {
	var doc struct {
		Packages []packageJSON `json:"packages"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	versions, err := npm.RepositoryVersions(r.Context(), h.d.DB, repo)
	if err != nil {
		return nil, err
	}
	published := map[string]int64{}
	for _, v := range versions {
		if v.Source == files.SourcePublish {
			published[v.Package]++
		}
	}
	theirs := map[string]packageJSON{}
	for _, p := range doc.Packages {
		theirs[p.Name] = p
	}
	out := make([]packageJSON, 0, len(local)+len(doc.Packages))
	for _, mine := range local {
		if j, both := theirs[mine.Name]; both {
			delete(theirs, mine.Name)
			mine.VersionCount = j.VersionCount + published[mine.Name]
			// latest only moves forward, and only here: the local tag is
			// the newer one when there is one.
			if mine.Latest == nil {
				mine.Latest = j.Latest
			}
		}
		out = append(out, mine)
	}
	for _, j := range theirs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (h *handlers) unionNpmVersions(w http.ResponseWriter, r *http.Request, rows []npm.Version, localTags map[string]string) ([]packageVersionJSON, error) {
	var doc struct {
		Versions []packageVersionJSON `json:"versions"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	// The dist-tags: the Java service's, then the local ones over them (a
	// tag is only ever moved here).
	tags := map[string]string{}
	byVersion := map[string]packageVersionJSON{}
	for _, v := range doc.Versions {
		for _, tag := range v.DistTags {
			tags[tag] = v.Version
		}
		byVersion[v.Version] = v
	}
	for tag, version := range localTags {
		tags[tag] = version
	}
	for _, row := range rows {
		mine := packageVersionOf(row)
		if j, both := byVersion[row.Version]; both && row.Source != files.SourcePublish {
			j.AccessedAt = later(j.AccessedAt, mine.AccessedAt)
			mine = j
		}
		byVersion[row.Version] = mine
	}
	out := make([]packageVersionJSON, 0, len(byVersion))
	for _, v := range byVersion {
		out = append(out, v)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Version < out[b].Version })
	tagVersions(out, tags)
	return out, nil
}

// --- Maven ---

func publishedFile(f maven.File) bool { return f.Source == files.SourcePublish }

func (h *handlers) unionMavenPackages(w http.ResponseWriter, r *http.Request, all []maven.File, local []mavenPackageJSON) ([]mavenPackageJSON, error) {
	var doc struct {
		Packages []mavenPackageJSON `json:"packages"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	published := map[string]mavenPackageJSON{}
	for _, p := range foldMavenPackages(all, publishedFile) {
		published[p.Name] = p
	}
	theirs := map[string]mavenPackageJSON{}
	for _, p := range doc.Packages {
		theirs[p.Name] = p
	}
	out := make([]mavenPackageJSON, 0, len(local)+len(doc.Packages))
	for _, mine := range local {
		if j, both := theirs[mine.Name]; both {
			delete(theirs, mine.Name)
			mine.VersionCount = j.VersionCount + published[mine.Name].VersionCount
			mine.SizeBytes = j.SizeBytes + published[mine.Name].SizeBytes
		}
		out = append(out, mine)
	}
	for _, j := range theirs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (h *handlers) unionMavenVersions(w http.ResponseWriter, r *http.Request, all []maven.File, local []mavenVersionJSON) ([]mavenVersionJSON, error) {
	var doc struct {
		Versions []mavenVersionJSON `json:"versions"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	byVersion := map[string]mavenVersionJSON{}
	for _, v := range local {
		byVersion[v.Version] = v
	}
	for _, j := range doc.Versions {
		if _, both := byVersion[j.Version]; !both {
			if j.Files == nil {
				j.Files = []string{}
			}
			byVersion[j.Version] = j
			continue
		}
		// In both: the Java row plus the files that only this store has
		// (a file published here to a -SNAPSHOT version the Java service
		// has too).
		listed := map[string]bool{}
		for _, name := range j.Files {
			listed[name] = true
		}
		for _, f := range all {
			if !f.Parsed || f.Version != j.Version || listed[f.Name] {
				continue
			}
			j.Files = append(j.Files, f.Name)
			j.SizeBytes += f.SizeBytes
			if f.StoredAt.Before(j.PublishedAt.Time) {
				j.PublishedAt = at(f.StoredAt)
			}
		}
		sort.Strings(j.Files)
		byVersion[j.Version] = j
	}
	out := make([]mavenVersionJSON, 0, len(byVersion))
	for _, v := range byVersion {
		out = append(out, v)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Version < out[b].Version })
	return out, nil
}

// --- daemons ---

func (h *handlers) unionDaemons(w http.ResponseWriter, r *http.Request, entries []daemons.Entry, local []daemonJSON) ([]daemonJSON, error) {
	var doc struct {
		Daemons []daemonJSON `json:"daemons"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	published := map[string]daemonJSON{}
	for _, d := range foldDaemons(entries, func(e daemons.Entry) bool { return e.Source == files.SourcePublish }) {
		published[d.Name] = d
	}
	theirs := map[string]daemonJSON{}
	for _, d := range doc.Daemons {
		theirs[d.Name] = d
	}
	out := make([]daemonJSON, 0, len(local)+len(doc.Daemons))
	for _, mine := range local {
		if j, both := theirs[mine.Name]; both {
			delete(theirs, mine.Name)
			mine = j
			if p, any := published[j.Name]; any {
				mine.VersionCount += p.VersionCount
				mine.SizeBytes += p.SizeBytes
				if p.LatestPublishedAt.After(j.LatestPublishedAt.Time) {
					mine.LatestVersion, mine.LatestPublishedAt = p.LatestVersion, p.LatestPublishedAt
				}
			}
		}
		out = append(out, mine)
	}
	for _, j := range theirs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (h *handlers) unionDaemonVersions(w http.ResponseWriter, r *http.Request, entries []daemons.Entry) ([]daemonVersionJSON, error) {
	var doc struct {
		Versions []daemonVersionJSON `json:"versions"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	byVersion := map[string]daemonVersionJSON{}
	for _, v := range doc.Versions {
		byVersion[v.Version] = v
	}
	for _, e := range entries {
		mine := daemonVersionOf(e)
		if j, both := byVersion[e.Version]; both && e.Source != files.SourcePublish {
			j.AccessedAt = later(j.AccessedAt, mine.AccessedAt)
			mine = j
		}
		byVersion[e.Version] = mine
	}
	out := make([]daemonVersionJSON, 0, len(byVersion))
	for _, v := range byVersion {
		out = append(out, v)
	}
	// Newest first; two versions of one instant by version, greatest first.
	sort.Slice(out, func(a, b int) bool {
		if !out[a].PublishedAt.Equal(out[b].PublishedAt.Time) {
			return out[a].PublishedAt.After(out[b].PublishedAt.Time)
		}
		return out[a].Version > out[b].Version
	})
	return out, nil
}

// --- docs ---

func (h *handlers) unionDocsSites(w http.ResponseWriter, r *http.Request, versions []docs.Version, local []siteJSON) ([]siteJSON, error) {
	var doc struct {
		Sites []siteJSON `json:"sites"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	// What was published here, per site. versions are newest first within
	// a site, so the first one seen is the latest.
	published := map[string]siteJSON{}
	for _, v := range versions {
		if v.Source != files.SourcePublish {
			continue
		}
		p, seen := published[v.Name]
		if !seen {
			p = siteJSON{Name: v.Name, LatestVersion: v.Version, LatestPublishedAt: at(v.PublishedAt)}
		}
		p.VersionCount++
		p.SizeBytes += v.StoredBytes
		published[v.Name] = p
	}
	theirs := map[string]siteJSON{}
	for _, s := range doc.Sites {
		theirs[s.Name] = s
	}
	out := make([]siteJSON, 0, len(local)+len(doc.Sites))
	for _, mine := range local {
		if j, both := theirs[mine.Name]; both {
			delete(theirs, mine.Name)
			mine = j
			if p, any := published[j.Name]; any {
				mine.VersionCount += p.VersionCount
				mine.SizeBytes += p.SizeBytes
				if p.LatestPublishedAt.After(j.LatestPublishedAt.Time) {
					mine.LatestVersion, mine.LatestPublishedAt = p.LatestVersion, p.LatestPublishedAt
				}
			}
		}
		out = append(out, mine)
	}
	for _, j := range theirs {
		out = append(out, j)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (h *handlers) unionDocsVersions(w http.ResponseWriter, r *http.Request, versions []docs.Version, local []docsVersionJSON) ([]docsVersionJSON, error) {
	var doc struct {
		Versions []docsVersionJSON `json:"versions"`
	}
	if err := h.java(w, r, &doc); err != nil {
		return nil, err
	}
	byVersion := map[string]docsVersionJSON{}
	for _, v := range doc.Versions {
		if v.Metadata == nil {
			v.Metadata = map[string]string{}
		}
		byVersion[v.Version] = v
	}
	for i, mine := range local {
		// A copy may hold only some of its files yet: the Java row has the
		// full size.
		if j, both := byVersion[mine.Version]; both && versions[i].Source != files.SourcePublish {
			j.AccessedAt = later(j.AccessedAt, mine.AccessedAt)
			mine = j
		}
		byVersion[mine.Version] = mine
	}
	out := make([]docsVersionJSON, 0, len(byVersion))
	for _, v := range byVersion {
		out = append(out, v)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].PublishedAt.Equal(out[b].PublishedAt.Time) {
			return out[a].PublishedAt.After(out[b].PublishedAt.Time)
		}
		return out[a].Version > out[b].Version
	})
	return out, nil
}

// --- the store summary ---

// unionSummary adds the Java service's figures to the local ones: the bytes
// the two stores hold together. A copied artifact is in both stores and
// counts in both, as it takes space in both.
func (h *handlers) unionSummary(w http.ResponseWriter, r *http.Request, local summaryJSON) (summaryJSON, error) {
	var j summaryJSON
	if err := h.java(w, r, &j); err != nil {
		return local, err
	}
	local.OciPerImageSumBytes += j.OciPerImageSumBytes
	local.OciUnionBytes += j.OciUnionBytes
	local.OciMirrorBytes += j.OciMirrorBytes
	local.OrphanBytes += j.OrphanBytes
	local.NpmPublishedBytes += j.NpmPublishedBytes
	local.NpmProxyTarballBytes += j.NpmProxyTarballBytes
	local.NpmProxyPackumentBytes += j.NpmProxyPackumentBytes
	local.MavenPublishedBytes += j.MavenPublishedBytes
	local.MavenProxyBytes += j.MavenProxyBytes
	local.DaemonBinaryBytes += j.DaemonBinaryBytes
	local.DocsBytes += j.DocsBytes
	local.SbomBytes += j.SbomBytes
	local.GoModuleBytes += j.GoModuleBytes
	local.DiskTotalBytes += j.DiskTotalBytes
	return local, nil
}
