package nats

import (
	"context"
	"log/slog"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"

	server "github.com/nats-io/nats-server/v2/server"
)

type NatsAuthenticator struct {
	authzFn       connector.AuthzFn
	bindingGetter connector.BindingGetter
	superUsers    []config.UserPassword
	appClient     config.NatsClientConfig
	sysClient     config.NatsClientConfig
	mqttPublisher config.NatsClientConfig
	appAcc        *server.Account
	sysAcc        *server.Account
	protocolMode  string
}

func NewNatsAuthenticator(
	authzFn connector.AuthzFn,
	bindingGetter connector.BindingGetter,
	superUsers []config.UserPassword,
	appClient, sysClient, mqttPublisher config.NatsClientConfig,
	protocolMode string,
) *NatsAuthenticator {
	return &NatsAuthenticator{
		authzFn:       authzFn,
		bindingGetter: bindingGetter,
		superUsers:    superUsers,
		appClient:     appClient,
		sysClient:     sysClient,
		mqttPublisher: mqttPublisher,
		protocolMode:  protocolMode,
	}
}

func (a *NatsAuthenticator) SetAccounts(appAcc, sysAcc *server.Account) {
	a.appAcc = appAcc
	a.sysAcc = sysAcc
}

func (a *NatsAuthenticator) Check(c server.ClientAuthentication) bool {
	opts := c.GetOpts()
	username := opts.Username
	password := opts.Password

	if a.isInternalAppUser(username, password) {
		return a.registerInternalAppUser(c)
	}
	if a.isInternalSysUser(username, password) {
		return a.registerInternalSysUser(c)
	}
	if a.isInternalMqttPublisher(username, password) {
		return a.registerInternalMqttPublisher(c)
	}

	return a.registerDynamicThing(c, username, password)
}

func (a *NatsAuthenticator) isInternalAppUser(username, password string) bool {
	return username == a.appClient.User && password == a.appClient.Password
}

func (a *NatsAuthenticator) isInternalSysUser(username, password string) bool {
	return username == a.sysClient.User && password == a.sysClient.Password
}

func (a *NatsAuthenticator) isInternalMqttPublisher(username, password string) bool {
	return username == a.mqttPublisher.User && password == a.mqttPublisher.Password
}

func (a *NatsAuthenticator) registerInternalAppUser(c server.ClientAuthentication) bool {
	slog.Debug("NATS internal APP client authenticated", "user", a.appClient.User)
	user := &server.User{
		Username: a.appClient.User,
		Password: a.appClient.Password,
		Account:  a.appAcc,
		Permissions: &server.Permissions{
			Publish: &server.SubjectPermission{
				Allow: []string{"$iothub.>", "$tio.>", "$JS.API.>", "$JS.FC.>", "$KV.>", "_INBOX.>", "tio.>"},
			},
			Subscribe: &server.SubjectPermission{
				Allow: []string{"$iothub.>", "$tio.>", "$JS.API.>", "_INBOX.>", "$KV.>", "tio.>"},
			},
		},
	}
	c.RegisterUser(user)
	return true
}

func (a *NatsAuthenticator) registerInternalSysUser(c server.ClientAuthentication) bool {
	slog.Debug("NATS internal SYS client authenticated", "user", a.sysClient.User)
	acc := a.sysAcc
	if acc == nil {
		return false
	}
	user := &server.User{
		Username: a.sysClient.User,
		Password: a.sysClient.Password,
		Account:  acc,
		Permissions: &server.Permissions{
			Publish: &server.SubjectPermission{
				Allow: []string{"$SYS.>", "$tio.>", "$iothub.>", "_INBOX.>"},
			},
			Subscribe: &server.SubjectPermission{
				Allow: []string{"$SYS.>", "$tio.events.>", "$tio.>", "_INBOX.>"},
			},
		},
	}
	c.RegisterUser(user)
	return true
}

func (a *NatsAuthenticator) registerInternalMqttPublisher(c server.ClientAuthentication) bool {
	slog.Debug("NATS internal MQTT publisher authenticated", "user", a.mqttPublisher.User)
	user := &server.User{
		Username: a.mqttPublisher.User,
		Password: a.mqttPublisher.Password,
		Account:  a.appAcc,
		Permissions: &server.Permissions{
			Publish: &server.SubjectPermission{
				Allow: []string{"$iothub.>", "tio.>"},
			},
			Subscribe: &server.SubjectPermission{
				Deny: []string{">"},
			},
		},
	}
	c.RegisterUser(user)
	return true
}

