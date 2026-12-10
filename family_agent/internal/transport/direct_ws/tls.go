package direct_ws

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
)

// LoadTLSConfig builds a hardened TLS 1.2+ server configuration from PEM files.
// When clientCAFile is non-empty, client certificates signed by that CA are verified
// when presented so mTLS nodes can authenticate directly by certificate CN.
func LoadTLSConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	if strings.TrimSpace(certFile) == "" || strings.TrimSpace(keyFile) == "" {
		return nil, errors.New("tls cert_file and key_file are required")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load server TLS keypair: %w", err)
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		CurvePreferences: []tls.CurveID{
			tls.SecP384r1MLKEM1024,
			tls.X25519MLKEM768,
			tls.CurveP384,
			tls.CurveP521,
			tls.X25519,
		},
	}
	if strings.TrimSpace(clientCAFile) != "" {
		caPEM, err := os.ReadFile(clientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read client CA file %q: %w", clientCAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("parse client CA certificates from %q", clientCAFile)
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.VerifyClientCertIfGiven
	}
	return cfg, nil
}
