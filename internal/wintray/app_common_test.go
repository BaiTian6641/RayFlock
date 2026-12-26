// SPDX-License-Identifier: Apache-2.0
package wintray

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHelpersAndPairingWizard(t *testing.T) {
	tmp := t.TempDir()

	// 1. PEM SHA-256 fingerprint extraction.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "RayFlock Test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(tmp, "server.crt")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(der)
	if got := ReadCertFingerprintSHA256(certPath); got != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("fingerprint = %q, want %q", got, hex.EncodeToString(wantSum[:]))
	}

	// 2. PIN & Admin Token log parsers.
	if pin := ParsePairingPIN("Pairing PIN:  539615 (valid 10m0s)\nJoin Token: rf_join_x"); pin != "539615" {
		t.Fatalf("ParsePairingPIN = %q, want 539615", pin)
	}
	if tok := ExtractAdminTokenFromLog("  Admin Token:     rf_adm_abc123\n"); tok != "rf_adm_abc123" {
		t.Fatalf("ExtractAdminTokenFromLog = %q, want rf_adm_abc123", tok)
	}

	// 3. Windows Blender discovery sorts newest first.
	for _, ver := range []string{"Blender 4.5", "Blender 5.3"} {
		dir := filepath.Join(tmp, "Blender Foundation", ver)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "blender.exe"), []byte("exe"), 0o755)
	}
	blenders := DetectWindowsBlenderPaths(tmp)
	if len(blenders) != 2 || filepath.Base(filepath.Dir(blenders[0])) != "Blender 5.3" {
		t.Fatalf("DetectWindowsBlenderPaths = %v", blenders)
	}

	// 4. Local pairing wizard server.
	var received PairRequest
	url, stop, err := StartPairingWizardServer("wrk-win-test", func(_ context.Context, req PairRequest) error {
		received = req
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	payload, _ := json.Marshal(PairRequest{
		ManagerURL: "https://192.168.8.240:8443",
		PIN:        "482910",
		TLSFP:      "abcdef",
		WorkerID:   "wrk-win-blackwell",
	})
	resp, err := http.Post(url+"/pair", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || received.PIN != "482910" || received.WorkerID != "wrk-win-blackwell" {
		t.Fatalf("pairing wizard failed: status=%d req=%+v", resp.StatusCode, received)
	}
}
