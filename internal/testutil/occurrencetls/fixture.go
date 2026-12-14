// Package occurrencetls creates ephemeral, non-production peers for transport tests.
package occurrencetls

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type Fixture struct {
	ServerName, ClientName                                string
	CAFile, ServerCertFile, ClientCertFile, ClientKeyFile string
	ServerTLS                                             *tls.Config
	ca                                                    *x509.Certificate
	caKey                                                 ed25519.PrivateKey
}

func New(t *testing.T, dir, tenant string) *Fixture {
	t.Helper()
	f := &Fixture{ServerName: "core." + tenant + ".occurrence.test", ClientName: "space." + tenant + ".occurrence.test"}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := newCertificate("fixture CA")
	c.BasicConstraintsValid, c.IsCA = true, true
	c.KeyUsage = x509.KeyUsageCertSign
	caDER, err := x509.CreateCertificate(rand.Reader, c, c, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	f.ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	f.caKey = key
	f.CAFile = write(t, dir, "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	server, serverPEM, _ := f.leaf(t, f.ServerName, x509.ExtKeyUsageServerAuth)
	client, clientPEM, keyPEM := f.leaf(t, f.ClientName, x509.ExtKeyUsageClientAuth)
	f.ServerCertFile = write(t, dir, "server.pem", serverPEM)
	f.ClientCertFile = write(t, dir, "client.pem", clientPEM)
	f.ClientKeyFile = write(t, dir, "client-key.pem", keyPEM)
	roots := x509.NewCertPool()
	roots.AddCert(f.ca)
	f.ServerTLS = &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, Certificates: []tls.Certificate{server}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, NextProtos: []string{"http/1.1"}, SessionTicketsDisabled: true,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if hello.ServerName != f.ServerName || !slices.Contains(hello.SupportedProtos, "http/1.1") {
				return nil, errors.New("fixture transport rejected")
			}
			return nil, nil
		},
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, client.Certificate[0]) {
				return errors.New("fixture client pin mismatch")
			}
			return nil
		},
	}
	return f
}

func (f *Fixture) OtherServer(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	leaf, public, _ := f.leaf(t, f.ServerName, x509.ExtKeyUsageServerAuth)
	return leaf, public
}

func (f *Fixture) OtherClient(t *testing.T) (tls.Certificate, []byte, []byte) {
	t.Helper()
	return f.leaf(t, f.ClientName, x509.ExtKeyUsageClientAuth)
}

func (f *Fixture) leaf(t *testing.T, name string, role x509.ExtKeyUsage) (tls.Certificate, []byte, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := newCertificate(name)
	c.DNSNames = []string{name}
	c.KeyUsage = x509.KeyUsageDigitalSignature
	c.ExtKeyUsage = []x509.ExtKeyUsage{role}
	der, err := x509.CreateCertificate(rand.Reader, c, f.ca, pub, f.caKey)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair, certPEM, keyPEM
}

func newCertificate(name string) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
}

func write(t *testing.T, dir, name string, contents []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
