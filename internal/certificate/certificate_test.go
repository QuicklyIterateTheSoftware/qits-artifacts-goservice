package certificate

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

type fixedToken string

func (f fixedToken) Token(context.Context) (string, error) { return string(f), nil }

func TestNoFilesNoHolder(t *testing.T) {
	t.Setenv(tlscert.EnvCertFile, "")
	t.Setenv(tlscert.EnvKeyFile, " ")
	h, err := FromEnv(tlscert.Options{Tokens: fixedToken("t")})
	if h != nil || err != nil {
		t.Fatalf("FromEnv = %v, %v; want nil, nil", h, err)
	}
}

func TestHalfAPairRefuses(t *testing.T) {
	t.Setenv(tlscert.EnvCertFile, "/no/such/tls.crt")
	t.Setenv(tlscert.EnvKeyFile, "")
	if _, err := FromEnv(tlscert.Options{Tokens: fixedToken("t")}); err == nil {
		t.Fatal("half a pair was accepted")
	}
}

func TestListener(t *testing.T) {
	l := Listener(nil)
	if l.ConsumerID != "qits-artifacts-goservice.certificates" || len(l.Names) != 2 ||
		l.Names[0] != "CertificateIssued" || l.Names[1] != "CertificateExpiring" || l.Handle == nil {
		t.Errorf("listener = %+v", l)
	}
}
