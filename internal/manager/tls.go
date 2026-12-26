// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/discovery"
)

type tlsMaterial struct {
	config      *tls.Config
	fingerprint string
	certPEM     []byte
	certPath    string
	keyPath     string
}

// loadOrGenerateTLS loads an existing TLS keypair from cfg (or <DataDir>/tls/)
// or generates a self-signed ECDSA P-256 server certificate with SANs covering
// localhost, loopback, hostname, detected LAN interfaces, and Tailscale IPs.
func loadOrGenerateTLS(cfg Config, now time.Time) (*tlsMaterial, error) {
	certPath := strings.TrimSpace(cfg.TLSCertPath)
	keyPath := strings.TrimSpace(cfg.TLSKeyPath)

	if (certPath == "") != (keyPath == "") {
		return nil, errors.New("TLSCertPath and TLSKeyPath must both be set or both empty")
	}

	explicit := certPath != "" && keyPath != ""
	if !explicit {
		tlsDir := filepath.Join(cfg.DataDir, "tls")
		if err := os.MkdirAll(tlsDir, 0o700); err != nil {
			return nil, fmt.Errorf("create tls dir: %w", err)
		}
		certPath = filepath.Join(tlsDir, "server.crt")
		keyPath = filepath.Join(tlsDir, "server.key")
	}

	if explicit {
		return loadTLSMaterial(certPath, keyPath)
	}

	if fileExists(certPath) && fileExists(keyPath) {
		mat, err := loadTLSMaterial(certPath, keyPath)
		if err == nil {
			return mat, nil
		}
		// Regenerate if existing auto-generated files are corrupt or unreadable.
	}

	if err := generateAndPersistSelfSignedCert(certPath, keyPath, cfg.ManagerID, now); err != nil {
		return nil, err
	}
	return loadTLSMaterial(certPath, keyPath)
}

func loadTLSMaterial(certPath, keyPath string) (*tlsMaterial, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read tls cert %q: %w", certPath, err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read tls key %q: %w", keyPath, err)
	}
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse tls keypair: %w", err)
	}
	if len(tlsCert.Certificate) == 0 {
		return nil, errors.New("tls certificate chain is empty")
	}
	leaf, err := x509.ParseCertificate(tlsCert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse leaf certificate: %w", err)
	}
	tlsCert.Leaf = leaf

	sum := sha256.Sum256(leaf.Raw)
	fp := hex.EncodeToString(sum[:])

	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{tlsCert},
		NextProtos:   []string{"h2", "http/1.1"},
	}

	return &tlsMaterial{
		config:      tlsCfg,
		fingerprint: fp,
		certPEM:     certPEM,
		certPath:    certPath,
		keyPath:     keyPath,
	}, nil
}

func generateAndPersistSelfSignedCert(certPath, keyPath, managerID string, now time.Time) error {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("generate ecdsa p-256 key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return fmt.Errorf("generate cert serial: %w", err)
	}

	dnsNames, ipAddrs := collectCertSANs()
	cn := "RayFlock Manager"
	if managerID != "" {
		cn = "RayFlock Manager (" + managerID + ")"
	}

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   cn,
			Organization: []string{"RayFlock"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddrs,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return fmt.Errorf("create self-signed certificate: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return fmt.Errorf("marshal ecdsa private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		return fmt.Errorf("mkdir cert dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return fmt.Errorf("mkdir key dir: %w", err)
	}

	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return fmt.Errorf("write tls key: %w", err)
	}
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return fmt.Errorf("write tls cert: %w", err)
	}
	return nil
}

func collectCertSANs() (dnsNames []string, ipAddrs []net.IP) {
	dnsSet := map[string]struct{}{
		"localhost": {},
	}
	if host, err := os.Hostname(); err == nil {
		host = strings.TrimSpace(strings.TrimSuffix(host, "."))
		if host != "" && net.ParseIP(host) == nil {
			dnsSet[host] = struct{}{}
			if !strings.HasSuffix(strings.ToLower(host), ".local") {
				dnsSet[host+".local"] = struct{}{}
			}
		}
	}

	ipSet := map[string]net.IP{
		"127.0.0.1": net.IPv4(127, 0, 0, 1),
		"::1":       net.IPv6loopback,
	}

	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				ip = ip4
			}
			// Include loopback, non-link-local unicast LAN IPs, and Tailscale 100.64.0.0/10 / fd7a:115c:a1e0::/48.
			if ip.IsLoopback() || discovery.IsTailscaleIP(ip) || (ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast()) || ip.IsPrivate() {
				ipSet[ip.String()] = ip
			}
		}
	}

	dnsNames = make([]string, 0, len(dnsSet))
	for name := range dnsSet {
		dnsNames = append(dnsNames, name)
	}
	sort.Strings(dnsNames)

	ipKeys := make([]string, 0, len(ipSet))
	for k := range ipSet {
		ipKeys = append(ipKeys, k)
	}
	sort.Strings(ipKeys)
	ipAddrs = make([]net.IP, 0, len(ipKeys))
	for _, k := range ipKeys {
		ipAddrs = append(ipAddrs, ipSet[k])
	}
	return dnsNames, ipAddrs
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".rayflock-tls-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	ok = true
	return nil
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}
