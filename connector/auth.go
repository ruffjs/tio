package connector

import "context"

type AuthContext struct {
	ClientIdentifier string
	Username         string
	Password         string
	HasClientCert    bool
	CertCN           string
}

type AuthResult struct {
	Principal  string
	AuthMethod string
	// IsGateway indicates whether the authenticated thing is a gateway.
	// Nil means unknown (legacy/custom authzFn), so callers still query bindings.
	IsGateway *bool
}

type AuthzFn func(authCtx AuthContext) (AuthResult, bool)

type BindingGetter interface {
	IsBoundGateway(ctx context.Context, thingId, gatewayThingId string) (bool, error)
	GetBoundThingIds(ctx context.Context, gatewayThingId string) ([]string, error)
}
