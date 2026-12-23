package mirror

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/pypi"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return e.message }

func (h *handler) wrap(fn func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			var ae *apiError
			if errors.As(err, &ae) {
				writePlain(w, ae.status, ae.message)
				return
			}
			h.d.Fail(w, r, "handle mirror request", err)
		}
	})
}

func writePlain(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(msg))
}

// --- DTOs matching qits-mirror-service OpenAPI & golden masters ---

type mirrorRepositoryRow struct {
	Name           string    `json:"name"`
	Type           string    `json:"type"`
	Upstream       *string   `json:"upstream"`
	CreatedAt      time.Time `json:"createdAt"`
	EvictionWindow *string   `json:"evictionWindow"`
}

type listRepositoriesResponse struct {
	Repositories []mirrorRepositoryRow `json:"repositories"`
}

type ociUpstreamRow struct {
	Host         string    `json:"host"`
	Namespace    string    `json:"namespace"`
	CachedImages int64     `json:"cachedImages"`
	CreatedAt    time.Time `json:"createdAt"`
}

type listUpstreamsResponse struct {
	Upstreams []ociUpstreamRow `json:"upstreams"`
}

type cachedPackageVersionRow struct {
	Version        string     `json:"version"`
	Labels         []string   `json:"labels"`
	Files          []string   `json:"files"`
	SizeBytes      int64      `json:"sizeBytes"`
	CachedAt       time.Time  `json:"cachedAt"`
	LastAccessedAt *time.Time `json:"lastAccessedAt"`
}

type cachedPackageRow struct {
	Name           string                    `json:"name"`
	Versions       []cachedPackageVersionRow `json:"versions"`
	SizeBytes      int64                     `json:"sizeBytes"`
	LastAccessedAt *time.Time                `json:"lastAccessedAt"`
}

type listPackagesResponse struct {
	Repository mirrorRepositoryRow `json:"repository"`
	Packages   []cachedPackageRow  `json:"packages"`
}

type evictedResponse struct {
	Repository  string `json:"repository"`
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	RowsRemoved int64  `json:"rowsRemoved"`
}

// --- Handlers ---

func (h *handler) listRepositories(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	rows, err := h.d.Queries().MirrorListRepositories(ctx)
	if err != nil {
		return err
	}
	ups, err := h.d.Queries().MirrorListOciUpstreams(ctx)
	if err != nil {
		return err
	}
	ociDomains := make(map[string]string, len(ups))
	for _, u := range ups {
		ociDomains[u.Repository] = u.Domain
	}
	out := make([]mirrorRepositoryRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, h.toRepositoryRow(row.Name, row.Type, row.CreatedAt.Time.UTC(), ociDomains[row.Name]))
	}
	httpkit.JSON(w, http.StatusOK, listRepositoriesResponse{Repositories: out})
	return nil
}

func (h *handler) toRepositoryRow(name, dbType string, createdAt time.Time, ociDomain string) mirrorRepositoryRow {
	wire := wireTypeOf(dbType)
	var upStr string
	switch wire {
	case repositories.NPMProxy.Wire():
		upStr = h.d.Config.Mirror.NPMUpstream
	case repositories.MavenProxy.Wire():
		upStr = h.d.Config.Mirror.MavenUpstreamFor(name)
	case repositories.GoProxy.Wire():
		upStr = h.d.Config.Mirror.GoUpstream
	case repositories.OCIMirror.Wire():
		upStr = ociDomain
	case repositories.PyPIProxy.Wire():
		upStr = h.d.Config.Mirror.PyPIUpstream
	case repositories.HuggingFaceProxy.Wire():
		upStr = h.d.Config.Mirror.HuggingFaceUpstream
	}
	var upPtr *string
	if upStr != "" {
		upPtr = &upStr
	}
	var winPtr *string
	if h.d.Config.Mirror.EvictionEnabled {
		if d, ok := h.d.Config.Mirror.EvictionWindows[wire]; ok && d > 0 {
			s := isoDuration(d)
			winPtr = &s
		}
	}
	return mirrorRepositoryRow{
		Name:           name,
		Type:           wire,
		Upstream:       upPtr,
		CreatedAt:      createdAt,
		EvictionWindow: winPtr,
	}
}

