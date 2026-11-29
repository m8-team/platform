package orgaccess

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/access/v1"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

const organizationDecisionLifetime = 3 * time.Second

var (
	errOrganizationAuthorizationConfig = errors.New("organization identity and Access configuration is invalid")
	bearerToken                        = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)
)

type OrganizationAuthorizationConfig struct {
	IntrospectionURL, Issuer, Audience, AccessAudience, ClientID string
	AccessURL, Action, CAFile                                    string
}

type OrganizationAuthorizer struct {
	config       OrganizationAuthorizationConfig
	clientSecret string
	client       *http.Client
}

func NewOrganizationAuthorizer(cfg OrganizationAuthorizationConfig, secret string) (*OrganizationAuthorizer, error) {
	for _, address := range []string{cfg.IntrospectionURL, cfg.Issuer, cfg.AccessURL} {
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errOrganizationAuthorizationConfig
		}
	}
	if cfg.ClientID == "" || secret == "" || cfg.Audience == "" || cfg.AccessAudience == "" || cfg.AccessAudience == cfg.Audience || cfg.Action != ports.OrganizationCreateAction {
		return nil, errOrganizationAuthorizationConfig
	}
	var transport http.RoundTripper
	if cfg.CAFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, errOrganizationAuthorizationConfig
		}
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errOrganizationAuthorizationConfig
		}
		base, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errOrganizationAuthorizationConfig
		}
		custom := base.Clone()
		custom.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
		transport = custom
	}
	cfg.AccessURL = strings.TrimRight(cfg.AccessURL, "/") + "/access/v1/evaluation"
	return &OrganizationAuthorizer{config: cfg, clientSecret: secret, client: &http.Client{
		Timeout:       2 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type httpAuthorization struct {
	values []string
	secure bool
}

// CaptureHTTPAuthorization preserves the actual HTTP header before the
// gateway maps headers into gRPC metadata.
func CaptureHTTPAuthorization(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credential := httpAuthorization{values: r.Header.Values("Authorization"), secure: r.TLS != nil}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), httpAuthorizationKey{}, credential)))
	})
}

type httpAuthorizationKey struct{}

