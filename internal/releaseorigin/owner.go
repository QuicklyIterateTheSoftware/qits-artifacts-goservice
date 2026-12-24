package releaseorigin

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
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

// nouns are the package types in the sentence of a refusal.
var nouns = map[string]string{
	"apk": "apk", "daemon": "daemon", "docker": "image", "go": "Go module", "maven": "Maven package", "npm": "npm package",
}

// MayPublish holds the publish of ctx to the name's owner (OwnerOf): refusal is
// "" when it may go on, else the sentence of a 403. packageType and packageName
// are what a release calls the package (docker, maven, npm, go, daemon, apk).
//
// It guards against a mistake in a release.yml. A token that names no repository
// passes with a warning: the bootstrap's, and one of a qits-idp that does not
// take the claim (qits-release then asks for a token without it).
func MayPublish(ctx context.Context, db store.DBTX, log *slog.Logger, packageType, packageName string) (refusal string, err error) {
	owner, owned, err := OwnerOf(ctx, db, packageType, packageName)
	if err != nil || !owned {
		return "", err
	}
	noun, repository := nouns[packageType], ingress.PublisherRepository(ctx)
	if repository == "" {
		log.Warn("a package is published by a token that names no repository", "type", packageType, "name", packageName, "owner", owner.Repository)
		return "", nil
	}
	if strings.EqualFold(repository, owner.ID) {
		return "", nil
	}
	by := owner.Repository
	if owner.Project != "" {
		by = owner.Project + "/" + by
	}
	log.Warn("refused a package of another repository", "type", packageType, "name", packageName, "owner", by, "ownerId", owner.ID, "repositoryId", repository)
	return "the " + noun + " name '" + packageName + "' belongs to the repository " + by +
		", which released its newest version; publish under another name, or archive that repository to hand the name over", nil
}
