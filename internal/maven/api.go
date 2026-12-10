package maven

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// THE GO API FOR OTHER FAMILIES: the GC (17.2.3), the explorer (15.5), the
// purge (17.5) and the content-hash reads (15.4). They read and delete
// Maven files through these functions and never through the tables.
//
// Also exported for them: ParsePath, IsSnapshotVersion,
// ParseTimestampedSnapshot, CompareVersions, VolumePath, MetadataFile.

// File is one stored Maven file.
type File struct {
	Repository string
	// Path is the path inside the repository:
	// <group path>/<artifact>/<version>/<file>.
	Path string
	// VolumePath is the path on the volume, the key of the stored_file row.
	VolumePath string
	// Parsed is false when Path is not <group path>/<artifact>/<version>/<file>
	// with the file starting with "<artifact>-". GroupID, ArtifactID and
	// Version are then empty. (Only a file copied from the retired Java service can
	// be so; a publish refuses such a path.)
	Parsed bool
	// GroupID has dots. Version is the version directory (1.0.1-SNAPSHOT
	// for every file of a snapshot, also a timestamped one).
	GroupID, ArtifactID, Version string
	// Name is the file name.
	Name      string
	SizeBytes int64
	// SHA256 is the hex digest of the bytes. Two files with the same
	// digest have the same bytes; each still has its own file on the volume.
	SHA256 string
	// StoredAt is when the bytes arrived (the Java created_at): it moves
	// only when a literal -SNAPSHOT file is overwritten.
	StoredAt time.Time
	// AccessedAt is the last GET or HEAD of the file, written at most once
	// an hour. Nil: never read.
	AccessedAt *time.Time
	// Source is "publish" or "upstream" (copied from the retired Java service).
	Source string
}

func fileOfRow(repository, path, relPath string, groupID, artifactID, version *string, name string,
	size int64, sha256 string, storedAt, accessedAt pgtype.Timestamptz, source string) File {
	f := File{Repository: repository, Path: relPath, VolumePath: path, Name: name, SizeBytes: size,
		SHA256: sha256, StoredAt: storedAt.Time, Source: source}
	if groupID != nil && artifactID != nil && version != nil {
		f.Parsed, f.GroupID, f.ArtifactID, f.Version = true, *groupID, *artifactID, *version
	}
	if accessedAt.Valid {
		t := accessedAt.Time
		f.AccessedAt = &t
	}
	return f
}

