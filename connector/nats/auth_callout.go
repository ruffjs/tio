package nats

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
)

const (
	authCalloutQueueGroup            = "tio-auth"
	defaultAuthCalloutMaxConcurrency = 128
)

type authCalloutService struct {
	nc       *nats.Conn
	sub      *nats.Subscription
	auth     *NatsAuthenticator
	issuerKP nkeys.KeyPair
	xkp      nkeys.KeyPair
	sem      chan struct{}
	wg       sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

func loadNKeySeed(inline, filePath string, expectedPrefix byte) (nkeys.KeyPair, error) {
	seed := strings.TrimSpace(inline)
	if seed == "" && filePath != "" {
		b, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read nkey seed file %q: %w", filePath, err)
		}
		seed = strings.TrimSpace(string(b))
	}
	if seed == "" {
		return nil, errors.New("nkey seed is empty")
	}

	var (
		kp  nkeys.KeyPair
		err error
	)
	if expectedPrefix == 'X' {
		kp, err = nkeys.FromCurveSeed([]byte(seed))
	} else {
		kp, err = nkeys.FromSeed([]byte(seed))
	}
	if err != nil {
		return nil, fmt.Errorf("parse nkey seed: %w", err)
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return nil, fmt.Errorf("derive nkey public key: %w", err)
	}
	if len(pub) == 0 || pub[0] != expectedPrefix {
		return nil, fmt.Errorf("nkey public key must start with %q, got %q", expectedPrefix, pub[:min(1, len(pub))])
	}
	return kp, nil
}

func startAuthCallout(
	parent context.Context,
	urls []string,
	clientCfg config.NatsClientConfig,
	issuerKP nkeys.KeyPair,
	xkp nkeys.KeyPair,
	auth *NatsAuthenticator,
	maxConcurrency int,
) (*authCalloutService, error) {
	if issuerKP == nil {
		return nil, errors.New("auth callout issuer key pair is required")
	}
	if auth == nil {
		return nil, errors.New("authenticator is required")
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultAuthCalloutMaxConcurrency
	}

	opts := []nats.Option{
		nats.Name("tio-auth-callout"),
		nats.UserInfo(clientCfg.User, clientCfg.Password),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(500 * time.Millisecond),
		nats.Timeout(5 * time.Second),
	}
	if tlsOpt, err := natsClientTLSOptions(clientCfg.TLS); err != nil {
		return nil, fmt.Errorf("build auth client TLS: %w", err)
	} else if tlsOpt != nil {
		opts = append(opts, tlsOpt)
	}

	nc, err := nats.Connect(strings.Join(urls, ","), opts...)
	if err != nil {
		return nil, fmt.Errorf("connect auth callout client: %w", err)
	}

	ctx, cancel := context.WithCancel(parent)
	svc := &authCalloutService{
		nc:       nc,
		auth:     auth,
		issuerKP: issuerKP,
		xkp:      xkp,
		sem:      make(chan struct{}, maxConcurrency),
		ctx:      ctx,
		cancel:   cancel,
	}

	sub, err := nc.QueueSubscribe(server.AuthCalloutSubject, authCalloutQueueGroup, svc.handleMessage)
	if err != nil {
		cancel()
		nc.Close()
		return nil, fmt.Errorf("subscribe %s: %w", server.AuthCalloutSubject, err)
	}
	if err := nc.FlushTimeout(5 * time.Second); err != nil {
		_ = sub.Unsubscribe()
		cancel()
		nc.Close()
		return nil, fmt.Errorf("flush auth callout subscription: %w", err)
	}
	svc.sub = sub
	return svc, nil
}

func (s *authCalloutService) handleMessage(msg *nats.Msg) {
	select {
	case s.sem <- struct{}{}:
	case <-s.ctx.Done():
		return
	default:
		metrics.AuthCalloutRequests.WithLabelValues("dropped").Inc()
		return
	}
	metrics.AuthCalloutInFlight.Inc()
	s.wg.Go(func() {
		defer func() {
			metrics.AuthCalloutInFlight.Dec()
			<-s.sem
		}()
		s.process(msg)
	})
}

