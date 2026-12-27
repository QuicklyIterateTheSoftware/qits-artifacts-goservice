// Command qits-artifacts-goservice is the platform's artifact registry in
// Go: Maven, npm, Go modules, OCI images, docs, SBOMs and daemon binaries as
// files on a volume, with their metadata in Postgres.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	internalcert "qits.wohlben.eu/qits-artifacts-goservice/internal/certificate"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/memlimit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/server"
	"qits.wohlben.eu/qits-artifacts-goservice/migrations"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-integrations-golib/trust"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, nil)
	stop()
	if err != nil {
		// The telemetry export is shut down by now: stderr is the one place
		// left that docker logs shows.
		fmt.Fprintf(os.Stderr, "qits-artifacts-goservice stopped: %v\n", err)
		os.Exit(1)
	}
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the addresses the server listens on: plain, and TLS (nil
// without a certificate). A missing setting is an error: there is no mode
// that starts without the database, the idp client or the domain.
func run(ctx context.Context, listening func(plain, secure net.Addr)) (err error) {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg, tokens)
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	exporting := true
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdown, exporting = func(context.Context) error { return nil }, false
	case err != nil:
		return err
	}
	defer shutdown(context.Background())
	log := newLogger(Publisher, exporting, os.Stderr)
	slog.SetDefault(log)
	if hard, soft := memlimit.Apply("/sys/fs/cgroup"); hard > 0 {
		log.Info("cgroup memory limit applied", "hardBytes", hard, "softBytes", soft)
	}
	// Runs before the shutdown above, so the cause also reaches the
	// telemetry endpoint.
	defer func() {
		if err != nil {
			log.Error("qits-artifacts-goservice stopped", "error", err)
		}
	}()

	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.Patience = cfg.DBRetryDeadline
	if _, err := migrations.Apply(ctx, pool); err != nil {
		return err
	}

	// The eventstream library's own database: the listeners' claims and
	// watermarks. The service publishes no event.
	esCfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		return err
	}
	esdb, err := db.Open(ctx, esCfg)
	if err != nil {
		return err
	}
	defer esdb.Close()
	esdb.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, esdb, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		return err
	}

	// The volume. Leftover temp files of a crashed upload go at start and
	// then every hour, only when old: a young one may be the other process's
	// (two processes share the volume during a deploy).
	volume, err := blobfs.Open(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("the volume at %s: %w", cfg.DataDir, err)
	}
	sweepTemp(volume, cfg.TempMaxAge, log)
	go every(ctx, tempSweepInterval, func() { sweepTemp(volume, cfg.TempMaxAge, log) })

	validator := auth.NewValidator()
	d := &app.Deps{
		Config: cfg,
		DB:     pool,
		Volume: volume,
		Files:  &files.Files{Volume: volume, DB: pool},
		Auth:   validator,
		Guard:  &ingress.PublishGuard{Validator: validator, Log: log},
		Tokens: tokens,
		Log:    log,
	}
	all := families.All()

	var listeners []eventstream.Listener
	for _, f := range all {
		if f.Listeners != nil {
			listeners = append(listeners, f.Listeners(d)...)
		}
	}
	if certificate != nil {
		listeners = append(listeners, internalcert.Listener(certificate))
	}
	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        newLogger("eventstream", exporting, os.Stderr),
		Publisher:     Publisher,
		Listeners:     listeners,
	})
	if err != nil {
		return err
	}
	go bus.Run(ctx)

	for _, f := range all {
		if f.Start == nil {
			continue
		}
		if err := f.Start(ctx, d); err != nil {
			return fmt.Errorf("starting %s: %w", f.Name, err)
		}
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)
	probes.AddReadiness("volume", volume.Ping)
	if certificate != nil {
		probes.AddReadiness("public-certificate", func(context.Context) error {
			if !certificate.Ready() {
				return errors.New("no public certificate yet")
			}
			return nil
		})
	}

	// The gate is always on, on both ports. There is no setting that turns
	// it off.
	handler := ingress.Wrap(server.New(d, &probes, all), ingress.Options{
		Gate:     &auth.Normalizer{Validator: validator, Client: tokens, Domain: cfg.Domain, Log: log},
		Sessions: &auth.SessionGate{Client: tokens, Domain: cfg.Domain, Log: log},
		CORS:     cfg.Ingress.CORS,
		Domain:   cfg.Domain,
	})
	if cfg.AccessLog != "" {
		out, err := os.OpenFile(cfg.AccessLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
		if err != nil {
			return fmt.Errorf("the access log: %w", err)
		}
		defer out.Close()
		handler = httpkit.AccessLog(out, handler)
	}

	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Hosts:         servedHosts(),
		Log:           log,
		// Running downloads and uploads get 30 s to end. With the 5 s below
		// and publicClaimWait it must fit in stop_grace_period
		// (.config/qits/deployments.yml), after which the container is killed.
		Linger: 30 * time.Second,
		// Without a certificate: stop at once. With one: tlsserve's 5 s,
		// so pooled clients move to the new task.
		ShutdownDelay: -1,
	}
	var secure net.Addr
	if certificate != nil {
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return err
		}
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = certificate, tl, 0, tl.Addr()
	}
	log.Info("qits-artifacts-goservice listening", "addr", plain.Addr().String(), "tls", secure != nil,
		"volume", cfg.DataDir)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	// The claims of the public prefixes (qits-4176), beside the service's
	// own server and never in its way. They release and drain
	// when ctx ends, alongside the server's own drain, or when the server
	// fails.
	claimCtx, stopClaim := context.WithCancel(ctx)
	claimed := startPublicClaim(claimCtx, cfg, tokens, d, log)
	err = tlsserve.Serve(ctx, handler, opts)
	stopClaim()
	stopFamilies(d, log)
	awaitPublicClaim(claimed, publicClaimWait, log)
	return err
}

