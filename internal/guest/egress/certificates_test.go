package egress

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func selfSignedPEM(t *testing.T, name string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template,
		&key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestWriteCertificateFiles(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "ca-certificates")
	first := selfSignedPEM(t, "one")
	second := selfSignedPEM(t, "two")
	bundle := append(append([]byte("# comment\n"), first...), second...)
	if got := len(splitCertificateBundle(bundle)); got != 2 {
		t.Fatalf("splitCertificateBundle() = %d certificates, want 2", got)
	}
	changed, removed, present, err := writeCertificateFiles(directory, bundle)
	if err != nil || !changed || len(removed) != 0 ||
		!reflect.DeepEqual(present, []string{"prison-route-01",
			"prison-route-02"}) {
		t.Fatalf("writeCertificateFiles(two) = %v, %v, %v, %v, want true, "+
			"none, two names, nil", changed, removed, present, err)
	}
	content, _ := os.ReadFile(filepath.Join(directory, "prison-route-02.crt"))
	if string(content) != string(second) {
		t.Fatalf("prison-route-02.crt = %q, want %q", content, second)
	}
	changed, _, _, err = writeCertificateFiles(directory, bundle)
	if err != nil || changed {
		t.Fatalf("writeCertificateFiles(same) = %v, %v, want false, nil",
			changed, err)
	}
	changed, removed, present, err = writeCertificateFiles(directory, second)
	if err != nil || !changed ||
		!reflect.DeepEqual(removed, []string{"prison-route-02"}) ||
		!reflect.DeepEqual(present, []string{"prison-route-01"}) {
		t.Fatalf("writeCertificateFiles(one) = %v, %v, %v, %v, want true, "+
			"one removed, one present, nil", changed, removed, present, err)
	}
	files, _ := installedCertificateFiles(directory)
	if len(files) != 1 {
		t.Fatalf("installedCertificateFiles() = %v, want 1 file", files)
	}
	changed, _, present, err = writeCertificateFiles(directory, nil)
	if err != nil || !changed || len(present) != 0 {
		t.Fatalf("writeCertificateFiles(nil) = %v, %v, %v, want true, none, nil",
			changed, present, err)
	}
	files, _ = installedCertificateFiles(directory)
	if len(files) != 0 {
		t.Fatalf("installedCertificateFiles() = %v, want none", files)
	}
	changed, _, _, err = writeCertificateFiles(directory, nil)
	if err != nil || changed {
		t.Fatalf("writeCertificateFiles(nil) again = %v, %v, want false, nil",
			changed, err)
	}
}

func TestWriteCertificateFilesKeepsExistingOnWriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	directory := filepath.Join(t.TempDir(), "ca-certificates")
	first := selfSignedPEM(t, "one")
	second := selfSignedPEM(t, "two")
	bundle := append(append([]byte(nil), first...), second...)
	if _, _, _, err := writeCertificateFiles(directory, bundle); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o755) })

	if _, _, _, err := writeCertificateFiles(directory, second); err == nil {
		t.Fatal("writeCertificateFiles(read-only dir) = nil error, want error")
	}
	files, err := installedCertificateFiles(directory)
	if err != nil || len(files) != 2 {
		t.Fatalf("existing certificates = %v, %v, want 2 preserved files",
			files, err)
	}
	gotFirst, err := os.ReadFile(filepath.Join(directory, "prison-route-01.crt"))
	if err != nil || string(gotFirst) != string(first) {
		t.Fatalf("prison-route-01.crt changed on failed update: %v", err)
	}
}

func TestCertificateInstallerRetriesAfterTrustStoreFailure(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "ca-certificates")
	first := selfSignedPEM(t, "one")
	second := selfSignedPEM(t, "two")
	twoCerts := append(append([]byte(nil), first...), second...)

	failUpdate := true
	updateCalls := 0
	installer := &certificateInstaller{
		directory: directory,
		logger:    log.New(io.Discard, "", 0),
		runCommand: func(name string, args ...string) (string, error) {
			if name == "update-ca-certificates" {
				updateCalls++
				if failUpdate {
					return "", errors.New("temporary failure")
				}
			}
			return "", nil
		},
	}

	changed, err := installer.install(twoCerts)
	if err == nil || !changed {
		t.Fatalf("first install = (%v, %v), want (true, error)", changed, err)
	}
	if !installer.pendingRefresh {
		t.Fatal("pendingRefresh = false after failed update-ca-certificates")
	}

	failUpdate = false
	changed, err = installer.install(twoCerts)
	if err != nil || !changed {
		t.Fatalf("retry install = (%v, %v), want (true, nil)", changed, err)
	}
	if updateCalls != 2 {
		t.Fatalf("update-ca-certificates calls = %d, want 2", updateCalls)
	}
	if installer.pendingRefresh {
		t.Fatal("pendingRefresh = true after successful retry")
	}

	changed, err = installer.install(twoCerts)
	if err != nil || changed {
		t.Fatalf("steady-state install = (%v, %v), want (false, nil)",
			changed, err)
	}
	if updateCalls != 2 {
		t.Fatalf("update-ca-certificates calls = %d, want 2", updateCalls)
	}

	failUpdate = true
	changed, err = installer.install(first)
	if err == nil || !changed {
		t.Fatalf("shrink install = (%v, %v), want (true, error)", changed, err)
	}
	if !installer.pendingRemoved["prison-route-02"] {
		t.Fatalf("pendingRemoved = %v, want prison-route-02",
			installer.pendingRemoved)
	}

	failUpdate = false
	changed, err = installer.install(first)
	if err != nil || !changed {
		t.Fatalf("shrink retry = (%v, %v), want (true, nil)", changed, err)
	}
	if len(installer.pendingRemoved) != 0 || installer.pendingRefresh {
		t.Fatalf("pending state after retry = (%v, %v), want cleared",
			installer.pendingRefresh, installer.pendingRemoved)
	}
}