func (h *handler) listUpstreams(w http.ResponseWriter, r *http.Request) error {
	rows, err := h.d.Queries().MirrorListOciUpstreams(r.Context())
	if err != nil {
		return err
	}
	out := make([]ociUpstreamRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, ociUpstreamRow{
			Host:         row.Domain,
			Namespace:    row.Repository,
			CachedImages: row.CachedImages,
			CreatedAt:    row.CreatedAt.Time.UTC(),
		})
	}
	httpkit.JSON(w, http.StatusOK, listUpstreamsResponse{Upstreams: out})
	return nil
}

func (h *handler) listRepositoryPackages(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	repoName := r.PathValue("repository")
	repo, matched, err := repositories.FindAny(ctx, h.d.DB, repoName,
		repositories.NPMProxy, repositories.MavenProxy, repositories.GoProxy, repositories.OCIMirror, repositories.PyPIProxy,
		repositories.HuggingFaceProxy)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrWrongType) {
			return &apiError{http.StatusNotFound, fmt.Sprintf("no such mirror repository %q", repoName)}
		}
		return err
	}
	var ociDomain string
	if matched.Key == repositories.OCIMirror.Key {
		if u, err := h.d.Queries().MirrorGetOciUpstream(ctx, repoName); err == nil {
			ociDomain = u.Domain
		}
	}
	repoRow := h.toRepositoryRow(repo.Name, repo.Type, repo.CreatedAt.Time.UTC(), ociDomain)

	var pkgs []cachedPackageRow
	switch matched.Key {
	case repositories.NPMProxy.Key:
		pkgs, err = h.npmPackages(ctx, repo.Name)
	case repositories.MavenProxy.Key:
		pkgs, err = h.mavenPackages(ctx, repo.Name)
	case repositories.GoProxy.Key:
		pkgs, err = h.goPackages(ctx, repo.Name)
	case repositories.OCIMirror.Key:
		pkgs, err = h.ociPackages(ctx, repo.Name)
	case repositories.PyPIProxy.Key:
		pkgs, err = h.pypiPackages(ctx, repo.Name)
	case repositories.HuggingFaceProxy.Key:
		pkgs, err = h.huggingFacePackages(ctx, repo.Name)
	default:
		pkgs = []cachedPackageRow{}
	}
	if err != nil {
		return err
	}
	httpkit.JSON(w, http.StatusOK, listPackagesResponse{Repository: repoRow, Packages: pkgs})
	return nil
}

func (h *handler) npmPackages(ctx context.Context, repoName string) ([]cachedPackageRow, error) {
	versions, err := npm.RepositoryVersions(ctx, h.d.DB, repoName)
	if err != nil {
		return nil, err
	}
	tags, err := npm.RepositoryDistTags(ctx, h.d.DB, repoName)
	if err != nil {
		return nil, err
	}
	tagsByVer := map[string][]string{}
	for _, t := range tags {
		k := t.Package + "\x00" + t.Version
		tagsByVer[k] = append(tagsByVer[k], t.Tag)
	}
	for k := range tagsByVer {
		sort.Strings(tagsByVer[k])
	}
	byPkg := map[string][]cachedPackageVersionRow{}
	for _, v := range versions {
		labels := tagsByVer[v.Package+"\x00"+v.Version]
		if labels == nil {
			labels = []string{}
		}
		var accessed *time.Time
		if v.AccessedAt != nil {
			t := v.AccessedAt.UTC()
			accessed = &t
		}
		byPkg[v.Package] = append(byPkg[v.Package], cachedPackageVersionRow{
			Version:        v.Version,
			Labels:         labels,
			Files:          []string{},
			SizeBytes:      v.SizeBytes,
			CachedAt:       v.PublishedAt.UTC(),
			LastAccessedAt: accessed,
		})
	}
	return finishPackages(byPkg), nil
}

