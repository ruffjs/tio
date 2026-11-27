package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Management is the subset of RabbitMQ's HTTP API the connector needs.
type Management struct {
	BaseURL  string
	User     string
	Password string
	VHost    string
	Client   *http.Client
}

type mgmtConnection struct {
	Name             string         `json:"name"`
	User             string         `json:"user"`
	VHost            string         `json:"vhost"`
	Protocol         string         `json:"protocol"`
	Node             string         `json:"node"`
	PeerHost         string         `json:"peer_host"`
	PeerPort         int            `json:"peer_port"`
	ConnectedAt      int64          `json:"connected_at"`
	ClientProperties map[string]any `json:"client_properties"`
}

func NewManagement(baseURL, user, password, vhost string) *Management {
	return &Management{
		BaseURL:  strings.TrimSuffix(baseURL, "/"),
		User:     user,
		Password: password,
		VHost:    vhost,
		Client:   &http.Client{Timeout: 10 * time.Second},
	}
}

// Connections lists MQTT connections in the configured vhost.
func (m *Management) Connections(ctx context.Context) ([]mgmtConnection, error) {
	var all []mgmtConnection
	body, err := m.do(ctx, http.MethodGet, "/api/connections", nil)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, fmt.Errorf("decode connections: %w", err)
	}
	result := all[:0]
	for _, c := range all {
		if c.VHost == m.VHost && strings.HasPrefix(c.Protocol, "MQTT") {
			result = append(result, c)
		}
	}
	return result, nil
}

func (m *Management) DeleteConnection(ctx context.Context, name string) error {
	_, err := m.do(ctx, http.MethodDelete, "/api/connections/"+url.PathEscape(name), nil)
	return err
}

func (m *Management) do(ctx context.Context, method, path string, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, m.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(m.User, m.Password)
	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("management %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
	}
	return data, nil
}
