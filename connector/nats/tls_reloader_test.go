package nats

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/config"
)

func generateTestCertPair(t *testing.T, commonName string, serial int64) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func writeCertVersion(t *testing.T, baseDir, name string, certPEM, keyPEM []byte) string {
	t.Helper()
	verDir := filepath.Join(baseDir, name)
	require.NoError(t, os.MkdirAll(verDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(verDir, "tls.crt"), certPEM, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(verDir, "tls.key"), keyPEM, 0o600))
	return verDir
}

func swapDataSymlink(t *testing.T, baseDir, targetDir string) {
	t.Helper()
	dataLink := filepath.Join(baseDir, "..data")
	tmpLink := filepath.Join(baseDir, "..data_tmp")
	_ = os.Remove(tmpLink)
	require.NoError(t, os.Symlink(targetDir, tmpLink))
	require.NoError(t, os.Rename(tmpLink, dataLink))
}

func leafSerial(t *testing.T, cert *tls.Certificate) int64 {
	t.Helper()
	require.NotNil(t, cert)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	return leaf.SerialNumber.Int64()
}

func TestCertReloaderSymlinkRotationAndInvalidFallback(t *testing.T) {
	baseDir := t.TempDir()
	certV1, keyV1 := generateTestCertPair(t, "cert-v1", 101)
	certV2, keyV2 := generateTestCertPair(t, "cert-v2", 202)

	v1Dir := writeCertVersion(t, baseDir, "v1", certV1, keyV1)
	swapDataSymlink(t, baseDir, v1Dir)

	certPath := filepath.Join(baseDir, "tls.crt")
	keyPath := filepath.Join(baseDir, "tls.key")
	require.NoError(t, os.Symlink(filepath.Join("..data", "tls.crt"), certPath))
	require.NoError(t, os.Symlink(filepath.Join("..data", "tls.key"), keyPath))

	reloader, err := newCertReloader(certPath, keyPath, 20*time.Millisecond)
	require.NoError(t, err)

	got, err := reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.Equal(t, int64(101), leafSerial(t, got))

	// Rotate symlink like kubelet does for mounted Secrets.
	v2Dir := writeCertVersion(t, baseDir, "v2", certV2, keyV2)
	swapDataSymlink(t, baseDir, v2Dir)
	time.Sleep(30 * time.Millisecond)

	got, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.Equal(t, int64(202), leafSerial(t, got))

	// Corrupted files must fall back to the previous valid certificate.
	badDir := writeCertVersion(t, baseDir, "bad", []byte("not-a-cert"), []byte("not-a-key"))
	swapDataSymlink(t, baseDir, badDir)
	time.Sleep(30 * time.Millisecond)

	got, err = reloader.GetCertificate(nil)
	require.NoError(t, err)
	require.Equal(t, int64(202), leafSerial(t, got))
}

func TestMqttTLSHotReloadWithoutRestart(t *testing.T) {
	prevInterval := defaultTLSCertCheckInterval
	defaultTLSCertCheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { defaultTLSCertCheckInterval = prevInterval })

	baseDir := t.TempDir()
	certV1, keyV1 := generateTestCertPair(t, "mqtt-v1", 1)
	certV2, keyV2 := generateTestCertPair(t, "mqtt-v2", 2)

	certPath := filepath.Join(baseDir, "tls.crt")
	keyPath := filepath.Join(baseDir, "tls.key")
	require.NoError(t, os.WriteFile(certPath, certV1, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyV1, 0o600))

	cfg := testServerConfig(t)
	cfg.MonitorPort = -1
	cfg.WsPort = 0
	cfg.MqttTLS = config.NatsTLSConfig{
		CertFile: certPath,
		KeyFile:  keyPath,
	}

	s, err := StartNatsServer(cfg, &allowAllAuth{})
	require.NoError(t, err)
	t.Cleanup(s.Shutdown)

	mqttAddr := fmt.Sprintf("127.0.0.1:%d", s.MqttPort())
	dial := func() *tls.Conn {
		conn, err := tls.Dial("tcp", mqttAddr, &tls.Config{InsecureSkipVerify: true})
		require.NoError(t, err)
		return conn
	}

	conn1 := dial()
	defer conn1.Close()
	require.Equal(t, int64(1), conn1.ConnectionState().PeerCertificates[0].SerialNumber.Int64())

	require.NoError(t, os.WriteFile(certPath, certV2, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyV2, 0o600))
	time.Sleep(35 * time.Millisecond)

	conn2 := dial()
	defer conn2.Close()
	require.Equal(t, int64(2), conn2.ConnectionState().PeerCertificates[0].SerialNumber.Int64())

	// Existing TLS connection stays open across reload.
	require.NoError(t, conn1.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	buf := make([]byte, 1)
	_, err = conn1.Read(buf)
	netErr, ok := errors.AsType[net.Error](err)
	require.True(t, ok && netErr.Timeout(), "expected existing connection to remain open, got %v", err)
}
