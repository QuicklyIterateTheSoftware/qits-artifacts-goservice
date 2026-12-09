// Package contenthash is the content-hash ledger and its read route:
// GET and HEAD /artifacts/content-hashes/<ecosystem>/<name>/-/<version|newest>
// (java-surface.md, 15.4).
//
// The ledger holds one row per published version that its publisher claimed
// a hash for. There is no PUT route: the hash arrives as the header
// X-Artifacts-Content-Hash on the Maven release pom PUT, the npm publish and
// the Go zip PUT. Those families call Record after they stored the version,
// and Delete when they delete it.
//
// MAVEN, NPM AND GOMOD MUST CALL Provide in their Register. The read route
// answers "does this version exist" and "which is the newest", and that is
// the registry's fact, not the ledger's (a version without a hash answers
// 200 with "contentHash": null). Without a provider for an ecosystem this
// package cannot know which versions are stored here: it then answers from
// the Java service while the upstream is on, and with a 500 when it is off.
// It never answers 404 in that case, because a client reads 404 as "not
// published, publish now".
//
// During the migration the Java service is asked on a local miss (the hash
// of a version copied from Java lives only in Java's ledger). A hash read
// there is copied into this ledger. Every call to d.Upstream is in askJava.
//
// Nothing here is on the volume: the ledger is metadata only.
package contenthash

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Mount is the family's path prefix. Everything below it that is not the
// read route is this package's catch-all 404. There is no DELETE rule.
const Mount = "/artifacts/content-hashes"

// Header carries the hash on a publish.
const Header = "X-Artifacts-Content-Hash"

// The three ecosystems of the ledger.
const (
	Maven = "maven"
	NPM   = "npm"
	Go    = "go"
)

// Newest is the version keyword that means "the highest stored version".
const Newest = "newest"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "contenthash", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{d}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// RepositoryOf is the hosted repository an ecosystem's publishes go to:
// maven, npm or go. It is "" for another word.
func RepositoryOf(ecosystem string) string {
	switch ecosystem {
	case Maven, NPM, Go:
		return ecosystem
	}
	return ""
}

var format = regexp.MustCompile(`^v[0-9]+:[a-z0-9-]+:[0-9a-f]{1,128}$`)

// Valid reports whether value has the shape v<n>:<alg>:<hex>. A publish
// with another value is a 400 with MalformedMessage, and stores nothing.
func Valid(value string) bool { return format.MatchString(value) }

// MalformedMessage is the sentence of the 400 for a value that is not Valid.
func MalformedMessage(value string) string {
	return fmt.Sprintf("%s '%s' is not v<n>:<alg>:<hex>", Header, value)
}

// ErrMalformed is what Record returns for a value that is not Valid. Check
// Valid before the publish stores anything, so this never happens.
var ErrMalformed = errors.New("contenthash: the value is not v<n>:<alg>:<hex>")

// Entry is one claim: this version has this hash.
type Entry struct {
	// Repository is the hosted repository; "" means RepositoryOf(Ecosystem).
	Repository string
	// Ecosystem is Maven, NPM or Go.
	Ecosystem string
	// Name: maven groupId:artifactId; the full npm name; the Go module path.
	Name    string
	Version string
	// Value is the header's value.
	Value string
}

// ConflictError: the version already records another hash. The family
// answers 409 with Error() as the message, in its own error shape. The
// artifact file is already stored at that point, as in the Java service.
type ConflictError struct{ Name, Version, Stored, New string }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("%s@%s already records content hash %s; this upload says %s", e.Name, e.Version, e.Stored, e.New)
}