func (h *handler) mavenPackages(ctx context.Context, repoName string) ([]cachedPackageRow, error) {
	files, err := maven.ListFiles(ctx, h.d.DB, repoName)
	if err != nil {
		return nil, err
	}
	type verAcc struct {
		files      []string
		size       int64
		cachedAt   time.Time
		accessedAt *time.Time
	}
	grouped := map[string]map[string]*verAcc{}
	for _, f := range files {
		if strings.HasSuffix(f.Path, "maven-metadata.xml") {
			continue
		}
		var coord, ver, fileName string
		if f.Parsed {
			coord = f.GroupID + ":" + f.ArtifactID
			ver = f.Version
			fileName = f.Name
		} else {
			parts := strings.Split(f.Path, "/")
			if len(parts) < 4 {
				continue
			}
			fileName = parts[len(parts)-1]
			ver = parts[len(parts)-2]
			art := parts[len(parts)-3]
			grp := strings.Join(parts[:len(parts)-3], ".")
			coord = grp + ":" + art
		}
		vers, ok := grouped[coord]
		if !ok {
			vers = map[string]*verAcc{}
			grouped[coord] = vers
		}
		acc, ok := vers[ver]
		if !ok {
			acc = &verAcc{}
			vers[ver] = acc
		}
		acc.files = append(acc.files, fileName)
		acc.size += f.SizeBytes
		st := f.StoredAt.UTC()
		if acc.cachedAt.IsZero() || st.Before(acc.cachedAt) {
			acc.cachedAt = st
		}
		if f.AccessedAt != nil {
			at := f.AccessedAt.UTC()
			if acc.accessedAt == nil || at.After(*acc.accessedAt) {
				acc.accessedAt = &at
			}
		}
	}
	byPkg := make(map[string][]cachedPackageVersionRow, len(grouped))
	for coord, vers := range grouped {
		verNames := make([]string, 0, len(vers))
		for v := range vers {
			verNames = append(verNames, v)
		}
		sort.Strings(verNames)
		for _, v := range verNames {
			acc := vers[v]
			sort.Strings(acc.files)
			byPkg[coord] = append(byPkg[coord], cachedPackageVersionRow{
				Version:        v,
				Labels:         []string{},
				Files:          acc.files,
				SizeBytes:      acc.size,
				CachedAt:       acc.cachedAt,
				LastAccessedAt: acc.accessedAt,
			})
		}
	}
	return finishPackages(byPkg), nil
}

func (h *handler) goPackages(ctx context.Context, repoName string) ([]cachedPackageRow, error) {
	vers, err := gomod.ListVersions(ctx, h.d.DB, repoName)
	if err != nil {
		return nil, err
	}
	byPkg := map[string][]cachedPackageVersionRow{}
	for _, v := range vers {
		files := make([]string, 0, len(v.Files))
		var size int64
		var cachedAt time.Time
		var accessedAt *time.Time
		for _, f := range v.Files {
			files = append(files, v.Version+"."+f.Kind)
			size += f.SizeBytes
			st := f.StoredAt.UTC()
			if cachedAt.IsZero() || st.Before(cachedAt) {
				cachedAt = st
			}
			if f.AccessedAt != nil {
				at := f.AccessedAt.UTC()
				if accessedAt == nil || at.After(*accessedAt) {
					accessedAt = &at
				}
			}
		}
		sort.Strings(files)
		byPkg[v.Module] = append(byPkg[v.Module], cachedPackageVersionRow{
			Version:        v.Version,
			Labels:         []string{},
			Files:          files,
			SizeBytes:      size,
			CachedAt:       cachedAt,
			LastAccessedAt: accessedAt,
		})
	}
	return finishPackages(byPkg), nil
}

