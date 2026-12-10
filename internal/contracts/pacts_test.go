package contracts_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/certificate"
	gcpins "qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	cigoldenmasters "qits.wohlben.eu/qits-ci-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-golden-masters"
	workspacesgoldenmasters "qits.wohlben.eu/qits-workspaces-golden-masters"
)

// ownPacts are this service's calls to other services, each built from the
// provider's golden masters:
//
//   - qits-idp: the libraries' calls (the validator, the service's own
//     token, the gate's grant and its two introspections);
//   - qits-events: the bus, and the catch-up reads of the release-origin
//     listener, which starts at the beginning of the log, and of the
//     certificate listener;
//   - qits-certificates: the fetch of the certificate held in memory
//     (qits-3258);
//   - the Java qits-artifacts-service: the copy on a local miss
//     (internal/upstream). Temporary: it goes with the upstream.
//   - the five pin sources of the GC (qits-deployments, qits-ci,
//     qits-maintenance, qits-workspaces, qits-projects; java-surface.md
//     Part 19 section 1): one pact each, see pinSourcePacts.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return append([]contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{
			Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
			// The gate: a caller's client pair, a qits_tok_ value, and the
			// browser session on the API document and the docs files.
			Grant: auth.PactGrant, IntrospectToken: auth.PactIntrospectToken, IntrospectSession: auth.PactIntrospectSession,
		}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: releaseorigin.ConsumerID, Names: []string{releaseorigin.EventName}, ReplayFromEpoch: true},
				{ConsumerID: certificate.ListenerID, Names: certificate.Events},
			},
		}),
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch}),
		upstreamPact(t),
	}, pinSourcePacts(t)...)
}

// pinClient is the call site of the GC's five pin reads, as the call guard
// names it.
const pinClient = "internal/gc/pins.Reader.get"

// pinSourcePacts are the GC's reads of its five pin sources, one pact per
// source. A plan or a sweep without supplied pins makes all five (the Java
// pacts name getGcPlan as the trigger, and so do these).
//
// Each row runs the real reader against the mock: the source of the row at
// the mock, the other four at an address nothing listens on, since a run
// always asks all five. The row passes when its source answered with keeps.
// A row binds only the members the reader reads.
//
// qits-ci, qits-workspaces and qits-projects publish their golden masters as
// a Go module. qits-deployments and qits-maintenance publish maven and npm
// packages only, so their recordings are copied from the maven jars
// (eu.wohlben.qits:qits-deployments-golden-masters:2026.1208.124713,
// qits-maintenance-golden-masters:2026.1207.134310, the versions the Java
// service builds its pacts from) into testdata/: the index whole, and the one
// answer the row reads. Replace each copy with the module when its provider
// publishes one.
func pinSourcePacts(t *testing.T) []contracts.ConsumerPact {
	root := contracts.RepositoryRoot(".")
	decl, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	copied := func(module string) fs.FS {
		return os.DirFS(filepath.Join(root, "internal", "contracts", "testdata", module))
	}
	// read runs one GC pin read with source i at the mock and returns that
	// source's entry in the report.
	read := func(ctx context.Context, i int, base string) gcpins.Source {
		const nowhere = "http://127.0.0.1:1"
		at := [5]settings.PinSource{}
		for j := range at {
			at[j] = settings.PinSource{BaseURL: nowhere, Timeout: 5 * time.Second}
		}
		at[i].BaseURL = base
		s := settings.Defaults("example.org")
		s.Deployments, s.CI, s.Maintenance, s.Workspaces, s.Projects = at[0], at[1], at[2], at[3], at[4]
		return gcpins.NewReader(&app.Deps{}, s).Read(ctx, nil).Sources[i]
	}
	pact := func(golden *contracts.GoldenMasters, i int, state, operationID, suffix string, anyLength []string, consumes ...string) contracts.ConsumerPact {
		return golden.Pact(t, decl.Repository, nil, contracts.GoldenRow{
			Trigger: contracts.OnOperation("getGcPlan"), State: state, OperationID: operationID, Client: pinClient,
			Consumes: consumes, AnyLength: anyLength,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got := read(ctx, i, base+strings.TrimSuffix(op.Path, suffix))
				if !got.Answered || len(got.Keeps) == 0 {
					return fmt.Errorf("the pin source did not answer with keeps: %+v", got)
				}
				return nil
			},
		})
	}
	return []contracts.ConsumerPact{
		pact(contracts.MustReadGoldenMasters(t, copied("qits-deployments-golden-masters"), "qits-deployments-service"), 0,
			"an application deployed in an environment", "listPins", "/pins",
			// An application usually pins two versions: current and rollback.
			[]string{"pins[].shas"},
			"pins[].applicationName", "pins[].shas[]"),
		pact(contracts.MustReadGoldenMasters(t, cigoldenmasters.FS, "qits-ci-service"), 1,
			"a pinned daemon", "getDaemonPin", "/daemon", nil,
			"daemonName", "daemonVersion", "previousDaemonVersion", "source"),
		pact(contracts.MustReadGoldenMasters(t, copied("qits-maintenance-golden-masters"), "qits-maintenance-service"), 2,
			"manifests that pin artifacts", "listDependencyPins", "/pins", nil,
			"pins[].ecosystem", "pins[].name", "pins[].version"),
		pact(contracts.MustReadGoldenMasters(t, workspacesgoldenmasters.FS, "qits-workspaces-goservice"), 3,
			"a configured workspace image", "listLaunchPins", "/pins", nil,
			"pins[].image", "pins[].version"),
		pact(contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-service"), 4,
			"an agent launch image in use", "listLaunchPins", "/pins", nil,
			"pins[].image", "pins[].version"),
	}
}