func incomingBearer(ctx context.Context) (string, bool) {
	credential, httpRequest := ctx.Value(httpAuthorizationKey{}).(httpAuthorization)
	if !httpRequest {
		p, ok := peer.FromContext(ctx)
		if !ok {
			return "", false
		}
		_, credential.secure = p.AuthInfo.(credentials.TLSInfo)
		credential.values = metadata.ValueFromIncomingContext(ctx, "authorization")
	}
	if !credential.secure || len(credential.values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(credential.values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(token) > 8192 || !bearerToken.MatchString(token) {
		return "", false
	}
	return token, true
}

type introspectionClaims struct {
	Active      bool            `json:"active"`
	TokenType   string          `json:"token_type"`
	Issuer      string          `json:"iss"`
	Subject     string          `json:"sub"`
	SubjectType string          `json:"subject_type"`
	Tenant      string          `json:"tenant_id"`
	Audience    json.RawMessage `json:"aud"`
	Expires     int64           `json:"exp"`
	NotBefore   int64           `json:"nbf"`
}

func hasAudience(raw json.RawMessage, expected string) bool {
	var audience string
	if json.Unmarshal(raw, &audience) == nil && audience == expected {
		return true
	}
	var audiences []string
	if json.Unmarshal(raw, &audiences) == nil {
		for _, audience := range audiences {
			if audience == expected {
				return true
			}
		}
	}
	return false
}

func (a *OrganizationAuthorizer) AuthenticateOrganizationCaller(ctx context.Context) (ports.OrganizationPrincipal, error) {
	var deny ports.OrganizationPrincipal
	token, ok := incomingBearer(ctx)
	if !ok {
		return deny, ports.ErrOrganizationUnauthenticated
	}
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.config.IntrospectionURL, strings.NewReader(form.Encode()))
	if err != nil {
		return deny, ports.ErrOrganizationCreateDenied
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(a.config.ClientID, a.clientSecret)
	var claims introspectionClaims
	if err := a.readJSON(req, &claims); err != nil {
		if ctx.Err() != nil {
			return deny, ctx.Err()
		}
		return deny, ports.ErrOrganizationAuthorizationUnavailable
	}
	tenant, err := uuid.Parse(claims.Tenant)
	if err != nil || tenant == uuid.Nil || tenant.String() != claims.Tenant {
		return deny, ports.ErrOrganizationUnauthenticated
	}
	now := time.Now()
	expires := time.Unix(claims.Expires, 0)
	if !claims.Active || !strings.EqualFold(claims.TokenType, "Bearer") || claims.Issuer != a.config.Issuer ||
		!hasAudience(claims.Audience, a.config.Audience) || !hasAudience(claims.Audience, a.config.AccessAudience) ||
		claims.SubjectType != "user" || claims.Subject == "" || len(claims.Subject) > 128 || claims.Subject != strings.TrimSpace(claims.Subject) ||
		!now.Before(expires) || now.Before(time.Unix(claims.NotBefore, 0)) {
		return deny, ports.ErrOrganizationUnauthenticated
	}
	return ports.OrganizationPrincipal{TenantID: claims.Tenant, PrincipalID: claims.Subject, ExpiresAt: expires}, nil
}

func (a *OrganizationAuthorizer) AuthorizeOrganizationCreation(ctx context.Context, principal ports.OrganizationPrincipal, tenant string, revision int64) (ports.OrganizationCreationDecision, error) {
	var deny ports.OrganizationCreationDecision
	token, ok := incomingBearer(ctx)
	if !ok || principal.TenantID != tenant || principal.PrincipalID == "" || revision < 1 {
		return deny, ports.ErrOrganizationCreateDenied
	}
	expires := principal.ExpiresAt
	now := time.Now()
	if !now.Before(expires) {
		return deny, ports.ErrOrganizationUnauthenticated
	}
	deadline := now.Add(organizationDecisionLifetime)
	if expires.Before(deadline) {
		deadline = expires
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	decision := ports.OrganizationCreationDecision{TenantID: tenant, PrincipalID: principal.PrincipalID, ExpiresAt: deadline}
	if err := a.evaluate(ctx, token, decision.PrincipalID, a.config.Action, "tenant", tenant); err != nil {
		return deny, err
	}
	return decision, nil
}

func (a *OrganizationAuthorizer) AuthorizeOrganizationReplay(ctx context.Context, decision ports.OrganizationCreationDecision, organizationID string) error {
	token, ok := incomingBearer(ctx)
	if !ok || !time.Now().Before(decision.ExpiresAt) {
		return ports.ErrOrganizationCreateDenied
	}
	return a.evaluate(ctx, token, decision.PrincipalID, ports.OrganizationReadAction, "organization", organizationID)
}

func (a *OrganizationAuthorizer) evaluate(ctx context.Context, token, principal, action, kind, id string) error {
	payload, err := json.Marshal(&pb.EvaluateAccessRequest{
		Subject:  &pb.Subject{Type: "user", Id: principal},
		Action:   &pb.Action{Name: action},
		Resource: &pb.Resource{Type: kind, Id: id},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.config.AccessURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	var result pb.EvaluateAccessResponse
	if err := a.readJSON(req, &result); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errDependencyDenied) {
			return ports.ErrOrganizationCreateDenied
		}
		return ports.ErrOrganizationAuthorizationUnavailable
	}
	if !result.Decision {
		return ports.ErrOrganizationCreateDenied
	}
	return ctx.Err()
}

var errDependencyDenied = errors.New("authorization dependency denied the request")

func (a *OrganizationAuthorizer) readJSON(req *http.Request, result any) error {
	req.Header.Set("Accept", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return errDependencyDenied
	}
	if res.StatusCode != http.StatusOK {
		return errors.New("authorization dependency returned an unsuccessful status")
	}
	const limit = 32 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(body) > limit {
		return errors.New("invalid authorization response body")
	}
	return json.Unmarshal(body, result)
}
