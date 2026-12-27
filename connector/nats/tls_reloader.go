package nats

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// defaultTLSCertCheckInterval bounds how often live TLS handshakes stat/read
// certificate files on disk. It is a var so tests can use a shorter interval.
var defaultTLSCertCheckInterval = 30 * time.Second

// certReloader lazily reloads a TLS certificate and key pair from disk when
// their contents change, enabling zero-restart renewal (including Kubernetes
// Secret symlink rotations) while keeping the last valid certificate on errors.
type certReloader struct {
	certFile      string
	keyFile       string
	checkInterval time.Duration

	mu        sync.RWMutex
	cert      *tls.Certificate
	certPEM   []byte
	keyPEM    []byte
	lastCheck time.Time
}

func newCertReloader(certFile, keyFile string, checkInterval time.Duration) (*certReloader, error) {
	if checkInterval <= 0 {
		checkInterval = defaultTLSCertCheckInterval
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("read certificate %q: %w", certFile, err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("read private key %q: %w", keyFile, err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load key pair: %w", err)
	}
	return &certReloader{
		certFile:      certFile,
		keyFile:       keyFile,
		checkInterval: checkInterval,
		cert:          &cert,
		certPEM:       certPEM,
		keyPEM:        keyPEM,
		lastCheck:     time.Now(),
	}, nil
}

func (r *certReloader) currentCertificate() *tls.Certificate {
	r.mu.RLock()
	if time.Since(r.lastCheck) < r.checkInterval {
		cert := r.cert
		r.mu.RUnlock()
		return cert
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastCheck) < r.checkInterval {
		return r.cert
	}
	r.lastCheck = time.Now()

	certPEM, err := os.ReadFile(r.certFile)
	if err != nil {
		slog.Warn("failed to read TLS certificate for reload, keeping previous certificate",
			"certFile", r.certFile, "error", err)
		return r.cert
	}
	keyPEM, err := os.ReadFile(r.keyFile)
	if err != nil {
		slog.Warn("failed to read TLS private key for reload, keeping previous certificate",
			"keyFile", r.keyFile, "error", err)
		return r.cert
	}
	if bytes.Equal(certPEM, r.certPEM) && bytes.Equal(keyPEM, r.keyPEM) {
		return r.cert
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		slog.Warn("failed to reload TLS certificate, keeping previous certificate",
			"certFile", r.certFile, "error", err)
		return r.cert
	}
	r.cert = &cert
	r.certPEM = certPEM
	r.keyPEM = keyPEM
	slog.Info("reloaded TLS certificate", "certFile", r.certFile)
	return r.cert
}

func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.currentCertificate(), nil
}

func (r *certReloader) GetClientCertificate(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
	return r.currentCertificate(), nil
}