func (h *handler) ociPackages(ctx context.Context, repoName string) ([]cachedPackageRow, error) {
	reg, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	imgs, err := reg.Images(ctx, repoName)
	if err != nil {
		return nil, err
	}
	byPkg := make(map[string][]cachedPackageVersionRow, len(imgs))
	for _, img := range imgs {
		manifests, err := reg.Manifests(ctx, repoName, img.Name)
		if err != nil {
			return nil, err
		}
		sort.Slice(manifests, func(i, j int) bool {
			if !manifests[i].CreatedAt.Equal(manifests[j].CreatedAt) {
				return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
			}
			return manifests[i].Digest < manifests[j].Digest
		})
		for _, m := range manifests {
			labels := m.Tags
			if labels == nil {
				labels = []string{}
			}
			var accessed *time.Time
			if m.AccessedAt != nil {
				t := m.AccessedAt.UTC()
				accessed = &t
			}
			byPkg[img.Name] = append(byPkg[img.Name], cachedPackageVersionRow{
				Version:        m.Digest,
				Labels:         labels,
				Files:          []string{},
				SizeBytes:      m.DocumentBytes,
				CachedAt:       m.CreatedAt.UTC(),
				LastAccessedAt: accessed,
			})
		}
	}
	return finishPackages(byPkg), nil
}

func (h *handler) pypiPackages(ctx context.Context, repoName string) ([]cachedPackageRow, error) {
	files, err := h.d.Queries().PypiListStoredFiles(ctx, repoName)
	if err != nil {
		return nil, err
	}
	type release struct{ project, version string }
	releases := map[release]*cachedPackageVersionRow{}
	for _, f := range files {
		if f.Project == nil {
			continue // its index is gone, the sweep takes it
		}
		name := path.Base(f.Path)
		k := release{*f.Project, pypi.VersionOf(*f.Project, strings.TrimSuffix(name, ".metadata"))}
		row := releases[k]
		if row == nil {
			row = &cachedPackageVersionRow{Version: k.version, Labels: []string{}, CachedAt: f.StoredAt.Time.UTC()}
			releases[k] = row
		}
		row.Files = append(row.Files, name)
		row.SizeBytes += f.SizeBytes
		if at := f.StoredAt.Time.UTC(); at.Before(row.CachedAt) {
			row.CachedAt = at
		}
		if at := f.AccessedAt.Time.UTC(); f.AccessedAt.Valid && (row.LastAccessedAt == nil || at.After(*row.LastAccessedAt)) {
			row.LastAccessedAt = &at
		}
	}
	byPkg := map[string][]cachedPackageVersionRow{}
	for k, row := range releases {
		sort.Strings(row.Files)
		byPkg[k.project] = append(byPkg[k.project], *row)
	}
	for _, rows := range byPkg {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Version < rows[j].Version })
	}
	return finishPackages(byPkg), nil
}

// huggingFacePackages lists the models; a version is a commit. Commits can
// share a file: each shows it.
func (h *handler) huggingFacePackages(ctx context.Context, repoName string) ([]cachedPackageRow, error) {
	files, err := h.d.Queries().HfListModelFiles(ctx, repoName)
	if err != nil {
		return nil, err
	}
	byPkg := map[string][]cachedPackageVersionRow{}
	for _, f := range files { // sorted by model and commit
		rows := byPkg[f.Model]
		if len(rows) == 0 || rows[len(rows)-1].Version != f.CommitID {
			rows = append(rows, cachedPackageVersionRow{Version: f.CommitID, Labels: []string{}, CachedAt: f.StoredAt.Time.UTC()})
			byPkg[f.Model] = rows
		}
		row := &rows[len(rows)-1]
		row.Files = append(row.Files, f.Path)
		row.SizeBytes += f.SizeBytes
		if at := f.StoredAt.Time.UTC(); at.Before(row.CachedAt) {
			row.CachedAt = at
		}
		if at := f.AccessedAt.Time.UTC(); f.AccessedAt.Valid && (row.LastAccessedAt == nil || at.After(*row.LastAccessedAt)) {
			row.LastAccessedAt = &at
		}
	}
	return finishPackages(byPkg), nil
}

func finishPackages(byPkg map[string][]cachedPackageVersionRow) []cachedPackageRow {
	names := make([]string, 0, len(byPkg))
	for name := range byPkg {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]cachedPackageRow, 0, len(names))
	for _, name := range names {
		vers := byPkg[name]
		var totalSize int64
		var last *time.Time
		for _, v := range vers {
			totalSize += v.SizeBytes
			if v.LastAccessedAt != nil && (last == nil || v.LastAccessedAt.After(*last)) {
				t := *v.LastAccessedAt
				last = &t
			}
		}
		out = append(out, cachedPackageRow{
			Name:           name,
			Versions:       vers,
			SizeBytes:      totalSize,
			LastAccessedAt: last,
		})
	}
	return out
}