// Record writes the claim after a publish stored the version. The first
// value of a version wins: no row yet stores it, the same value again is
// nil (a retried upload stays green), another value is a *ConflictError.
// Two processes may record the same version at once: the primary key
// decides, and the loser compares with the winner's row.
//
// While the upstream is on and this ledger has no row, the Java service is
// asked first with who's credential, and its hash, if any, is the stored
// value. So a hash that lives only in the Java ledger still gives the
// conflict. A Java failure other than "not found" is returned and nothing is
// written: answer 5xx, do not treat it as "no hash".
func Record(ctx context.Context, d *app.Deps, who upstream.Caller, e Entry) error {
	if !Valid(e.Value) {
		return ErrMalformed
	}
	if e.Repository == "" {
		e.Repository = RepositoryOf(e.Ecosystem)
	}
	if _, found, err := Lookup(ctx, d.DB, e.Repository, e.Ecosystem, e.Name, e.Version); err != nil {
		return err
	} else if !found && e.Repository == RepositoryOf(e.Ecosystem) {
		// The Java route reads only the three fixed repositories.
		got, err := askJava(upstream.Bounded(ctx), d, who, e.Ecosystem, e.Name, e.Version)
		if err != nil {
			return fmt.Errorf("contenthash: asking the Java service for %s@%s: %w", e.Name, e.Version, err)
		}
		if err := adopt(ctx, d.DB, e.Ecosystem, e.Name, got); err != nil {
			return err
		}
	}
	q := store.New(d.DB)
	key := store.ContenthashGetParams{Repository: e.Repository, Ecosystem: e.Ecosystem, PackageName: e.Name, Version: e.Version}
	// A second round only when a delete took the row between the two statements.
	for range 3 {
		n, err := q.ContenthashInsert(ctx, store.ContenthashInsertParams{
			Repository: e.Repository, Ecosystem: e.Ecosystem, PackageName: e.Name, Version: e.Version, Value: e.Value,
		})
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		stored, err := q.ContenthashGet(ctx, key)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if stored == e.Value {
			return nil
		}
		return &ConflictError{Name: e.Name, Version: e.Version, Stored: stored, New: e.Value}
	}
	return fmt.Errorf("contenthash: the row of %s@%s keeps changing", e.Name, e.Version)
}

