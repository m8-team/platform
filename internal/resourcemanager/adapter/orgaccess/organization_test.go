package orgaccess

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/access/v1"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

type organizationRoundTrip func(*http.Request) (*http.Response, error)

func (f organizationRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOrganizationAuthorizationRequiresFreshIdentityAndAccessPermit(t *testing.T) {
	tenant := uuid.NewString()
	const issuer = "https://issuer.example"
	const audience = "resource-manager"
	cfg := OrganizationAuthorizationConfig{
		IntrospectionURL: issuer + "/introspect", Issuer: issuer, Audience: audience, AccessAudience: "access", ClientID: "rm",
		AccessURL: "https://access.example", Action: ports.OrganizationCreateAction,
	}
	tests := []struct {
		name        string
		claim       string
		value       any
		pdpStatus   int
		pdpResponse string
		pdpCalled   bool
		allowed     bool
	}{
		{name: "allow", pdpStatus: 200, pdpResponse: `{"decision":true}`, pdpCalled: true, allowed: true},
		{name: "inactive", claim: "active", value: false},
		{name: "wrong issuer", claim: "iss", value: "https://wrong.example"},
		{name: "wrong audience", claim: "aud", value: []string{"another-service"}},
		{name: "RM-only audience", claim: "aud", value: audience},
		{name: "wrong tenant", claim: "tenant_id", value: uuid.NewString()},
		{name: "wrong subject type", claim: "subject_type", value: "service_account"},
		{name: "missing subject", claim: "sub", value: ""},
		{name: "expired", claim: "exp", value: time.Now().Add(-time.Minute).Unix()},
		{name: "not yet valid", claim: "nbf", value: time.Now().Add(time.Minute).Unix()},
		{name: "unsupported token", claim: "token_type", value: "DPoP"},
		{name: "deny", pdpStatus: 200, pdpResponse: `{"decision":false}`, pdpCalled: true},
		{name: "empty decision", pdpStatus: 200, pdpResponse: `{}`, pdpCalled: true},
		{name: "redirect cannot carry credentials", pdpStatus: 307, pdpCalled: true},
		{name: "unavailable", pdpStatus: 503, pdpCalled: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			authorizer, err := NewOrganizationAuthorizer(cfg, "fixture-secret")
			if err != nil {
				t.Fatal(err)
			}
			pdpCalled := false
			authorizer.client.Transport = organizationRoundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case cfg.IntrospectionURL:
					id, secret, valid := r.BasicAuth()
					if !valid || id != "rm" || secret != "fixture-secret" || r.ParseForm() != nil || r.Form.Get("token") != "fixture-token" {
						t.Fatal("unexpected introspection request")
					}
					claims := map[string]any{"active": true, "iss": issuer, "aud": []string{audience, cfg.AccessAudience}, "sub": "principal",
						"token_type": "Bearer", "subject_type": "user", "tenant_id": tenant, "exp": time.Now().Add(time.Minute).Unix()}
					if tc.claim != "" {
						claims[tc.claim] = tc.value
					}
					body, err := json.Marshal(claims)
					if err != nil {
						t.Fatal(err)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
				case cfg.AccessURL + "/access/v1/evaluation":
					pdpCalled = true
					var request pb.EvaluateAccessRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					if r.Header.Get("Authorization") != "Bearer fixture-token" || request.GetSubject().GetId() != "principal" ||
						request.GetSubject().GetType() != "user" || request.GetAction().GetName() != cfg.Action ||
						request.GetResource().GetType() != "tenant" || request.GetResource().GetId() != tenant || request.GetContext() != nil {
						t.Fatal("unexpected Access request")
					}
					header := http.Header{"Location": []string{"https://unexpected.example"}}
					return &http.Response{StatusCode: tc.pdpStatus, Header: header, Body: io.NopCloser(strings.NewReader(tc.pdpResponse))}, nil
				default:
					t.Fatal("credential forwarded to an unexpected endpoint")
					return nil, errors.New("unexpected endpoint")
				}
			})
			ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer fixture-token"))
			ctx = peer.NewContext(ctx, &peer.Peer{AuthInfo: credentials.TLSInfo{}})
			principal, err := authorizer.AuthenticateOrganizationCaller(ctx)
			var decision ports.OrganizationCreationDecision
			if err == nil {
				decision, err = authorizer.AuthorizeOrganizationCreation(ctx, principal, tenant, 1)
			}
			if pdpCalled != tc.pdpCalled {
				t.Fatalf("Access called=%v, expected %v", pdpCalled, tc.pdpCalled)
			}
			if tc.allowed {
				if err != nil || decision.TenantID != tenant || decision.PrincipalID != "principal" ||
					time.Until(decision.ExpiresAt) <= 0 || time.Until(decision.ExpiresAt) > organizationDecisionLifetime {
					t.Fatalf("invalid permit: %+v, %v", decision, err)
				}
			} else if !errors.Is(err, ports.ErrOrganizationCreateDenied) &&
				!errors.Is(err, ports.ErrOrganizationUnauthenticated) &&
				!errors.Is(err, ports.ErrOrganizationAuthorizationUnavailable) {
				t.Fatalf("expected denied result: %v", err)
			}
		})
	}
}

func TestOrganizationBearerRejectsUntrustedSources(t *testing.T) {
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer value"))
	if _, ok := incomingBearer(ctx); ok {
		t.Fatal("accepted gRPC authorization on plaintext transport")
	}
	ctx = peer.NewContext(ctx, &peer.Peer{AuthInfo: credentials.TLSInfo{}})
	for _, values := range [][]string{{"Bearer a", "Bearer b"}, {"Bearer invalid token"}, {"Bearer\tvalue"}} {
		c := metadata.NewIncomingContext(ctx, metadata.MD{"authorization": values})
		if _, ok := incomingBearer(c); ok {
			t.Fatal("accepted ambiguous or malformed bearer")
		}
	}
	c := context.WithValue(ctx, httpAuthorizationKey{}, httpAuthorization{secure: true})
	if _, ok := incomingBearer(c); ok {
		t.Fatal("accepted synthesized gRPC metadata for gateway request")
	}
}
