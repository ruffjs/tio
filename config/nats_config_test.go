package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/config"
)

func loadConfig(t *testing.T, body string) config.Config {
	t.Helper()
	cfg, err := loadConfigErr(t, body)
	require.NoError(t, err)
	return cfg
}

func loadConfigErr(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return config.LoadConfigFile(path)
}

func TestNatsBridgeQueueDefaults(t *testing.T) {
	cfg := loadConfig(t, "nats:\n  enabled: false\n")
	require.Equal(t, 20000, cfg.Nats.BridgeQueue.MaxMessages)
	require.EqualValues(t, 64<<20, cfg.Nats.BridgeQueue.MaxBytes)
	require.Equal(t, 256, cfg.Nats.BridgeQueue.MaxInflight)
}

func TestNatsBridgeQueueOverride(t *testing.T) {
	cfg := loadConfig(t, `
nats:
  enabled: false
  bridgeQueue:
    maxMessages: 100
    maxBytes: 3m
    maxInflight: 64
`)
	require.Equal(t, 100, cfg.Nats.BridgeQueue.MaxMessages)
	require.EqualValues(t, 3<<20, cfg.Nats.BridgeQueue.MaxBytes)
	require.Equal(t, 64, cfg.Nats.BridgeQueue.MaxInflight)
}

func TestNatsBridgeQueuePartialOverride(t *testing.T) {
	cfg := loadConfig(t, `
nats:
  enabled: false
  bridgeQueue:
    maxMessages: 100
`)
	require.Equal(t, 100, cfg.Nats.BridgeQueue.MaxMessages)
	require.EqualValues(t, 64<<20, cfg.Nats.BridgeQueue.MaxBytes)
	require.Equal(t, 256, cfg.Nats.BridgeQueue.MaxInflight)
}

func TestNatsBridgeQueueNumericBytes(t *testing.T) {
	cfg := loadConfig(t, "nats:\n  enabled: false\n  bridgeQueue:\n    maxBytes: 3145728\n")
	require.EqualValues(t, 3<<20, cfg.Nats.BridgeQueue.MaxBytes)
}

func TestNatsBridgeQueueRejectsZero(t *testing.T) {
	_, err := loadConfigErr(t, "nats:\n  enabled: true\n  bridgeQueue:\n    maxMessages: 0\n")
	require.ErrorContains(t, err, "maxMessages")
}

func TestNatsBridgeQueueRejectsNegative(t *testing.T) {
	_, err := loadConfigErr(t, "nats:\n  enabled: true\n  bridgeQueue:\n    maxBytes: -1\n")
	require.Error(t, err)
	_, err = loadConfigErr(t, "nats:\n  enabled: true\n  bridgeQueue:\n    maxInflight: -1\n")
	require.ErrorContains(t, err, "maxInflight")
}

func TestNatsBridgeQueueRejectsUnknownField(t *testing.T) {
	_, err := loadConfigErr(t, "nats:\n  enabled: false\n  bridgeQueue:\n    maxBytez: 3m\n")
	require.Error(t, err)
}
