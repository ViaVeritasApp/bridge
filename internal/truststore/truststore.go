// Package truststore checks the certificates of the HTTPS servers a member
// reaches through this computer against the computer's own trust store.
//
// Windows and Linux verify through the store already: Go's verifier reads the
// system's roots there. macOS verifies through its own policy, which also
// refuses a TLS certificate valid longer than 825 days even under a root its
// administrator trusts ("not standards compliant"), as many home and office
// certificate authorities issue them. On macOS a certificate the system
// refuses for its policy is checked again by Go's verifier, against the roots
// the administrator trusts for SSL: the same host name, dates, server use and
// chain checks, without Apple's lifetime and compliance rules, and never
// through a certificate the administrator denies.
package truststore

import (
	"bytes"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"bridge/internal/plist"
)

// UseComputerRoots has c verify the server's certificate as the system does,
// then, on macOS, against the roots this computer's administrator trusts when
// the system refuses it for its own policy. It leaves c as it is elsewhere,
// when c already verifies by other means (a pin, roots of its own), and
// without a ServerName, the name the certificate must hold.
func UseComputerRoots(c *tls.Config) {
	if !fallback || c.InsecureSkipVerify || c.RootCAs != nil || c.VerifyConnection != nil || c.ServerName == "" {
		return
	}
	v, name := verifier{system: systemVerify, trust: computerTrust}, c.ServerName
	c.InsecureSkipVerify = true // VerifyConnection below is the check
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		return v.verify(cs.PeerCertificates, name)
	}
}

func systemVerify(leaf *x509.Certificate, opts x509.VerifyOptions) error {
	_, err := leaf.Verify(opts)
	return err
}

// trust is what the administrator's trust settings say for SSL: the roots
// they trust (nil for none), and the SHA-1 (lower-case hex) of every
// certificate they deny.
type trust struct {
	roots  *x509.CertPool
	denied map[string]bool
}

// verifier verifies with system, then with Go's verifier against the trust.
type verifier struct {
	system func(leaf *x509.Certificate, opts x509.VerifyOptions) error
	trust  func() trust
	// now is the time certificates are checked at; zero for the clock's.
	now time.Time
}

func (v verifier) verify(certs []*x509.Certificate, host string) error {
	if len(certs) == 0 {
		return errors.New("tls: the server presented no certificate")
	}
	opts := options(certs, host, v.now)
	sysErr := v.system(certs[0], opts)
	if sysErr == nil {
		return nil
	}
	if !policyRefusal(sysErr) {
		return &tls.CertificateVerificationError{UnverifiedCertificates: certs, Err: sysErr}
	}
	rootsErr := v.again(certs, opts)
	if rootsErr == nil {
		return nil
	}
	return &tls.CertificateVerificationError{UnverifiedCertificates: certs,
		Err: fmt.Errorf("neither this Mac's policy nor the roots it trusts accept it: macOS said %v; its trusted roots: %v", sysErr, rootsErr)}
}

// again verifies with Go's verifier against the trusted roots, and refuses
// any chain that holds a certificate the administrator denies.
func (v verifier) again(certs []*x509.Certificate, opts x509.VerifyOptions) error {
	t := v.trust()
	for _, c := range certs {
		if t.denied[sha1Hex(c.Raw)] {
			return errDenied
		}
	}
	if t.roots == nil {
		return errors.New("this Mac's administrator trusts no root for SSL")
	}
	opts.Roots = t.roots
	chains, err := certs[0].Verify(opts)
	if err != nil {
		return err
	}
	for _, chain := range chains {
		for _, c := range chain {
			if t.denied[sha1Hex(c.Raw)] {
				return errDenied
			}
		}
	}
	return nil
}

var errDenied = errors.New("it holds a certificate this Mac's administrator set never to trust")

// policyRefusal: macOS refused the certificate for a rule of its own policy,
// such as the 825 days, the case the trusted roots are asked about. Go names
// what Apple's verifier says of an expired certificate, a host name that
// doesn't match and an authority it doesn't trust; anything else comes as
// Apple's text alone, without its code, so only a revocation is told apart.
func policyRefusal(err error) bool {
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &unknown) {
		return false
	}
	return !strings.Contains(strings.ToLower(err.Error()), "revoked")
}

func sha1Hex(der []byte) string {
	sum := sha1.Sum(der)
	return hex.EncodeToString(sum[:])
}

