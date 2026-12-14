package occurrenceauth

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"net"
	"regexp"
	"slices"
	"strings"
)

const occurrenceALPN = "http/1.1"

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type tlsFiles struct {
	ServerName     string `json:"tls_server_name"`
	ClientName     string `json:"tls_client_name"`
	CAFile         string `json:"tls_ca_file"`
	ServerCertFile string `json:"tls_server_cert_file"`
	ClientCertFile string `json:"tls_client_cert_file"`
	ClientKeyFile  string `json:"tls_client_key_file"`
}

func dnsName(s string) bool {
	if len(s) > 253 || !strings.Contains(s, ".") || net.ParseIP(s) != nil {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func singlePEM(raw []byte) *pem.Block {
	raw = bytes.TrimSpace(raw)
	prefix := []byte("-----BEGIN ")
	if !bytes.HasPrefix(raw, prefix) || bytes.Count(raw, prefix) != 1 {
		return nil
	}
	block, rest := pem.Decode(raw)
	if block == nil || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil
	}
	return block
}

func loadCertPEM(file string) ([]byte, *x509.Certificate) {
	raw, err := readProtected(file, 64*1024)
	if err != nil {
		return nil, nil
	}
	block := singlePEM(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil
	}
	return raw, cert
}

func exactLeaf(cert *x509.Certificate, name string, roots *x509.CertPool, role x509.ExtKeyUsage) bool {
	if cert == nil || cert.IsCA || cert.KeyUsage&x509.KeyUsageDigitalSignature == 0 || cert.KeyUsage&x509.KeyUsageCertSign != 0 || !slices.Equal(cert.ExtKeyUsage, []x509.ExtKeyUsage{role}) || len(cert.UnknownExtKeyUsage) != 0 {
		return false
	}
	// Count every SAN type, including forms not exposed as DNSNames by x509.
	san := false
	for _, ext := range cert.Extensions {
		if !ext.Id.Equal(asn1.ObjectIdentifier{2, 5, 29, 17}) {
			continue
		}
		var names []asn1.RawValue
		rest, err := asn1.Unmarshal(ext.Value, &names)
		if err != nil || len(rest) != 0 || len(names) != 1 || names[0].Class != asn1.ClassContextSpecific || names[0].Tag != 2 || names[0].IsCompound || string(names[0].Bytes) != name {
			return false
		}
		san = true
	}
	if !san {
		return false
	}
	chains, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, KeyUsages: []x509.ExtKeyUsage{role}})
	return err == nil && len(chains) == 1 && len(chains[0]) == 2
}

func loadClientTLS(f tlsFiles) (*tls.Config, [][32]byte, error) {
	if !dnsName(f.ServerName) || !dnsName(f.ClientName) || f.ServerName == f.ClientName {
		return nil, nil, errInvalid
	}
	_, ca := loadCertPEM(f.CAFile)
	_, server := loadCertPEM(f.ServerCertFile)
	clientPEM, client := loadCertPEM(f.ClientCertFile)
	if ca == nil || !ca.BasicConstraintsValid || !ca.IsCA || ca.KeyUsage&x509.KeyUsageCertSign == 0 || !bytes.Equal(ca.RawIssuer, ca.RawSubject) || ca.CheckSignatureFrom(ca) != nil {
		return nil, nil, errInvalid
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	if !exactLeaf(server, f.ServerName, roots, x509.ExtKeyUsageServerAuth) || !exactLeaf(client, f.ClientName, roots, x509.ExtKeyUsageClientAuth) {
		return nil, nil, errInvalid
	}
	key, err := readTLSKey(f.ClientKeyFile)
	if err != nil {
		return nil, nil, errInvalid
	}
	defer clear(key)
	block := singlePEM(key)
	if block == nil {
		return nil, nil, errInvalid
	}
	defer clear(block.Bytes)
	switch block.Type {
	case "PRIVATE KEY", "EC PRIVATE KEY", "RSA PRIVATE KEY":
	default:
		return nil, nil, errInvalid
	}
	pair, err := tls.X509KeyPair(clientPEM, key)
	if err != nil {
		return nil, nil, errInvalid
	}
	digests := [][32]byte{sha256.Sum256(ca.RawSubjectPublicKeyInfo), sha256.Sum256(server.RawSubjectPublicKeyInfo), sha256.Sum256(client.RawSubjectPublicKeyInfo)}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, ServerName: f.ServerName, RootCAs: roots,
		Certificates: []tls.Certificate{pair}, NextProtos: []string{occurrenceALPN}, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if state.Version != tls.VersionTLS13 || state.NegotiatedProtocol != occurrenceALPN || len(state.PeerCertificates) != 1 || len(state.VerifiedChains) != 1 || len(state.VerifiedChains[0]) != 2 || !bytes.Equal(state.PeerCertificates[0].Raw, server.Raw) {
				return errInvalid
			}
			return nil
		},
	}, digests, nil
}
