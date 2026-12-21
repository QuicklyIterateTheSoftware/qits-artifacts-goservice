package oci

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/handlers"
	registrymw "github.com/distribution/distribution/v3/registry/middleware/registry"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/reference"
	"github.com/jackc/pgx/v5/pgxpool"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Root is the OCI engine's directory on the volume: /data/oci. It is the
// one place the service does not lay files out itself: CNCF distribution's
// filesystem driver keeps its digest store there.
const Root = "oci"

// storeRoot is where distribution keeps everything, below Root.
const storeRoot = "/docker/registry/v2"

// BlobFile is the volume path of a blob's bytes, for a reader that checks
// the store (the pin check of internal/backfill). hex is the sha256 without
// "sha256:". Only this package writes there.
func BlobFile(hex string) (string, error) {
	if len(hex) < 2 || strings.Contains(hex, "/") {
		return "", blobfs.ErrBadPath
	}
	return blobfs.JoinPath(Root, strings.TrimPrefix(storeRoot, "/"), "blobs", "sha256", hex[:2], hex, "data")
}

// secretFile holds the key that signs the upload state in a Location URL.
// Both processes of a deploy and every later process must use the same key,
// or a chunked upload could not go on in another process.
const secretFile = "qits-upload-secret"

// Driver opens distribution's filesystem driver rooted at Root on the
// volume. The registry itself uses the driver that handlers.App builds from
// the same directory (Registry.driver); this one is for a caller that only
// needs the files.
func Driver(volume *blobfs.Store) (storagedriver.StorageDriver, error) {
	dir, err := volume.Abs(Root)
	if err != nil {
		return nil, err
	}
	return filesystem.New(filesystem.DriverParameters{RootDirectory: dir, MaxThreads: 100}), nil
}

