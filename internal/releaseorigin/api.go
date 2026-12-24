package releaseorigin

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Publisher is who released a version. A repository name is unique within its
// project only, so it takes both to name one.
type Publisher struct {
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
		if r.RepositoryName != nil {
			p := Publisher{Repository: *r.RepositoryName}
			if r.ProjectSlug != nil {
				p.Project = *r.ProjectSlug
			}
			out[r.Version] = p
		}
	}
	return out, nil
}
