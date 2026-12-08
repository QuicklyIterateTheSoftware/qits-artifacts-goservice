package contracts_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

// ownPacts are this service's calls to other services, each built from the
// provider's golden masters:
//
//   - qits-idp: the libraries' calls (the validator, the service's own
//     token, the gate's grant and its two introspections);
//   - qits-events: the bus, and the catch-up reads of the release-origin
//     listener, which starts at the beginning of the log;
//   - the Java qits-artifacts-service: the copy on a local miss
//     (internal/upstream). Temporary: it goes with the upstream.
//
// SEAM FOR THE GC FAMILY: its five pin sources (qits-ci, qits-deployments,
// qits-maintenance, qits-projects, qits-workspaces; java-surface.md Part 19
// section 1) get one pact each here when internal/gc makes the calls: add
// the provider's golden-masters module to go.mod, a function like
// upstreamPact below, and the provider under contracts.pacts in
// .config/qits/release.yml. TestEveryCallHasAPact fails until then, which
// is the reminder.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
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
			},
		}),
		upstreamPact(t),
	}
}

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
		return upstream.New(base, volume, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	who := upstream.Caller{Authorization: "Bearer a-caller"}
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
