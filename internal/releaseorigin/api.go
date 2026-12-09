package releaseorigin

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Publishers returns, for one package, the repository that released each
// recorded version: version -> repository name. A version with no row, or
// with a row that names no repository, is not in the map. packageType is
// compared in lower case, as the listener stores it.
//
// It reads this store only: the Java service is not asked. The purge uses
// it, and treats a version that is not in the map as "no publisher known".
func Publishers(ctx context.Context, db store.DBTX, packageType, packageName string) (map[string]string, error) {
	rows, err := store.New(db).ReleaseOriginList(ctx, store.ReleaseOriginListParams{
		PackageType: strings.ToLower(packageType), PackageName: packageName,
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		if r.RepositoryName != nil {
			out[r.Version] = *r.RepositoryName
		}
	}
	return out, nil
}
