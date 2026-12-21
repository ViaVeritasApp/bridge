package truststore

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"
)

// chain is a home certificate authority's: a root, an intermediate, and a
// leaf for *.home.lan valid ten years, longer than macOS's 825 days.
type chain struct {
	root, intermediate, leaf *x509.Certificate
}

func issue(t *testing.T, tmpl *x509.Certificate, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

var serial int64

func ca(name string, from time.Time) *x509.Certificate {
	serial++
	return &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: from, NotAfter: from.AddDate(20, 0, 0), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
}

func homeChain(t *testing.T, usage x509.ExtKeyUsage) chain {
	t.Helper()
	from := time.Now().Add(-24 * time.Hour)
	root, rootKey := issue(t, ca("Homelab CA Root", from), nil, nil)
	inter, interKey := issue(t, ca("Homelab CA Intermediate", from), root, rootKey)
	serial++
	leaf, _ := issue(t, &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "*.home.lan"},
		DNSNames: []string{"*.home.lan"}, NotBefore: from, NotAfter: from.AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}, inter, interKey)
	return chain{root, inter, leaf}
}

// trust trusts the chain's root and denies the certificates given.
func (c chain) trust(denied ...*x509.Certificate) func() trust {
	return func() trust {
		p := x509.NewCertPool()
		p.AddCert(c.root)
		t := trust{roots: p, denied: map[string]bool{}}
		for _, d := range denied {
			t.denied[sha1Hex(d.Raw)] = true
		}
		return t
	}
}

// refusing stands in for macOS's verifier, which refuses the ten-year leaf.
func refusing(*x509.Certificate, x509.VerifyOptions) error {
	return errors.New(`x509: “*.home.lan” certificate is not standards compliant`)
}

func TestALongLeafUnderATrustedRootIsAccepted(t *testing.T) {
	c := homeChain(t, x509.ExtKeyUsageServerAuth)
	v := verifier{system: refusing, trust: c.trust()}
	if err := v.verify([]*x509.Certificate{c.leaf, c.intermediate}, "homeassistant.home.lan"); err != nil {
		t.Fatalf("refused: %v", err)
	}
}

