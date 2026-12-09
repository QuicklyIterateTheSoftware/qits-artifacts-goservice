package gomod

// The Go API of this family, for the GC, the explorer and the purge. It
// reads and deletes; it never asks the Java service. The content-hash reads
// get their facts through contenthash.Provide (registry, below).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/mod/modfile"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// File is one stored file of a version.
type File struct {
	Kind      string // KindInfo, KindMod or KindZip
	Path      string // on the volume; the key of its stored_file row
	SHA256    string
	SizeBytes int64
	// CreatedAt is when the file was published. For a copy from the Java
	// service it is the time that service gave (zip) or the time of the copy.
	CreatedAt time.Time
	// StoredAt is when the bytes arrived on this volume. The GC grace window reads it.
	StoredAt   time.Time
	AccessedAt *time.Time // nil: never read
	Source     string     // files.SourcePublish or files.SourceUpstream
}

// StoredVersion is one module version with its files: the GC's identity
// "<module>@<version>".
type StoredVersion struct {
	Repository, Module, Version string
	Files                       []File
}

// Published says whether the version is visible: it has a .mod and a .zip.
func (v StoredVersion) Published() bool {
	have := 0
	for _, f := range v.Files {
		switch f.Kind {
		case KindMod:
			have |= 1
		case KindZip:
			have |= 2
		}
	}
	return have == 3
}

// SizeBytes is the sum of the files' sizes.
func (v StoredVersion) SizeBytes() (n int64) {
	for _, f := range v.Files {
		n += f.SizeBytes
	}
	return n
}

// StampedAt is the newest CreatedAt of the files.
func (v StoredVersion) StampedAt() (t time.Time) {
	for _, f := range v.Files {
		if f.CreatedAt.After(t) {
			t = f.CreatedAt
		}
	}
	return t
}

// NewestStoredAt is the newest StoredAt of the files.
func (v StoredVersion) NewestStoredAt() (t time.Time) {
	for _, f := range v.Files {
		if f.StoredAt.After(t) {
			t = f.StoredAt
		}
	}
	return t
}

// LastAccessAt is the newest of every CreatedAt and AccessedAt.
func (v StoredVersion) LastAccessAt() time.Time {
	t := v.StampedAt()
	for _, f := range v.Files {
		if f.AccessedAt != nil && f.AccessedAt.After(t) {
			t = *f.AccessedAt
		}
	}
	return t
}

// ListVersions returns every version of a repository that has a stored
// file, ordered by module path and version text (byte order). Versions that are not
// visible yet (one file only) are in the list; ask Published.
func ListVersions(ctx context.Context, db store.DBTX, repository string) ([]StoredVersion, error) {
	rows, err := store.New(db).GomodListFiles(ctx, repository)
	if err != nil {
		return nil, err
	}
	var out []StoredVersion
	for _, row := range rows {
		if n := len(out); n == 0 || out[n-1].Module != row.ModulePath || out[n-1].Version != row.Version {
			out = append(out, StoredVersion{Repository: repository, Module: row.ModulePath, Version: row.Version})
		}
		f := File{Kind: row.Kind, Path: row.Path, SHA256: row.Sha256, SizeBytes: row.SizeBytes,
			CreatedAt: row.CreatedAt.Time, StoredAt: row.StoredAt.Time, Source: row.Source}
		if row.AccessedAt.Valid {
			f.AccessedAt = &row.AccessedAt.Time
		}
		last := &out[len(out)-1]
		last.Files = append(last.Files, f)
	}
	return out, nil
}

// Module is one module path with the totals of its versions.
type Module struct {
	Path           string
	Versions       int // published versions only
	Files          int
	SizeBytes      int64
	NewestStoredAt time.Time
}

// ListModules returns the modules of a repository, ordered by path (byte order).
func ListModules(ctx context.Context, db store.DBTX, repository string) ([]Module, error) {
	versions, err := ListVersions(ctx, db, repository)
	if err != nil {
		return nil, err
	}
	var out []Module
	for _, v := range versions {
		if n := len(out); n == 0 || out[n-1].Path != v.Module {
			out = append(out, Module{Path: v.Module})
		}
		m := &out[len(out)-1]
		if v.Published() {
			m.Versions++
		}
		m.Files += len(v.Files)
		m.SizeBytes += v.SizeBytes()
		if t := v.NewestStoredAt(); t.After(m.NewestStoredAt) {
			m.NewestStoredAt = t
		}
	}
	return out, nil
}

// PublishedVersions returns the visible versions of one module, lowest
// first.
func PublishedVersions(ctx context.Context, db store.DBTX, repository, module string) ([]Version, error) {
	rows, err := store.New(db).GomodFilesOfModule(ctx, store.GomodFilesOfModuleParams{Repository: repository, ModulePath: module})
	if err != nil {
		return nil, err
	}
	return published(rows), nil
}

// Coordinate is one "require <module> <version>" of a go.mod.
type Coordinate struct{ Module, Version string }

var (
	// ErrNoSuchVersion: the version has no row here.
	ErrNoSuchVersion = errors.New("gomod: no such version")
	// ErrNoGoMod: the version has no stored .mod. The keep closure reads it as a gap.
	ErrNoGoMod = errors.New("it has no stored go.mod")
	// ErrGoModUnreadable: the .mod could not be read from the volume. A gap.
	ErrGoModUnreadable = errors.New("its go.mod could not be read")
	// ErrGoModInvalid: the .mod does not parse. A gap.
	ErrGoModInvalid = errors.New("its go.mod does not parse")
)