// stopWait bounds app.Deps.Stop. No client is there any more, so the caches
// need it only to store a file that is complete.
// The public claim drains meanwhile.
const stopWait = 5 * time.Second

// stopFamilies ends the families' own work: the fetches from upstream.
func stopFamilies(d *app.Deps, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), stopWait)
	defer cancel()
	if err := d.Stop(ctx); err != nil {
		log.Warn("work of the families was cut at shutdown", "waited", stopWait, "error", err)
	}
}

// publicClaimWait bounds the wait for the claim's release and drain on
// shutdown: publicclaim's ReleaseGrace (1 s) and DrainTimeout (20 s), and
// some slack, as qits-githost-goservice.
var publicClaimWait = 25 * time.Second

// publicPrefixes are what is public, as .config/qits/public.yml and
// endpoints.yml declare it.
var publicPrefixes = []string{apk.PublicPrefix, daemons.PublicPrefix, daemons.QitsPrefix, oci.PublicPrefix}

// The two public entries; variables so that a test sees what each is given.
var serveQitsPublic, servePublicIngress = publicclaim.Serve, publicclaim.ServeIngress

// startPublicClaim registers publicPrefixes at qits-public (qits-4176) and at
// the public ingress (qits-5347), both at once, with one workload certificate
// and one publicHandler, until ctx ends. QITS_PUBLIC_CLAIM_ENABLED (default
// true) switches both. qits-public needs a public address (QITS_DOMAIN), the
// public ingress the variables the deployer hands over
// (QITS_PUBLIC_ENDPOINT_HOST and _PORT); with neither it returns nil. A
// failure only logs: the store serves without it, and the other entry goes on.
// The channel closes when both have released and drained.
func startPublicClaim(ctx context.Context, cfg config.Config, tokens trust.TokenSource, d *app.Deps, log *slog.Logger) <-chan struct{} {
	if !cfg.PublicClaim {
		log.Info("the public claim is off (QITS_PUBLIC_CLAIM_ENABLED=false)")
		return nil
	}
	claim := publicclaim.DefaultAddress() != ""
	if !claim {
		log.Info("no claim at qits-public: no public address (QITS_DOMAIN)")
		if os.Getenv(publicclaim.EnvEndpointHost) == "" && os.Getenv(publicclaim.EnvEndpointPort) == "" {
			return nil
		}
	}
	workload := &trust.Workload{URL: trust.WorkloadURL(), Tokens: tokens}
	go workload.Run(ctx)
	opts := publicclaim.Options{
		Prefixes: publicPrefixes,
		Handler:  publicHandler(d),
		Workload: workload,
		Log:      log,
	}
	var wg sync.WaitGroup
	start := func(entry string, serve func(context.Context, publicclaim.Options) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := serve(ctx, opts); err != nil {
				log.Error("the public claim did not start; the store serves without it", "entry", entry, "error", err)
			}
		}()
	}
	if claim {
		start("qits-public", serveQitsPublic)
	}
	start("public-ingress", servePublicIngress)
	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	return done
}