// Lookup reads this ledger only (never the Java service). found is false
// when no hash is recorded for the version.
func Lookup(ctx context.Context, db store.DBTX, repository, ecosystem, name, version string) (value string, found bool, err error) {
	value, err = store.New(db).ContenthashGet(ctx, store.ContenthashGetParams{
		Repository: repository, Ecosystem: ecosystem, PackageName: name, Version: version,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

// Delete removes the row of one version, for the GC and the purge: call it
// with the transaction that deletes the version. It reports whether there
// was a row.
func Delete(ctx context.Context, db store.DBTX, repository, ecosystem, name, version string) (bool, error) {
	n, err := store.New(db).ContenthashDelete(ctx, store.ContenthashDeleteParams{
		Repository: repository, Ecosystem: ecosystem, PackageName: name, Version: version,
	})
	return n > 0, err
}

// DeletePackage removes the rows of every version of one name and returns
// how many there were.
func DeletePackage(ctx context.Context, db store.DBTX, repository, ecosystem, name string) (int64, error) {
	return store.New(db).ContenthashDeletePackage(ctx, store.ContenthashDeletePackageParams{
		Repository: repository, Ecosystem: ecosystem, PackageName: name,
	})
}

// Recorded is one row of the ledger.
type Recorded struct{ Version, Value string }

// List returns the recorded versions of one name, by version string.
func List(ctx context.Context, db store.DBTX, repository, ecosystem, name string) ([]Recorded, error) {
	rows, err := store.New(db).ContenthashListPackage(ctx, store.ContenthashListPackageParams{
		Repository: repository, Ecosystem: ecosystem, PackageName: name,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Recorded, 0, len(rows))
	for _, r := range rows {
		out = append(out, Recorded{Version: r.Version, Value: r.Value})
	}
	return out, nil
}

// Named is one row of the ledger with its package name.
type Named struct{ Name, Version, Value string }

// ListRepository returns every recorded version of one ecosystem in a
// repository, by name and version string. The purge reads it: a row may
// name a version whose files are gone.
func ListRepository(ctx context.Context, db store.DBTX, repository, ecosystem string) ([]Named, error) {
	rows, err := store.New(db).ContenthashListRepository(ctx, store.ContenthashListRepositoryParams{
		Repository: repository, Ecosystem: ecosystem,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Named, 0, len(rows))
	for _, r := range rows {
		out = append(out, Named{Name: r.PackageName, Version: r.Version, Value: r.Value})
	}
	return out, nil
}

// Registry is what a registry family (maven, npm, gomod) gives the read
// route: which versions of a name are published in its hosted repository
// (RepositoryOf), by the registry's own rule.
//
//   - maven: the release versions whose pom <artifactId>-<version>.pom is
//     stored; a snapshot version does not count, a version with only a jar
//     does not exist. name is groupId:artifactId.
//   - npm: the versions with a version row; dist-tags are never read.
//   - go: the versions with both .mod and .zip that parse as a Go version.
//     name is the module path in its real case.
type Registry interface {
	// Has reports whether name has the version, stored here.
	Has(ctx context.Context, d *app.Deps, name, version string) (bool, error)
	// Versions lists the versions of name stored here. "newest" is the
	// highest of them by Less.
	Versions(ctx context.Context, d *app.Deps, name string) ([]string, error)
	// Less reports whether a is older than b in the ecosystem's order
	// (Maven's version order; semver precedence for npm, where a version
	// that does not parse is lowest, and for Go).
	Less(a, b string) bool
}

var (
	registriesMu sync.RWMutex
	registries   = map[string]Registry{}
)

// Provide sets the registry of an ecosystem (Maven, NPM or Go). The owning
// family calls it in its Register. A nil r removes it.
func Provide(ecosystem string, r Registry) {
	registriesMu.Lock()
	defer registriesMu.Unlock()
	if r == nil {
		delete(registries, ecosystem)
		return
	}
	registries[ecosystem] = r
}

func registryOf(ecosystem string) Registry {
	registriesMu.RLock()
	defer registriesMu.RUnlock()
	return registries[ecosystem]
}

// javaAnswer is the 200 body of the Java route.
type javaAnswer struct {
	Version     string  `json:"version"`
	ContentHash *string `json:"contentHash"`
}

// askJava reads one version (or Newest) from the Java service. It returns
// nil, nil when the upstream is off or Java does not have it. Any other
// failure is an error: the caller must not read it as "absent".
func askJava(ctx context.Context, d *app.Deps, who upstream.Caller, ecosystem, name, version string) (*javaAnswer, error) {
	if !d.Upstream.Enabled() {
		return nil, nil
	}
	var got javaAnswer
	err := d.Upstream.GetJSON(ctx, who, Mount+"/"+ecosystem+"/"+escapeName(name)+"/-/"+url.PathEscape(version), 0, &got)
	switch {
	case errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
		return nil, nil
	case err != nil:
		return nil, err
	case got.Version == "":
		return nil, fmt.Errorf("%w: the content-hash answer names no version", upstream.ErrBroken)
	}
	return &got, nil
}

// escapeName writes a name as path segments: the slashes stay, each segment
// is percent-encoded.
func escapeName(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// adopt copies a hash read from the Java service into this ledger, unless a
// row is there. A value that is not Valid is not copied.
func adopt(ctx context.Context, db store.DBTX, ecosystem, name string, got *javaAnswer) error {
	if got == nil || got.ContentHash == nil || !Valid(*got.ContentHash) {
		return nil
	}
	_, err := store.New(db).ContenthashInsert(ctx, store.ContenthashInsertParams{
		Repository: RepositoryOf(ecosystem), Ecosystem: ecosystem, PackageName: name, Version: got.Version, Value: *got.ContentHash,
	})
	return err
}

// Adopt copies the hash that the Java service records for one version into
// this ledger, unless a row is there. A family calls it when it copies a
// version from the Java service without a client read (a backfill).
//
// Nothing to copy is nil: the upstream is off, Java has no such version, or
// Java has no hash for it. A Java failure other than "not found" is
// returned: call again later.
func Adopt(ctx context.Context, d *app.Deps, who upstream.Caller, ecosystem, name, version string) error {
	if _, found, err := Lookup(ctx, d.DB, RepositoryOf(ecosystem), ecosystem, name, version); err != nil || found {
		return err
	}
	got, err := askJava(ctx, d, who, ecosystem, name, version)
	if err != nil || got == nil {
		return err
	}
	got.Version = version
	return adopt(ctx, d.DB, ecosystem, name, got)
}