// options are what the TLS client checks by default: the host name, the
// dates, server use, and a chain through what the server sent.
func options(certs []*x509.Certificate, host string, now time.Time) x509.VerifyOptions {
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	return x509.VerifyOptions{DNSName: host, Intermediates: intermediates, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
}

// Trust settings results (SecTrustSettingsResult).
const (
	resultTrustRoot = 1
	resultDeny      = 3
)

// keyUseAny is kSecTrustSettingsKeyUseAny, as the plist may hold it.
var keyUseAny = map[int64]bool{-1: true, 0xffffffff: true}

// sslPolicy is the OID of Apple's SSL policy (1.2.840.113635.100.1.3), as
// trust settings hold it: the OID's encoded value, without its tag and length.
var sslPolicy = []byte{0x2a, 0x86, 0x48, 0x86, 0xf7, 0x63, 0x64, 0x01, 0x03}

// readTrustSettings reads the trust settings plist (`security
// trust-settings-export`) into the SHA-1 (lower-case hex) of every certificate
// it trusts as a root for SSL and of every one it denies.
//
// A certificate is trusted with an empty list of settings (trust in
// everything), or with a TrustRoot entry for SSL servers or for every policy,
// and no Deny entry for either. A TrustRoot entry kept to one application, one
// host name or some key uses is left out: Go's verifier can't hold to it. A
// Deny entry for SSL servers or every policy denies the certificate, whatever
// it is kept to, and so does an entry whose result can't be read.
func readTrustSettings(data []byte) (trusted, denied map[string]bool, err error) {
	v, err := plist.Decode(data)
	if err != nil {
		return nil, nil, fmt.Errorf("the trust settings couldn't be read: %w", err)
	}
	top, _ := v.(map[string]any)
	list, ok := top["trustList"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("the trust settings hold no trustList")
	}
	trusted, denied = map[string]bool{}, map[string]bool{}
	for sum, entry := range list {
		e, _ := entry.(map[string]any)
		if e == nil {
			continue
		}
		switch sslTrust(e["trustSettings"]) {
		case asRoot:
			trusted[strings.ToLower(sum)] = true
		case deny:
			denied[strings.ToLower(sum)] = true
		}
	}
	return trusted, denied, nil
}

type verdict int

const (
	unspecified verdict = iota
	asRoot
	deny
)

func sslTrust(settings any) verdict {
	list, ok := settings.([]any)
	if !ok {
		return unspecified
	}
	if len(list) == 0 {
		return asRoot
	}
	root := false
	for _, s := range list {
		d, _ := s.(map[string]any)
		if d == nil || !forSSL(d) {
			continue
		}
		// Apple: without a result, the entry trusts the certificate as a root.
		result := int64(resultTrustRoot)
		if r, present := d["kSecTrustSettingsResult"]; present {
			n, ok := r.(int64)
			if !ok {
				return deny
			}
			result = n
		}
		if result == resultDeny {
			return deny
		}
		if result != resultTrustRoot || d["kSecTrustSettingsApplication"] != nil || d["kSecTrustSettingsPolicyString"] != nil {
			continue
		}
		if u, present := d["kSecTrustSettingsKeyUsage"]; present {
			if n, ok := u.(int64); !ok || !keyUseAny[n] {
				continue
			}
		}
		root = true
	}
	if root {
		return asRoot
	}
	return unspecified
}

// forSSL: the entry is for SSL servers, or for every policy. The SSL policy's
// OID covers clients too: its name, when there is one, says which.
func forSSL(d map[string]any) bool {
	oid, hasOID := d["kSecTrustSettingsPolicy"]
	name, hasName := d["kSecTrustSettingsPolicyName"]
	if hasOID {
		b, _ := oid.([]byte)
		if !bytes.Equal(b, sslPolicy) && !(len(b) == len(sslPolicy)+2 && bytes.Equal(b[2:], sslPolicy)) {
			return false
		}
	}
	if hasName {
		if n, _ := name.(string); n != "sslServer" {
			return false
		}
	}
	return true
}

// pool is the certificates of pems (`security find-certificate -a -p`) whose
// SHA-1 is in trusted, or nil when none is.
func pool(pems []byte, trusted map[string]bool) *x509.CertPool {
	var p *x509.CertPool
	for {
		var block *pem.Block
		block, pems = pem.Decode(pems)
		if block == nil {
			return p
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if !trusted[sha1Hex(block.Bytes)] {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if p == nil {
			p = x509.NewCertPool()
		}
		p.AddCert(cert)
	}
}