// publicHandler routes what the claims receive by prefix: the APK store's
// public routes, the listed public daemons and the one public image, the
// network-access companion (qits-2749). Nothing else is served: the claim's
// handler is not the service's own mux.
func publicHandler(d *app.Deps) http.Handler {
	apkPublic, cliPublic, companionPublic := apk.Public(d), daemons.Public(d), oci.Public(d)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		switch {
		case strings.HasPrefix(path, apk.PublicPrefix+"/"):
			apkPublic.ServeHTTP(w, r)
		case strings.HasPrefix(path, daemons.PublicPrefix+"/"):
			cliPublic.ServeHTTP(w, r)
		case strings.HasPrefix(path, oci.PublicPrefix+"/"):
			companionPublic.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// awaitPublicClaim waits for the claims to release and drain, at most wait.
func awaitPublicClaim(done <-chan struct{}, wait time.Duration, log *slog.Logger) {
	if done == nil {
		return
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		log.Warn("the public claim did not drain in time", "waited", wait)
	}
}

// certificateFromEnv holds the certificate in memory (qits-3258): the one
// the deployer hands over for `tls: wildcard` (QITS_TLS_CERT_FILE,
// QITS_TLS_KEY_FILE), then each new one from qits-certificates, fetched with
// the service's own bearer. tlsserve runs the holder's fetch loop. Nil: no
// file named, or TLS turned off with QITS_INGRESS_TLS_ENABLED=false. Without
// it the service serves 8080 only; the gate stays on.
func certificateFromEnv(cfg config.Config, tokens tlscert.TokenSource) (*tlscert.Holder, error) {
	if !cfg.Ingress.TLS {
		return nil, nil
	}
	return internalcert.FromEnv(tlscert.Options{Tokens: tokens})
}

// tempSweepInterval is how often leftover temp files are looked for again.
var tempSweepInterval = time.Hour

func sweepTemp(volume *blobfs.Store, maxAge time.Duration, log *slog.Logger) {
	n, err := volume.CleanTemp(maxAge)
	if err != nil {
		log.Warn("could not sweep the temp files", "error", err)
	}
	if n > 0 {
		log.Info("removed leftover temp files", "count", n)
	}
}

func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

// Publisher names this service to the event bus and in its logs: its
// application name, fixed.
const Publisher = "qits-artifacts-goservice"

// servedHosts passes QITS_SERVED_HOSTS through.
func servedHosts() []string {
	raw := strings.TrimSpace(os.Getenv("QITS_SERVED_HOSTS"))
	if raw == "" {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(h string) {
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		out = append(out, h)
	}
	for _, part := range strings.Split(raw, ",") {
		add(strings.ToLower(strings.TrimSpace(part)))
	}
	return out
}