func (a *NatsAuthenticator) authenticateDynamicThing(authCtx connector.AuthContext) (connector.AuthResult, bool) {
	if authCtx.Username == "" && authCtx.Password == "" && !authCtx.HasClientCert {
		slog.Debug("NATS anonymous connection rejected")
		return connector.AuthResult{}, false
	}
	if a.authzFn == nil {
		return connector.AuthResult{}, false
	}
	result, ok := a.authzFn(authCtx)
	if !ok {
		slog.Info("NATS dynamic thing auth failed", "user", authCtx.Username)
		return connector.AuthResult{}, false
	}
	slog.Info("NATS dynamic thing authenticated", "thingId", result.Principal, "method", result.AuthMethod)
	return result, true
}

func (a *NatsAuthenticator) registerDynamicThing(c server.ClientAuthentication, username, password string) bool {
	if username == "" && password == "" {
		slog.Debug("NATS anonymous connection rejected")
		return false
	}

	certCN := a.extractCertCN(c)
	hasClientCert := certCN != ""

	authCtx := connector.AuthContext{
		ClientIdentifier: username,
		Username:         username,
		Password:         password,
		HasClientCert:    hasClientCert,
		CertCN:           certCN,
	}

	result, ok := a.authenticateDynamicThing(authCtx)
	if !ok {
		return false
	}

	thingId := result.Principal
	perms := a.thingPermissions(thingId, result.AuthMethod == "superuser-password", result.IsGateway)
	user := &server.User{
		Username:    thingId,
		Password:    password,
		Account:     a.appAcc,
		Permissions: perms,
	}
	c.RegisterUser(user)
	return true
}

func (a *NatsAuthenticator) extractCertCN(c server.ClientAuthentication) string {
	tlsState := c.GetTLSConnectionState()
	if tlsState == nil {
		return ""
	}
	if len(tlsState.PeerCertificates) == 0 {
		return ""
	}
	cert := tlsState.PeerCertificates[0]
	return cert.Subject.CommonName
}

func (a *NatsAuthenticator) thingPermissions(thingId string, isSuperUser bool, isGateway *bool) *server.Permissions {
	for _, su := range a.superUsers {
		if isSuperUser && su.Name == thingId {
			return &server.Permissions{
				Publish: &server.SubjectPermission{
					Allow: []string{">"},
				},
				Subscribe: &server.SubjectPermission{
					Allow: []string{">"},
				},
			}
		}
	}

	pubAllow, pubDeny, subAllow, subDeny := thingTopicPermissions(a.protocolMode, thingId)
	// MQTT /# also subscribes to the parent subject itself.
	subAllow = append(subAllow, "$MQTT.sub.>")
	if a.protocolMode == "legacy" || a.protocolMode == "dual" {
		subAllow = append(subAllow, "$iothub.events.things.>")
	}

	if a.bindingGetter != nil && (isGateway == nil || *isGateway) {
		boundIds, err := a.bindingGetter.GetBoundThingIds(context.Background(), thingId)
		if err != nil {
			slog.Error("get bound things for gateway permissions", "gateway", thingId, "error", err)
		} else {
			for _, bid := range boundIds {
				boundPubAllow, boundPubDeny, boundSubAllow, boundSubDeny := thingTopicPermissions(a.protocolMode, bid)
				pubAllow = append(pubAllow, boundPubAllow...)
				pubDeny = append(pubDeny, boundPubDeny...)
				subAllow = append(subAllow, boundSubAllow...)
				subDeny = append(subDeny, boundSubDeny...)
			}
		}
	}

	return &server.Permissions{
		Publish: &server.SubjectPermission{
			Allow: pubAllow,
			Deny:  pubDeny,
		},
		Subscribe: &server.SubjectPermission{
			Allow: subAllow,
			Deny:  subDeny,
		},
	}
}

// thingTopicPermissions returns the device topics for one thing in the given mode.
// Dual mode is the union of legacy and simple topics.
func thingTopicPermissions(mode, thingId string) (pubAllow, pubDeny, subAllow, subDeny []string) {
	if mode == "simple" || mode == "dual" {
		thingPrefix := "tio." + thingId + ".>"
		pubAllow = append(pubAllow, thingPrefix)
		pubDeny = append(pubDeny, "tio."+thingId+".down", "tio."+thingId+".down.>")
		subAllow = append(subAllow, thingPrefix)
		subDeny = append(subDeny, "tio."+thingId+".up", "tio."+thingId+".up.>")
	}
	if mode == "legacy" || mode == "dual" {
		thingPrefix := "$iothub.things." + thingId
		userPrefix := "$iothub.user.things." + thingId
		gatewayPrefix := "$iothub.user.gateways." + thingId
		pubAllow = append(pubAllow, thingPrefix+".>", userPrefix+".>", gatewayPrefix+".>")
		subAllow = append(subAllow, thingPrefix+".>", userPrefix+".>", gatewayPrefix+".>", thingPrefix, userPrefix, gatewayPrefix)
	}
	return
}