func (h *handler) evictCacheEntry(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	clean := strings.TrimSpace(r.URL.Query().Get("path"))
	clean = strings.TrimLeft(clean, "/")
	if clean == "" {
		return &apiError{http.StatusBadRequest,
			"?path= is required and names one cached entry, exactly as the wire serves it (io/quarkus/quarkus-proxy-registry/3.34.6/quarkus-proxy-registry-3.34.6.pom)"}
	}
	if strings.Contains(clean, "..") {
		return &apiError{http.StatusBadRequest, "not a cached entry path: " + clean}
	}

	repoName := r.PathValue("repository")
	repo, matched, err := repositories.FindAny(ctx, h.d.DB, repoName, repositories.Types...)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrWrongType) {
			return &apiError{http.StatusNotFound, fmt.Sprintf("no such cache root '%s'; GET /artifacts/api/mirror/repositories lists them", repoName)}
		}
		return err
	}
	if matched.Key != repositories.MavenProxy.Key {
		wire := wireTypeOf(repo.Type)
		article := "a "
		if wire != "" && strings.ContainsRune("aeiou", rune(wire[0])) {
			article = "an "
		}
		return &apiError{http.StatusConflict, fmt.Sprintf("'%s' is %s%s cache, and this door only evicts maven-proxy entries so far", repo.Name, article, wire)}
	}

	if docPath, isMeta := resolveMavenMetadataPath(clean); isMeta {
		removed, err := h.d.Queries().MirrorDeleteMavenMetadata(ctx, store.MirrorDeleteMavenMetadataParams{
			Repository: repo.Name,
			Path:       docPath,
		})
		if err != nil {
			return err
		}
		if removed == 0 {
			return &apiError{http.StatusNotFound, fmt.Sprintf("no cached metadata at %s in '%s'", docPath, repo.Name)}
		}
		httpkit.JSON(w, http.StatusOK, evictedResponse{
			Repository:  repo.Name,
			Path:        docPath,
			Kind:        "metadata",
			RowsRemoved: removed,
		})
		return nil
	}

	err = maven.DeleteFiles(ctx, h.d, repo.Name, []string{clean}, nil)
	if errors.Is(err, maven.ErrMoved) {
		return &apiError{http.StatusNotFound, fmt.Sprintf("nothing cached at %s in '%s'", clean, repo.Name)}
	}
	if err != nil {
		return err
	}
	httpkit.JSON(w, http.StatusOK, evictedResponse{
		Repository:  repo.Name,
		Path:        clean,
		Kind:        "file",
		RowsRemoved: 1,
	})
	return nil
}

func resolveMavenMetadataPath(clean string) (docPath string, isMeta bool) {
	base := clean
	dir := ""
	if i := strings.LastIndexByte(clean, '/'); i >= 0 {
		dir = clean[:i]
		base = clean[i+1:]
	}
	switch base {
	case maven.MetadataFile:
		return clean, true
	case maven.MetadataFile + ".md5", maven.MetadataFile + ".sha1", maven.MetadataFile + ".sha256", maven.MetadataFile + ".sha512":
		if dir == "" {
			return maven.MetadataFile, true
		}
		return dir + "/" + maven.MetadataFile, true
	default:
		return "", false
	}
}

func wireTypeOf(dbType string) string {
	for _, t := range repositories.Types {
		if t.Key == dbType {
			return t.Wire()
		}
	}
	return strings.ToLower(strings.ReplaceAll(dbType, "_", "-"))
}

func isoDuration(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("P%dD", int64(d/(24*time.Hour)))
	}
	if d > 0 && d%time.Hour == 0 {
		return fmt.Sprintf("PT%dH", int64(d/time.Hour))
	}
	return fmt.Sprintf("PT%dS", int64(d/time.Second))
}