// ListFiles returns every stored file of a repository, sorted by Path
// (byte order). Checksum files and maven-metadata.xml are not files: they
// are derived on read.
func ListFiles(ctx context.Context, db store.DBTX, repository string) ([]File, error) {
	rows, err := store.New(db).MavenListFiles(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]File, 0, len(rows))
	for _, r := range rows {
		out = append(out, fileOfRow(repository, r.Path, r.RelPath, r.GroupID, r.ArtifactID, r.Version, r.File, r.SizeBytes, r.Sha256, r.StoredAt, r.AccessedAt, r.Source))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ListArtifactFiles returns the stored files of one groupId:artifactId, in
// every version, sorted by Path.
func ListArtifactFiles(ctx context.Context, db store.DBTX, repository, groupID, artifactID string) ([]File, error) {
	rows, err := store.New(db).MavenListArtifactFiles(ctx, store.MavenListArtifactFilesParams{Repository: repository, GroupID: &groupID, ArtifactID: &artifactID})
	if err != nil {
		return nil, err
	}
	out := make([]File, 0, len(rows))
	for _, r := range rows {
		out = append(out, fileOfRow(repository, r.Path, r.RelPath, r.GroupID, r.ArtifactID, r.Version, r.File, r.SizeBytes, r.Sha256, r.StoredAt, r.AccessedAt, r.Source))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ReleaseVersions returns the release versions of groupId:artifactId whose
// pom (<artifact>-<version>.pom) is stored, lowest first by
// CompareVersions. That is "the version exists" for the content-hash
// reads; snapshot versions are left out.
func ReleaseVersions(ctx context.Context, db store.DBTX, repository, groupID, artifactID string) ([]string, error) {
	all, err := ListArtifactFiles(ctx, db, repository, groupID, artifactID)
	if err != nil {
		return nil, err
	}
	var versions []string
	for _, f := range all {
		if !IsSnapshotVersion(f.Version) && f.Name == artifactID+"-"+f.Version+".pom" {
			versions = append(versions, f.Version)
		}
	}
	sort.SliceStable(versions, func(i, j int) bool { return CompareVersions(versions[i], versions[j]) < 0 })
	return versions, nil
}

// Open opens a stored file for reading (a pom or a jar, for the GC's keep
// closure). The caller closes it. It does not count as an access.
func Open(ctx context.Context, d *app.Deps, repository, relPath string) (*os.File, error) {
	volumePath, err := VolumePath(repository, relPath)
	if err != nil {
		return nil, err
	}
	f, _, err := d.Files.Open(ctx, volumePath)
	return f, err
}

// ContentHash returns the content hash recorded for a release, and whether
// there is one. name is groupId:artifactId. The rows are in the shared
// ledger (internal/contenthash), with the ecosystem "maven".
func ContentHash(ctx context.Context, db store.DBTX, repository, name, version string) (string, bool, error) {
	return contenthash.Lookup(ctx, db, repository, contenthash.Maven, name, version)
}

// HashKey names one content-hash row: a release of groupId:artifactId.
type HashKey struct {
	// Name is groupId:artifactId.
	Name, Version string
}

// ErrMoved: a path to delete has no row. The store changed since the
// caller planned the delete; nothing was deleted.
var ErrMoved = errors.New("maven: the store moved since the plan was computed")

// DeleteFiles deletes the given files of a repository together: all rows
// in one transaction, with the content-hash row of hash when it is set, and
// the files on the volume. It is the GC's delete of one coordinate (a
// release: every file of the version directory; a snapshot set: the files of
// one timestamp).
//
// When a path has no row, nothing is deleted and the error wraps ErrMoved
// with the Java service's sentence. Any other failure also leaves every row
// in place.
//
// Two processes: the rows are locked first, then the files are removed
// inside the transaction, then it commits. A publish of the same path waits
// for the commit and then writes a fresh file, so its file is never the one
// removed here. If the commit itself fails after the files are gone, the
// rows stay without files; the next delete of the same paths removes them.
func DeleteFiles(ctx context.Context, d *app.Deps, repository string, relPaths []string, hash *HashKey) error {
	volumePaths := make([]string, 0, len(relPaths))
	relOf := map[string]string{}
	for _, rel := range relPaths {
		vp, err := VolumePath(repository, rel)
		if err != nil {
			return fmt.Errorf("no such maven path %s to collect — the store moved since the plan was computed: %w", rel, ErrMoved)
		}
		if _, twice := relOf[vp]; !twice {
			relOf[vp] = rel
			volumePaths = append(volumePaths, vp)
		}
	}
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	locked, err := q.MavenLockFiles(ctx, store.MavenLockFilesParams{Repository: repository, Paths: volumePaths})
	if err != nil {
		return err
	}
	if len(locked) != len(volumePaths) {
		have := map[string]bool{}
		for _, p := range locked {
			have[p] = true
		}
		sort.Strings(volumePaths)
		for _, p := range volumePaths {
			if !have[p] {
				return fmt.Errorf("no such maven path %s to collect — the store moved since the plan was computed: %w", relOf[p], ErrMoved)
			}
		}
	}
	if _, err := q.MavenDeleteFiles(ctx, store.MavenDeleteFilesParams{Repository: repository, Paths: volumePaths}); err != nil {
		return err
	}
	if hash != nil {
		// In the transaction of the file rows: both go, or neither.
		if _, err := contenthash.Delete(ctx, tx, repository, contenthash.Maven, hash.Name, hash.Version); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// The rows are gone; the files follow. A file left behind (a failed
	// unlink) has no row: not served, taken by a later publish or delete.
	var failed error
	for _, p := range volumePaths {
		if err := d.Files.RemoveOrphan(ctx, p); err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}

// DeleteVersion deletes every file of one version directory
// (<group path>/<artifact>/<version>/) with the release's content-hash row,
// together. It returns the repository-relative paths it deleted; none when
// the version has no file (the content-hash row still goes). It is the
// purge's delete; version is the directory name (1.0-SNAPSHOT as a whole).
func DeleteVersion(ctx context.Context, d *app.Deps, repository, groupID, artifactID, version string) ([]string, error) {
	all, err := ListArtifactFiles(ctx, d.DB, repository, groupID, artifactID)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, f := range all {
		if f.Version == version {
			paths = append(paths, f.Path)
		}
	}
	if err := DeleteFiles(ctx, d, repository, paths, &HashKey{Name: groupID + ":" + artifactID, Version: version}); err != nil {
		return nil, err
	}
	return paths, nil
}

// DeleteContentHash deletes the content-hash row of a release whose files
// are gone already (the purge finds such rows). It reports whether there
// was one.
func DeleteContentHash(ctx context.Context, db store.DBTX, repository, name, version string) (bool, error) {
	return contenthash.Delete(ctx, db, repository, contenthash.Maven, name, version)
}

// ContentHashKeys returns every Maven content-hash row of a repository. The
// purge reads it: a row may name a version whose files are gone.
func ContentHashKeys(ctx context.Context, db store.DBTX, repository string) ([]HashKey, error) {
	rows, err := contenthash.ListRepository(ctx, db, repository, contenthash.Maven)
	if err != nil {
		return nil, err
	}
	out := make([]HashKey, 0, len(rows))
	for _, r := range rows {
		out = append(out, HashKey{Name: r.Name, Version: r.Version})
	}
	return out, nil
}

// hashRegistry tells the content-hash reads which versions of the hosted
// repository "maven" are published (contenthash.Provide): the release
// versions whose pom is stored. It reads the local store only.
type hashRegistry struct{}

// Has also needs the pom's file on the volume: a version whose file is
// gone is not published, so a CI run publishes it again and the publish
// puts the file back.
func (hashRegistry) Has(ctx context.Context, d *app.Deps, name, version string) (bool, error) {
	versions, err := hashRegistry{}.Versions(ctx, d, name)
	if err != nil {
		return false, err
	}
	for _, v := range versions {
		if v == version {
			groupID, artifactID, _ := strings.Cut(name, ":")
			path, err := VolumePath(contenthash.RepositoryOf(contenthash.Maven),
				strings.ReplaceAll(groupID, ".", "/")+"/"+artifactID+"/"+version+"/"+artifactID+"-"+version+".pom")
			if err != nil {
				return false, err
			}
			return d.Volume.Exists(path)
		}
	}
	return false, nil
}

// Versions: name is groupId:artifactId. Another shape has no version.
func (hashRegistry) Versions(ctx context.Context, d *app.Deps, name string) ([]string, error) {
	groupID, artifactID, ok := strings.Cut(name, ":")
	if !ok || groupID == "" || artifactID == "" {
		return nil, nil
	}
	return ReleaseVersions(ctx, d.DB, contenthash.RepositoryOf(contenthash.Maven), groupID, artifactID)
}

// Less: Maven's version order.
func (hashRegistry) Less(a, b string) bool { return CompareVersions(a, b) < 0 }