func (s *authCalloutService) process(msg *nats.Msg) {
	start := time.Now()
	outcome := "error"
	defer func() {
		metrics.AuthCalloutRequests.WithLabelValues(outcome).Inc()
		metrics.AuthCalloutDuration.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
	}()

	if s.ctx.Err() != nil {
		return
	}
	raw := msg.Data
	serverXKey := ""
	if msg.Header != nil {
		serverXKey = msg.Header.Get(server.AuthRequestXKeyHeader)
	}
	if serverXKey != "" {
		if s.xkp == nil {
			slog.Warn("auth callout received encrypted request without xkey configured")
			return
		}
		opened, err := s.xkp.Open(raw, serverXKey)
		if err != nil {
			slog.Warn("auth callout decrypt request failed", "error", err)
			return
		}
		raw = opened
	}

	reqClaims, err := jwt.DecodeAuthorizationRequestClaims(string(raw))
	if err != nil {
		slog.Warn("auth callout decode request failed", "error", err)
		return
	}

	username := reqClaims.ConnectOptions.Username
	password := reqClaims.ConnectOptions.Password
	clientID := cmp.Or(reqClaims.ConnectOptions.Name, username)
	certCN := extractPEMCertCN(reqClaims.TLS)

	resp := jwt.NewAuthorizationResponseClaims(reqClaims.UserNkey)
	resp.Audience = reqClaims.Server.ID

	if s.ctx.Err() != nil {
		return
	}
	result, ok := s.auth.authenticateDynamicThing(connector.AuthContext{
		ClientIdentifier: clientID,
		Username:         username,
		Password:         password,
		HasClientCert:    certCN != "",
		CertCN:           certCN,
	})
	if !ok {
		outcome = "deny"
		resp.Error = "authorization failed"
	} else {
		uc := jwt.NewUserClaims(reqClaims.UserNkey)
		uc.Audience = AppAccountName
		uc.Name = result.Principal
		perms := s.auth.thingPermissions(result.Principal, result.AuthMethod == "superuser-password", result.IsGateway)
		if perms != nil {
			if perms.Publish != nil {
				uc.Permissions.Pub.Allow = perms.Publish.Allow
				uc.Permissions.Pub.Deny = perms.Publish.Deny
			}
			if perms.Subscribe != nil {
				uc.Permissions.Sub.Allow = perms.Subscribe.Allow
				uc.Permissions.Sub.Deny = perms.Subscribe.Deny
			}
		}
		userJWT, err := uc.Encode(s.issuerKP)
		if err != nil {
			slog.Error("auth callout encode user jwt failed", "thingId", result.Principal, "error", err)
			resp.Error = "internal authorization error"
		} else {
			outcome = "allow"
			resp.Jwt = userJWT
		}
	}

	token, err := resp.Encode(s.issuerKP)
	if err != nil {
		slog.Error("auth callout encode response jwt failed", "error", err)
		return
	}
	payload := []byte(token)
	if serverXKey != "" && s.xkp != nil {
		sealed, err := s.xkp.Seal(payload, serverXKey)
		if err != nil {
			slog.Error("auth callout encrypt response failed", "error", err)
			return
		}
		payload = sealed
	}
	if err := msg.Respond(payload); err != nil && s.ctx.Err() == nil {
		slog.Warn("auth callout respond failed", "error", err)
	}
}

func (s *authCalloutService) Close() {
	s.cancel()
	if s.sub != nil {
		_ = s.sub.Unsubscribe()
	}
	s.wg.Wait()
	if s.nc != nil {
		_ = s.nc.Drain()
		s.nc.Close()
	}
}

func extractPEMCertCN(info *jwt.ClientTLS) string {
	if info == nil {
		return ""
	}
	for _, chain := range info.VerifiedChains {
		if len(chain) == 0 {
			continue
		}
		if cn := parsePEMCN(chain[0]); cn != "" {
			return cn
		}
	}
	return ""
}

func parsePEMCN(pemStr string) string {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return ""
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return ""
	}
	return cert.Subject.CommonName
}
