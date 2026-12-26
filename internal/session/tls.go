package session

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
)

// TLSConfigFromEnv honors `SSL_CERT_FILE` on platforms where Go's `crypto/x509`
// does not read it from the environment (such as macOS).
func TLSConfigFromEnv() (*tls.Config, error) {
	return TLSConfigForLookup(os.LookupEnv)
}

func TLSConfigForLookup(
	lookup func(string) (string, bool),
) (*tls.Config, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw, _ := lookup("SSL_CERT_FILE")
	certPath := strings.TrimSpace(raw)
	if certPath == "" {
		return nil, nil
	}
	pemData, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read SSL_CERT_FILE %s: %w",
			certPath, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, fmt.Errorf("SSL_CERT_FILE %s has no valid certificates",
			certPath)
	}
	return &tls.Config{RootCAs: pool}, nil
}

func (e *Environment) TLSConfig() (*tls.Config, error) {
	return TLSConfigForLookup(e.LookupEnvVar)
}
