package testkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/server"
	"qits.wohlben.eu/qits-artifacts-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// Database returns a pool on a fresh schema of the package's embedded
// Postgres with every migration block applied. A test without its database
// fails; it never skips.
func Database(t testing.TB) *db.Pool {
	t.Helper()
	url := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+schema+" cascade")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := migrations.Apply(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

// Volume returns a volume in a temp directory of the test. It does not
// fsync (blobfs.Store.Unsynced), as the tests' Postgres does not: under a
// memory limit with other writers, one publish's fsyncs took seconds, and a
// contract state of two publishes passed the verifier's 10 s (qits-4027).
// blobfs's own tests hold the fsyncs.
func Volume(t testing.TB) *blobfs.Store {
	t.Helper()
	v, err := blobfs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return v.Unsynced()
}

// Config is the configuration of a test service: the service's defaults,
// with the volume at dataDir.
func Config(dataDir string) config.Config {
	return config.Config{
		Domain:               Domain,
		DataDir:              dataDir,
		Limits:               config.DefaultLimits(),
		UploadIdleTimeout:    config.DefaultIdle,
		DownloadStallTimeout: config.DefaultIdle,
		TempMaxAge:           config.DefaultTempMaxAge,
		SeedRepositories:     true,
		Ingress:              config.Ingress{TLS: true, CORS: true},
		Mirror:               config.DefaultMirror(),
	}
}

// Options change the service a test starts.
type Options struct {
	// Families are the families to serve: the family under test, and
	// repositories.Family() when the test needs the seeded repositories
	// (testkit cannot import a family: the family's tests import testkit).
	Families []app.Family
	// Config changes the configuration before the service starts.
	Config func(*config.Config)
	// IdpRetryWindow is how long the gate retries an idp that does not
	// answer. Zero: the library's 45 s. Set it short in a test that stops
	// the idp.
	IdpRetryWindow time.Duration
	// Now, when set, is the service's clock (Deps.Now): a test that needs a
	// fixed publish time sets it. Nil: the real time.
	Now func() time.Time
	// Sessions, when set, changes the gate's session check before the service
	// starts: a test of an idp that fails, or of a session over time, sets
	// its HTTPClient, RetryWindow or Now.
	Sessions func(*auth.SessionGate)
}

// Env is a running service.
type Env struct {
	// URL is the service's address. Every request goes through the gate.
	URL  string
	Deps *app.Deps
	Idp  *Idp
	// Pool is the service's database, for a test that reads or seeds rows.
	Pool *db.Pool
	// Data is the volume's root directory.
	Data string
	// Handler is the whole handler, gate included, for httptest recorders.
	Handler http.Handler
	// Register registers the service's routes on another mux, as the
	// running server has them: for the API document check.
	Register func(mux app.Mux)
}

// Start runs the service for the test: the families' routes behind the real
// gate and the real publish guard, on a fresh database and volume. It calls
// each family's Start (so repositories.Family() seeds the ten repositories)
// and returns when the families' start work is over.
func Start(t testing.TB, opts Options) *Env {
	t.Helper()
	volume := Volume(t)
	cfg := Config(volume.Root())
	if opts.Config != nil {
		opts.Config(&cfg)
	}
	pool := Database(t)
	idp := NewIdp(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	validator := &auth.Validator{IdpURL: idp.URL}
	own := &auth.ClientCredentials{TokenURL: idp.URL + "/token", ClientID: OwnClientID, ClientSecret: OwnClientSecret}
	d := &app.Deps{
		Config: cfg,
		DB:     pool,
		Volume: volume,
		Files:  &files.Files{Volume: volume, DB: pool},
		Auth:   validator,
		Guard:  &ingress.PublishGuard{Validator: validator, Log: log},
		Log:    log,
		Now:    opts.Now,
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, f := range opts.Families {
		if f.Start == nil {
			continue
		}
		if err := f.Start(ctx, d); err != nil {
			t.Fatalf("starting %s: %v", f.Name, err)
		}
	}
	// The image repair removes rows that have no file in the store. A test
	// that writes such rows lost them when the repair was still running
	// (qits-4761).
	d.AwaitStartWork()
	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("volume", volume.Ping)
	sessions := &auth.SessionGate{Client: own, IdpURL: idp.URL, Domain: cfg.Domain, Log: log}
	if opts.Sessions != nil {
		opts.Sessions(sessions)
	}
	handler := ingress.Wrap(server.New(d, &probes, opts.Families), ingress.Options{
		Gate:     &auth.Normalizer{Validator: validator, Client: own, IdpURL: idp.URL, Domain: cfg.Domain, Log: log, RetryWindow: opts.IdpRetryWindow},
		Sessions: sessions,
		CORS:     cfg.Ingress.CORS,
		Domain:   cfg.Domain,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(func() {
		srv.Close()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Stop(stop)
	})
	return &Env{
		URL: srv.URL, Deps: d, Idp: idp, Pool: pool, Data: volume.Root(), Handler: handler,
		Register: func(mux app.Mux) {
			// A second guard: the families claim their surfaces again here.
			again := *d
			again.Guard = &ingress.PublishGuard{Validator: validator, Log: log}
			var p health.Registry
			server.Register(mux, &again, &p, opts.Families)
		},
	}
}

// Request sends a request with a bearer (none when empty) and returns the
// response with its body read. For other credentials or headers use Do.
func (e *Env) Request(t testing.TB, method, path, bearer string, body string) (*http.Response, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, e.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return e.Do(t, req)
}

// Do sends req as it is and returns the response with its body read. It
// follows no redirect.
func (e *Env) Do(t testing.TB, req *http.Request) (*http.Response, string) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}
