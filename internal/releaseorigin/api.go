package releaseorigin

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Publisher is who released a version. A repository name is unique within its
// project only, so it takes both to name one.
type Publisher struct {
	// Repository is the present name: a later rename is followed.
	Repository string
	// Project is the project's slug; "" when none is recorded.
	Project string
}

// Publishers returns, for one package, who released each recorded version: version ->
// publisher. A version with no row, or with a row that names no repository, is
// not in the map. packageType is compared in lower case, as the listener stores
// it.
//
// The purge uses it, and treats a version that is not in the map as "no publisher known".
func Publishers(ctx context.Context, db store.DBTX, packageType, packageName string) (map[string]Publisher, error) {
	rows, err := store.New(db).ReleaseOriginList(ctx, store.ReleaseOriginListParams{
		PackageType: strings.ToLower(packageType), PackageName: packageName,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]Publisher, len(rows))
	for _, r := range rows {
		if name := presentName(r.ReleaseOrigin, r.Renamed); name != nil {
			out[r.ReleaseOrigin.Version] = Publisher{Repository: *name, Project: deref(r.ReleaseOrigin.ProjectSlug)}
		}
	}
	return out, nil
}

// presentName is the name of the repository that released o: the one since its
// last rename, else the one of the release. Nil when o names none.
func presentName(o store.ReleaseOrigin, renamed *string) *string {
	if o.RepositoryName == nil || renamed == nil {
		return o.RepositoryName
	}
	return renamed
}

// Version is one version of a package.
type Version struct{ Package, Version string }

// Renamed is a version whose repository was renamed after its release.
type Renamed struct {
	// Recorded is the repository's name at the release, Present the one now.
	Recorded, Present string
	// Project is the project's slug; "" when none is recorded.
	Project string
}

// RenamedVersions returns the versions of one package type whose repository has
// another name than at their release; packageName "" asks for every package. The
// docs family uses it for the name a publisher sent along, which has no id.
func RenamedVersions(ctx context.Context, db store.DBTX, packageType, packageName string) (map[Version]Renamed, error) {
	rows, err := store.New(db).ReleaseOriginListRenamed(ctx, store.ReleaseOriginListRenamedParams{
		PackageType: strings.ToLower(packageType), PackageName: optional(packageName),
	})
	if err != nil {
		return nil, err
	}
	out := make(map[Version]Renamed, len(rows))
	for _, r := range rows {
		o := r.ReleaseOrigin
		out[Version{o.PackageName, o.Version}] = Renamed{Recorded: deref(o.RepositoryName), Present: r.Renamed, Project: deref(o.ProjectSlug)}
	}
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