// database is what the registry needs of the service's database: queries,
// transactions, and one connection of its own for an advisory lock.
// *db.Pool of qits-integrations-golib is one.
type database interface {
	app.DB
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

// Registry is the OCI registry of one volume: distribution's HTTP handler,
// the storage API behind it, and the rows in Postgres. The explorer and the
// GC use its exported methods; the HTTP side is ServeHTTP.
type Registry struct {
	volume   *blobfs.Store
	db       database
	limits   config.Limits
	mirror   config.Mirror
	upstream *proxyhttp.Client
	idle     time.Duration // upload idle timeout
	stall    time.Duration // download stall timeout
	log      *slog.Logger
	now      func() time.Time

	tokenMu sync.Mutex
	tokens  map[string]cachedToken

	// tagListMu guards tagLists: the upstream tag lists of mirrored images,
	// by <repository>/<image> (mirror_tags.go).
	tagListMu sync.Mutex
	tagLists  map[string]cachedTagList

	// app is distribution's handler. ns and driver are the same objects it
	// works on, handed out by the capture middleware below.
	app    *handlers.App
	ns     distribution.Namespace
	driver storagedriver.StorageDriver
	dir    string // absolute path of <volume>/oci
}

const captureName = "qits-capture"

// handlers.App keeps its registry and its driver in private fields. A
// registry middleware is the one public hook that gets both, so this one
// changes nothing and only hands the two values out.
func init() {
	err := registrymw.Register(captureName, func(_ context.Context, ns distribution.Namespace, d storagedriver.StorageDriver, opts map[string]any) (distribution.Namespace, error) {
		g, ok := opts["into"].(*Registry)
		if !ok {
			return nil, fmt.Errorf("%s: option 'into' must be a *Registry", captureName)
		}
		g.ns, g.driver = ns, d
		return ns, nil
	})
	if err != nil {
		panic(err)
	}
}

// registries holds one Registry per volume of this process.
var registries sync.Map // *blobfs.Store -> *entry

type entry struct {
	once sync.Once
	reg  *Registry
	err  error
}

// For returns the registry on d's volume. The first call builds it; later
// calls, also from other families (explorer, gc, purge), get the same one.
func For(d *app.Deps) (*Registry, error) {
	if d == nil || d.Volume == nil {
		return nil, errors.New("oci: no volume")
	}
	v, _ := registries.LoadOrStore(d.Volume, &entry{})
	e := v.(*entry)
	e.once.Do(func() { e.reg, e.err = open(d) })
	return e.reg, e.err
}

func open(d *app.Deps) (*Registry, error) {
	db, ok := d.DB.(database)
	if !ok {
		return nil, errors.New("oci: the database cannot hand out a connection for the store lock")
	}
	dir, err := d.Volume.Abs(Root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("oci: %w", err)
	}
	secret, err := uploadSecret(d.Volume)
	if err != nil {
		return nil, err
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	bridgeLogs(log)
	if d.Config.SeedRepositories {
		if err := SeedMirrorUpstreams(context.Background(), d.DB); err != nil {
			return nil, fmt.Errorf("oci: seed mirror upstreams: %w", err)
		}
	}
	g := &Registry{
		volume: d.Volume, db: db, limits: d.Config.Limits, mirror: d.Config.Mirror,
		upstream: proxyhttp.NewClient(), tokens: map[string]cachedToken{}, tagLists: map[string]cachedTagList{},
		idle: d.Config.UploadIdleTimeout, stall: d.Config.DownloadStallTimeout,
		log: log, now: d.Clock, dir: dir,
	}
	cfg := &configuration.Configuration{}
	cfg.Storage = configuration.Storage{
		"filesystem": configuration.Parameters{"rootdirectory": dir, "maxthreads": 100},
		// Deletion is on for the storage API (the GC). On the wire every
		// DELETE is refused before it gets here (ServeHTTP).
		"delete": configuration.Parameters{"enabled": true},
		// The filesystem driver has no URL to redirect a blob GET to.
		"redirect": configuration.Parameters{"disable": true},
		// The built-in upload purge is a goroutine that takes no lock. The
		// family runs its own (PurgeUploads).
		"maintenance": configuration.Parameters{"uploadpurging": map[any]any{"enabled": false}},
		// No "cache" key, on purpose: with the in-memory blob-descriptor
		// cache a sweep leaves the registry able to accept a manifest whose
		// layer is gone (TestTheDescriptorCacheStaysOff). Two processes on
		// one volume could not share it anyway.
	}
	cfg.HTTP.Secret = secret
	// Location headers are paths, as in the Java service: the same answer
	// is right on 443 and on 8080, whatever the client dialled.
	cfg.HTTP.RelativeURLs = true
	cfg.Middleware = map[string][]configuration.Middleware{
		"registry": {{Name: captureName, Options: configuration.Parameters{"into": g}}},
	}
	// NewApp panics on a bad configuration. It starts no listener, no
	// tracing and no metrics server: those are in registry.NewRegistry,
	// which is never called.
	if err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("oci: distribution refused its configuration: %v", p)
			}
		}()
		g.app = handlers.NewApp(context.Background(), cfg)
		return nil
	}(); err != nil {
		return nil, err
	}
	if g.ns == nil || g.driver == nil {
		return nil, errors.New("oci: distribution did not hand out its storage (the capture middleware did not run)")
	}
	return g, nil
}

// uploadSecret reads the key on the volume, or makes it. Two processes that
// start at once both end with the key of the one that wrote first.
func uploadSecret(volume *blobfs.Store) (string, error) {
	rel, err := blobfs.Join(Root, secretFile)
	if err != nil {
		return "", err
	}
	for range 2 {
		if f, _, err := volume.OpenFile(rel); err == nil {
			raw := make([]byte, 128)
			n, _ := f.Read(raw)
			f.Close()
			if s := strings.TrimSpace(string(raw[:n])); len(s) >= 32 {
				return s, nil
			}
			return "", errors.New("oci: the upload secret on the volume is damaged: " + rel)
		} else if !errors.Is(err, blobfs.ErrNotFound) {
			return "", err
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return "", err
		}
		_, err := volume.Write(context.Background(), rel, strings.NewReader(hex.EncodeToString(key)+"\n"), blobfs.CreateOnly, blobfs.WriteOptions{})
		if err != nil && !errors.Is(err, blobfs.ErrExists) {
			return "", err
		}
		// Read it back: the other process may have won.
	}
	return "", errors.New("oci: could not make the upload secret")
}

// queries are the sqlc queries on the pool.
func (g *Registry) queries() *store.Queries { return store.New(g.db) }

// repository opens distribution's view of one name (<repository>/<image>).
func (g *Registry) repository(ctx context.Context, name string) (distribution.Repository, error) {
	named, err := reference.WithName(name)
	if err != nil {
		return nil, err
	}
	return g.ns.Repository(ctx, named)
}

// split cuts a wire name into the repository (first part) and the image.
func split(name string) (repository, image string, ok bool) {
	repository, image, ok = strings.Cut(name, "/")
	return repository, image, ok && repository != "" && image != ""
}