// ownToken is a fixed token as the service's own bearer: every request to
// the Java service carries it.
type ownToken string

func (o ownToken) Token(context.Context) (string, error) { return string(o), nil }

// upstreamClient is the call site of every request to the Java service, as
// the call guard names it.
const upstreamClient = "internal/upstream.Client.send"

// upstreamPact is what this service asks the Java service on a local miss,
// built from the Java golden masters in golden-masters/ (they are the Java
// service's own recordings). One row per kind of call the client makes:
// a presence check (HEAD), a copy (GET) and a JSON read.
//
// SEAM FOR THE FAMILIES: a family whose route asks the Java service for
// something these rows do not cover (another answer it reads fields of) adds
// a row here, with its route's operation as the trigger.
func upstreamPact(t *testing.T) contracts.ConsumerPact {
	root := contracts.RepositoryRoot(".")
	decl, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	java := contracts.MustReadGoldenMasters(t, os.DirFS(root), "qits-artifacts-service")
	client := func(base string) (*upstream.Client, error) {
		volume, err := blobfs.Open(t.TempDir())
		if err != nil {
			return nil, err
		}
		return upstream.New(upstream.Options{
			Origin: base, Domain: "platform.test", Tokens: ownToken("the-service-token"),
			Store: volume, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
	}
	who := upstream.Service()
	return java.Pact(t, decl.Repository, nil,
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("headDaemon"), State: "a daemon with two versions", OperationID: "headDaemon",
			Variant: "(a presence check on a local miss)", Client: upstreamClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(base)
				if err != nil {
					return err
				}
				there, _, err := c.Exists(ctx, who, op.Example(op.Path))
				if err == nil && !there {
					err = errors.New("the presence check says absent")
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("headDaemon"), State: "a daemon nothing has published", OperationID: "headDaemon",
			Variant: "(a presence check of what Java does not have)", Client: upstreamClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(base)
				if err != nil {
					return err
				}
				there, _, err := c.Exists(ctx, who, op.Example(op.Path))
				if err == nil && there {
					err = errors.New("the presence check says present")
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getDaemon"), State: "a daemon with two versions", OperationID: "getDaemon",
			Variant: "(the copy on a local miss)", Client: upstreamClient,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(base)
				if err != nil {
					return err
				}
				got, err := c.Fetch(ctx, who, op.Example(op.Path), blobfs.WriteOptions{MaxBytes: 1 << 20})
				if err != nil {
					return err
				}
				got.Temp.Discard()
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("listReleaseOrigins"), State: "a release origin recorded for a version", OperationID: "listReleaseOrigins",
			Variant: "(the origins Java has)", Client: upstreamClient,
			// Not releaseRequestQualifiedId: it is null in one recorded
			// element, which the Go kit cannot write as a matcher yet. The
			// copy reads it and takes null.
			Consumes: []string{"origins[].packageType", "origins[].packageName", "origins[].version",
				"origins[].repositoryName", "origins[].recordedAt"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, err := client(base)
				if err != nil {
					return err
				}
				var got struct {
					Origins []struct {
						PackageType, PackageName, Version string
					} `json:"origins"`
				}
				path := op.Example(op.Path) + "?packageName=" + op.Params["packageName"] + "&packageType=" + op.Params["packageType"]
				if err := c.GetJSON(ctx, who, path, 0, &got); err != nil {
					return err
				}
				if len(got.Origins) == 0 || got.Origins[0].PackageName != op.Params["packageName"] {
					return fmt.Errorf("the origins read are %+v", got.Origins)
				}
				return nil
			},
		},
	)
}

// TestOwnPacts runs each pact against a mock of its provider and holds
// pacts/*.json to it. QITS_GOLDEN_UPDATE=true rewrites the files.
func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes an outbound call that no
// pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t), Excluded: map[string]string{
		"internal/contracts/states.Context.Send": "test support: a provider state's set-up calls this service itself, never another one",
	}})
}