// Requirements returns every requirement of a version's go.mod, direct and
// indirect, in file order: the edges of the GC keep closure. replace and
// exclude are not applied. The parse is strict: a go.mod that
// golang.org/x/mod/modfile refuses, or a requirement whose path or version
// is not valid here, is ErrGoModInvalid, so that a closure that cannot be
// completed is never read as a small closure.
func Requirements(ctx context.Context, d *app.Deps, repository, module, version string) ([]Coordinate, error) {
	rows, err := d.Queries().GomodFilesOfVersion(ctx, store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version})
	if err != nil {
		return nil, err
	}
	mod, ok := kindsOf(rows)[KindMod]
	if !ok {
		return nil, ErrNoGoMod
	}
	f, _, err := d.Volume.OpenFile(mod.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGoModUnreadable, err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxModBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGoModUnreadable, err)
	}
	if len(raw) > MaxModBytes {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrGoModUnreadable, MaxModBytes)
	}
	return ParseRequirements(raw)
}

// ParseRequirements reads the requirements of a go.mod. See Requirements.
func ParseRequirements(goMod []byte) ([]Coordinate, error) {
	parsed, err := modfile.Parse("go.mod", goMod, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGoModInvalid, err)
	}
	out := make([]Coordinate, 0, len(parsed.Require))
	for _, r := range parsed.Require {
		if why := CheckModulePath(r.Mod.Path); why != "" {
			return nil, fmt.Errorf("%w: require %s: %s", ErrGoModInvalid, r.Mod.Path, why)
		}
		if _, ok := ParseVersion(r.Mod.Version); !ok {
			return nil, fmt.Errorf("%w: require %s %s: not a canonical version", ErrGoModInvalid, r.Mod.Path, r.Mod.Version)
		}
		out = append(out, Coordinate{r.Mod.Path, r.Mod.Version})
	}
	return out, nil
}

// DeleteVersion deletes one version: its files on the volume, their
// stored_file rows, this family's rows and the content hash, together. It
// takes the version's lock, so a publish of one of its files at the same
// moment waits and then answers 409 "removed during the publish".
// ErrNoSuchVersion when there is nothing to delete.
func DeleteVersion(ctx context.Context, d *app.Deps, repository, module, version string) error {
	return DeleteVersionIf(ctx, d, repository, module, version, nil)
}

// DeleteVersionIf is DeleteVersion with a last check under the version's
// lock, for the GC. allow gets the version as it is stored now (a version
// with a lock row and no file has no Files). When allow returns an error,
// nothing is deleted and that error is returned. No publish can add a file
// between the check and the delete. A nil allow deletes always.
func DeleteVersionIf(ctx context.Context, d *app.Deps, repository, module, version string, allow func(StoredVersion) error) error {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	key := store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version}
	if _, err := q.GomodLockVersion(ctx, store.GomodLockVersionParams(key)); errors.Is(err, pgx.ErrNoRows) {
		return ErrNoSuchVersion
	} else if err != nil {
		return err
	}
	rows, err := q.GomodFilesOfVersion(ctx, key)
	if err != nil {
		return err
	}
	if allow != nil {
		now := StoredVersion{Repository: repository, Module: module, Version: version}
		for _, row := range rows {
			f := File{Kind: row.Kind, Path: row.Path, SHA256: row.Sha256, SizeBytes: row.SizeBytes,
				CreatedAt: row.CreatedAt.Time, StoredAt: row.StoredAt.Time, Source: row.Source}
			if row.AccessedAt.Valid {
				f.AccessedAt = &row.AccessedAt.Time
			}
			now.Files = append(now.Files, f)
		}
		if err := allow(now); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if _, err := q.DeleteStoredFile(ctx, row.Path); err != nil { // the gomod_file row goes with it
			return err
		}
	}
	if _, err := q.GomodDeleteVersion(ctx, store.GomodDeleteVersionParams(key)); err != nil {
		return err
	}
	if _, err := contenthash.Delete(ctx, tx, repository, contenthash.Go, module, version); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// The rows are gone; the files follow, unless a publish took a path
	// again (files.RemoveOrphan). A file left behind has no row.
	var failed error
	for _, row := range rows {
		if err := d.Files.RemoveOrphan(ctx, row.Path); err != nil && failed == nil {
			failed = err
		}
	}
	return failed
}

// registry tells internal/contenthash which versions of a module are
// published in this store: those with a .mod and a .zip.
type registry struct{}

func (registry) Has(ctx context.Context, d *app.Deps, name, version string) (bool, error) {
	if _, ok := ParseVersion(version); !ok {
		return false, nil
	}
	rows, err := d.Queries().GomodFilesOfVersion(ctx, store.GomodFilesOfVersionParams{Repository: contenthash.RepositoryOf(contenthash.Go), ModulePath: name, Version: version})
	byKind := kindsOf(rows)
	if err != nil || !visible(byKind) {
		return false, err
	}
	// A version whose zip is gone from the volume is not published: a CI
	// run publishes it again and the publish puts the file back.
	return d.Volume.Exists(byKind[KindZip].Path)
}

func (registry) Versions(ctx context.Context, d *app.Deps, name string) ([]string, error) {
	versions, err := PublishedVersions(ctx, d.DB, contenthash.RepositoryOf(contenthash.Go), name)
	out := make([]string, 0, len(versions))
	for _, v := range versions {
		out = append(out, v.Text)
	}
	return out, err
}

// Less: plain precedence; a text that is no version is the lowest.
func (registry) Less(a, b string) bool {
	x, okA := ParseVersion(a)
	y, okB := ParseVersion(b)
	if !okA || !okB {
		return !okA && okB
	}
	return x.Compare(y) < 0
}
