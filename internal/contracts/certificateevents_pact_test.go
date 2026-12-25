package contracts_test

import (
	"context"
	"log/slog"
	"testing"

	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/certificate"
)

// certificateEventsPact is what the certificate listener reads of the two
// qits-certificates events it subscribes to (certificate.Events), from the
// payloads the provider recorded in its scenarios, through the service's real
// listener (certificate.Listener) and the tlscert.Holder behind it, which reads
// kind, serial and names of CertificateIssued and kind, serial and
// currentSerial of CertificateExpiring (tlscert.Holder.HandleEvent). kind is
// bound exactly: the holder ignores any kind but "public".
//
// The provider is named as its consumers pact against it,
// qits-certificates-service (its release.yml contracts.provider). The pact is
// the service's own, pacts/qits-artifacts-goservice_qits-certificates-service.json,
// beside the tlscert kit's ..._qits-integrations-golib_qits-certificates-service.json.
func certificateEventsPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, certificatesgoldenmasters.FS, "qits-certificates-service")
	return gm.EventPact(t, "qits-artifacts-goservice",
		contracts.GoldenEvent{
			Event: tlscert.EventIssued, Scenario: "a-public-certificate-is-issued", Listener: certificate.ListenerID,
			Consumes: []string{"kind", "serial", "names"}, Exact: []string{"kind"},
			Handle: handleCertificateEvent(t, tlscert.EventIssued),
		},
		contracts.GoldenEvent{
			Event: tlscert.EventExpiring, Scenario: "a-holder-keeps-a-superseded-certificate", Listener: certificate.ListenerID,
			Consumes: []string{"kind", "serial", "currentSerial"}, Exact: []string{"kind"},
			Handle: handleCertificateEvent(t, tlscert.EventExpiring),
		},
	)
}

// handleCertificateEvent gives the payload to certificate.Listener over a
// holder that starts with the placeholder and never runs: HandleEvent only
// asks Run to fetch (Refresh), so nothing is fetched and the URL is never
// dialled.
func handleCertificateEvent(t *testing.T, name string) func(context.Context, []byte) error {
	return func(ctx context.Context, payload []byte) error {
		holder, err := tlscert.New(tlscert.Options{
			URL:               "https://certificates.invalid/certificates/api/public-certificate",
			Tokens:            noTokens{},
			ServedHosts:       []string{"registry.qits.example.test"},
			StartWithoutFiles: true,
			Log:               slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		return certificate.Listener(holder).Handle(ctx, nil, eventstream.Frame{ID: "contract-event", Name: name, Payload: string(payload)})
	}
}

// noTokens is a TokenSource for a holder that never fetches.
type noTokens struct{}

func (noTokens) Token(context.Context) (string, error) { return "", nil }
