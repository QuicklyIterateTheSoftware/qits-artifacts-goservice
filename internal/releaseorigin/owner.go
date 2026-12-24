package releaseorigin

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// archivedPrefix starts the name of an archived repository: qits-githost
// renames it, and an unarchive takes the prefix away again.
const archivedPrefix = "archived_"

// Owner is the repository that a package name belongs to.
type Owner struct {
	// ID is the repository's id on the git host, which a rename keeps.
	ID string
	Publisher
}

// OwnerOf returns the repository that released the package's newest recorded
// version, and false when the name is free: nothing is recorded, the record
// has no repository id, or that repository is archived.
//
// So there is no list of owners to keep: the first release of a name takes it,
// a rename changes nothing, and archiving the owner hands the name over to the
// next repository that releases it (qits-5191).
func OwnerOf(ctx context.Context, db store.DBTX, packageType, packageName string) (Owner, bool, error) {
	row, err := store.New(db).ReleaseOriginNewest(ctx, store.ReleaseOriginNewestParams{
		PackageType: strings.ToLower(packageType), PackageName: packageName,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Owner{}, false, nil
	}
	if err != nil {
		return Owner{}, false, err
	}
	o := row.ReleaseOrigin
	name := deref(presentName(o, row.Renamed))
	if o.RepositoryID == nil || strings.HasPrefix(name, archivedPrefix) {
		return Owner{}, false, nil
	}
	return Owner{ID: *o.RepositoryID, Publisher: Publisher{Repository: name, Project: deref(o.ProjectSlug)}}, true, nil
}