func TestTheTrustedRootsKeepEveryOtherCheck(t *testing.T) {
	c := homeChain(t, x509.ExtKeyUsageServerAuth)
	sent := []*x509.Certificate{c.leaf, c.intermediate}
	clientOnly := homeChain(t, x509.ExtKeyUsageClientAuth)
	other := homeChain(t, x509.ExtKeyUsageServerAuth)
	cases := []struct {
		name  string
		v     verifier
		certs []*x509.Certificate
		host  string
	}{
		{"another host name", verifier{system: refusing, trust: c.trust()}, sent, "homeassistant.example.com"},
		{"a name two levels down", verifier{system: refusing, trust: c.trust()}, sent, "a.b.home.lan"},
		{"past its end", verifier{system: refusing, trust: c.trust(), now: c.leaf.NotAfter.Add(time.Hour)}, sent, "homeassistant.home.lan"},
		{"before its start", verifier{system: refusing, trust: c.trust(), now: c.leaf.NotBefore.Add(-time.Hour)}, sent, "homeassistant.home.lan"},
		{"not for servers", verifier{system: refusing, trust: clientOnly.trust()}, []*x509.Certificate{clientOnly.leaf, clientOnly.intermediate}, "homeassistant.home.lan"},
		{"without its intermediate", verifier{system: refusing, trust: c.trust()}, []*x509.Certificate{c.leaf}, "homeassistant.home.lan"},
		{"under a root not trusted", verifier{system: refusing, trust: other.trust()}, sent, "homeassistant.home.lan"},
		{"no trusted root at all", verifier{system: refusing, trust: func() trust { return trust{} }}, sent, "homeassistant.home.lan"},
		{"a denied leaf", verifier{system: refusing, trust: c.trust(c.leaf)}, sent, "homeassistant.home.lan"},
		{"a denied intermediate", verifier{system: refusing, trust: c.trust(c.intermediate)}, sent, "homeassistant.home.lan"},
		{"a denied root", verifier{system: refusing, trust: c.trust(c.root)}, sent, "homeassistant.home.lan"},
		{"a denied root it sent", verifier{system: refusing, trust: c.trust(c.root)}, []*x509.Certificate{c.leaf, c.intermediate, c.root}, "homeassistant.home.lan"},
	}
	for _, tc := range cases {
		err := tc.v.verify(tc.certs, tc.host)
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		var certErr *tls.CertificateVerificationError
		if !errors.As(err, &certErr) {
			t.Errorf("%s: %T, not a certificate error", tc.name, err)
		}
		if msg := err.Error(); !strings.Contains(msg, "neither this Mac's policy nor the roots it trusts accept it") || !strings.Contains(msg, "not standards compliant") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if err := (verifier{system: refusing, trust: c.trust(c.intermediate)}).verify(sent, "homeassistant.home.lan"); !strings.Contains(fmt.Sprint(err), "never to trust") {
		t.Errorf("a denied intermediate: %v", err)
	}
}

// Only a refusal for macOS's own policy goes to the trusted roots: what Go
// names (an expired certificate, another host name, an authority macOS
// doesn't trust) and a revocation stand as macOS said them.
func TestOnlyAPolicyRefusalFallsBack(t *testing.T) {
	c := homeChain(t, x509.ExtKeyUsageServerAuth)
	sent := []*x509.Certificate{c.leaf, c.intermediate}
	for _, sysErr := range []error{
		x509.HostnameError{Certificate: c.leaf, Host: "homeassistant.home.lan"},
		x509.CertificateInvalidError{Cert: c.leaf, Reason: x509.Expired},
		x509.UnknownAuthorityError{Cert: c.leaf},
		fmt.Errorf("x509: %w", x509.UnknownAuthorityError{Cert: c.leaf}),
		errors.New(`x509: “*.home.lan” certificate is revoked`),
	} {
		v := verifier{
			system: func(*x509.Certificate, x509.VerifyOptions) error { return sysErr },
			trust:  func() trust { t.Fatalf("%v: the roots were asked", sysErr); return trust{} },
		}
		err := v.verify(sent, "homeassistant.home.lan")
		var certErr *tls.CertificateVerificationError
		if !errors.As(err, &certErr) || !errors.Is(err, sysErr) {
			t.Errorf("%v: %v", sysErr, err)
		}
	}
}

func TestWhatTheSystemAcceptsNeedsNoRoots(t *testing.T) {
	c := homeChain(t, x509.ExtKeyUsageServerAuth)
	v := verifier{
		system: func(*x509.Certificate, x509.VerifyOptions) error { return nil },
		trust:  func() trust { t.Fatal("the roots were read"); return trust{} },
	}
	if err := v.verify([]*x509.Certificate{c.leaf, c.intermediate}, "homeassistant.home.lan"); err != nil {
		t.Fatal(err)
	}
	if err := v.verify(nil, "homeassistant.home.lan"); err == nil {
		t.Fatal("no certificate was accepted")
	}
}

func TestTheSystemIsAskedWhatTheTLSClientChecks(t *testing.T) {
	c := homeChain(t, x509.ExtKeyUsageServerAuth)
	var got x509.VerifyOptions
	v := verifier{system: func(_ *x509.Certificate, o x509.VerifyOptions) error { got = o; return nil }, trust: c.trust()}
	_ = v.verify([]*x509.Certificate{c.leaf, c.intermediate}, "homeassistant.home.lan")
	if got.Roots != nil || got.DNSName != "homeassistant.home.lan" || got.Intermediates == nil ||
		len(got.KeyUsages) != 1 || got.KeyUsages[0] != x509.ExtKeyUsageServerAuth {
		t.Fatalf("options %+v", got)
	}
}

func TestAPinnedOrNamelessConfigIsLeftAlone(t *testing.T) {
	for _, c := range []*tls.Config{
		{ServerName: "nas.home.lan", InsecureSkipVerify: true},
		{ServerName: "nas.home.lan", RootCAs: x509.NewCertPool()},
		{},
	} {
		UseComputerRoots(c)
		if c.VerifyConnection != nil {
			t.Errorf("%+v got a VerifyConnection", c)
		}
	}
	c := &tls.Config{ServerName: "nas.home.lan"}
	UseComputerRoots(c)
	if fallback != (c.VerifyConnection != nil) || fallback != c.InsecureSkipVerify {
		t.Fatalf("fallback %v, VerifyConnection set %v, InsecureSkipVerify %v", fallback, c.VerifyConnection != nil, c.InsecureSkipVerify)
	}
}

func TestTrustSettings(t *testing.T) {
	data, err := os.ReadFile("testdata/trust-settings.plist")
	if err != nil {
		t.Fatal(err)
	}
	trusted, denied, err := readTrustSettings(data)
	if err != nil {
		t.Fatal(err)
	}
	key := func(n string) string { return strings.ToLower(strings.Repeat("a", 40-len(n)) + n) }
	const (
		neither = iota
		root
		deny
	)
	want := map[string]int{
		key("1"):  root,    // no settings: trusted for everything
		key("2"):  root,    // TrustRoot for SSL servers, beside S/MIME
		key("3"):  root,    // SSL servers, no result: TrustRoot
		key("4"):  neither, // S/MIME alone
		key("5"):  deny,    // TrustRoot for everything, Deny for SSL servers
		key("6"):  neither, // TrustRoot for one host name only
		key("7"):  neither, // Unspecified
		key("8"):  root,    // the SSL OID with its tag and length, no name
		key("9"):  neither, // no trustSettings at all
		key("10"): deny,    // Deny for everything
		key("11"): deny,    // Deny for one host name only
		key("12"): deny,    // Deny for one application only
		key("13"): neither, // the SSL OID, named for SSL clients
		key("14"): deny,    // a result that can't be read
		key("15"): neither, // TrustRoot for signing only
		key("16"): root,    // TrustRoot for any key use (-1)
		key("17"): neither, // Deny for S/MIME alone
	}
	for k, w := range want {
		got := neither
		if trusted[k] {
			got = root
		}
		if denied[k] {
			got += deny
		}
		if got != w {
			t.Errorf("%s: %d, want %d", k, got, w)
		}
	}
	if len(trusted) != 5 || len(denied) != 5 {
		t.Errorf("%d trusted, %d denied, want 5 and 5: %v %v", len(trusted), len(denied), trusted, denied)
	}
	if _, _, err := readTrustSettings([]byte("<plist><dict></dict></plist>")); err == nil {
		t.Error("a plist without a trustList was read")
	}
	if _, _, err := readTrustSettings([]byte("not a plist")); err == nil {
		t.Error("garbage was read")
	}
}

func TestThePoolHoldsOnlyTrustedCertificates(t *testing.T) {
	c := homeChain(t, x509.ExtKeyUsageServerAuth)
	var pems []byte
	pems = append(pems, "SHA-1 hash: ignored\n"...)
	for _, cert := range []*x509.Certificate{c.intermediate, c.root} {
		pems = append(pems, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	pems = append(pems, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}})...)
	sum := sha1.Sum(c.root.Raw)
	p := pool(pems, map[string]bool{hex.EncodeToString(sum[:]): true})
	if p == nil {
		t.Fatal("no pool")
	}
	v := verifier{system: refusing, trust: func() trust { return trust{roots: p} }}
	if err := v.verify([]*x509.Certificate{c.leaf, c.intermediate}, "homeassistant.home.lan"); err != nil {
		t.Fatalf("refused under the pool: %v", err)
	}
	if p := pool(pems, map[string]bool{}); p != nil {
		t.Fatal("a pool of no trusted certificate")
	}
}
