package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	spicepb "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/google/uuid"
	"github.com/m8-team/platform/internal/access/adapters/authzen"
	"github.com/m8-team/platform/internal/access/adapters/spicedb"
	"github.com/m8-team/platform/internal/access/adapters/ydbcheckpoint"
	"github.com/m8-team/platform/internal/access/app/policyjournal"
	"github.com/m8-team/platform/internal/access/app/projection"
	"github.com/m8-team/platform/internal/access/domain"
	"github.com/m8-team/platform/internal/integration/accessrm"
	"github.com/m8-team/platform/internal/platform/event"
	grpcserver "github.com/m8-team/platform/internal/platform/server/grpc"
	eventpb "github.com/m8-team/platform/internal/proto/m8/platform/event/v1"
	pb "github.com/m8-team/platform/internal/proto/m8/platform/resourcemanager/v1"
	"github.com/m8-team/platform/internal/resourcemanager"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/orgaccess"
	rmydb "github.com/m8-team/platform/internal/resourcemanager/adapter/ydb"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
	"github.com/m8-team/platform/internal/resourcemanager/v1engine"
	sdk "github.com/ydb-platform/ydb-go-sdk/v3"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topicoptions"
	"github.com/ydb-platform/ydb-go-sdk/v3/topic/topictypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const stagingCreateAction = ports.OrganizationCreateAction

type stagingBindings map[projection.Key]projection.Snapshot

func (s stagingBindings) LoadCurrent(_ context.Context, key projection.Key) (projection.Snapshot, error) {
	snapshot, ok := s[key]
	if !ok {
		return snapshot, projection.ErrInvalidEvent
	}
	return snapshot, nil
}

type stagingPDPGate struct {
	entered chan struct{}
	release chan struct{}
}

type stagingPrincipalKey struct{}

type stagingResolver struct{}

func (stagingResolver) AuthenticatedPrincipal(ctx context.Context) (authzen.Principal, error) {
	principal, ok := ctx.Value(stagingPrincipalKey{}).(authzen.Principal)
	if !ok {
		return principal, authzen.ErrUnauthenticated
	}
	return principal, nil
}

func TestOrganizationAuthorizationStaging(t *testing.T) {
	dir := os.Getenv("M8_RM_STAGING_FIXTURE_DIR")
	if dir == "" {
		t.Skip("run deploy/event/resource-manager-auth-staging.sh")
	}
	budget := 2 * time.Minute
	if load, err := time.ParseDuration(os.Getenv("M8_RM_STAGING_LOAD_DURATION")); err == nil && load > 0 && load <= 30*time.Minute {
		budget += load
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	driver, err := sdk.Open(ctx, "grpc://localhost:2136/local")
	if err != nil {
		t.Fatal(err)
	}
	defer driver.Close(ctx)
	connector, err := sdk.Connector(driver)
	if err != nil {
		t.Fatal(err)
	}
	defer connector.Close()
	db := sql.OpenDB(connector)
	defer db.Close()

	prefix := "/local/rm_auth_stage_" + uuid.NewString()
	topic := prefix + "/organization_events_pilot"
	for _, path := range []string{prefix, prefix + "/m8-resource-manager", prefix + "/m8-access"} {
		if err := driver.Scheme().MakeDirectory(ctx, path); err != nil {
			t.Fatal(err)
		}
	}
	apply := func(prefix, ddl string) {
		t.Helper()
		for _, statement := range strings.Split(ddl, ";") {
			if strings.TrimSpace(statement) == "" || strings.HasPrefix(strings.TrimSpace(statement), "PRAGMA TablePathPrefix") {
				continue
			}
			if _, err := db.ExecContext(ctx, "PRAGMA TablePathPrefix(\""+prefix+"\");\n"+statement+";"); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	apply("/local", string(read("../../deploy/event/schema.yql")))
	apply(prefix, "CREATE TABLE `m8-resource-manager/org_structure_heads` (tenant_id Utf8 NOT NULL,organization_id Utf8 NOT NULL,active_revision Uint64 NOT NULL,active_snapshot_id Utf8 NOT NULL,updated_at Timestamp NOT NULL,PRIMARY KEY(tenant_id,organization_id));")
	apply(prefix, "CREATE TABLE `m8-resource-manager/outbox` (event_id Utf8 NOT NULL,aggregate_type Utf8 NOT NULL,aggregate_id Utf8 NOT NULL,aggregate_revision Uint64 NOT NULL,event_type Utf8 NOT NULL,topic Utf8 NOT NULL,partition_key Utf8 NOT NULL,payload JsonDocument NOT NULL,status Utf8 NOT NULL,attempt_count Uint32 NOT NULL,created_at Timestamp NOT NULL,PRIMARY KEY(event_id));")
	for _, name := range []string{"003_unified_resources.sql", "005_resource_metadata.sql"} {
		ddl := string(read(filepath.Join("../../internal/resourcemanager/adapter/ydb/testdata", name)))
		var sqlLines []string
		for _, line := range strings.Split(ddl, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				sqlLines = append(sqlLines, line)
			}
		}
		apply(prefix, strings.Join(sqlLines, "\n"))
	}
	catalog, err := rmydb.NewCatalog(db, prefix)
	if err != nil {
		t.Fatal(err)
	}
	tenant, err := catalog.Create(ctx, v1engine.Record{Kind: v1engine.Tenant, Name: "Staging tenant"}, "parent")
	if err != nil {
		t.Fatal(err)
	}
	otherTenant, err := catalog.Create(ctx, v1engine.Record{Kind: v1engine.Tenant, Name: "Other staging tenant"}, "other-parent")
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.Topic().Create(ctx, topic, topicoptions.CreateWithConsumer(topictypes.Consumer{Name: "staging"})); err != nil {
		t.Fatal(err)
	}
	for _, grant := range []string{
		"SELECT ON `/local/replica_owners`",
		"SELECT, UPDATE ROW ON `/local/replica_publication_guards`, `" + topic + "`",
		"SELECT, UPDATE ROW ON `" + prefix + "/m8-resource-manager/resource_records`, `" + prefix + "/m8-resource-manager/resource_create_requests`, `" + prefix + "/m8-resource-manager/org_structure_heads`",
	} {
		if err := driver.Query().Exec(ctx, "GRANT "+grant+" TO rmpublisher;"); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := event.NewTransactor(driver, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	slot := event.ReplicaSlot{Namespace: "rm-staging", StatefulSetUID: uuid.NewString(), PodName: "rm-staging-0"}
	if err := tx.ActivateReplicaSet(ctx, slot.Namespace, "rm-staging", slot.StatefulSetUID, true, nil, func(context.Context) (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	podUID := uuid.NewString()
	if err := slot.Reconcile(ctx, tx, func(context.Context) (string, bool, error) { return podUID, false, nil }); err != nil {
		t.Fatal(err)
	}

	model := "rm-stage-v1"
	definitions, err := accessrm.PermissionDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	permissionCatalog, err := spicedb.NewStaticPermissionCatalog(definitions)
	if err != nil {
		t.Fatal(err)
	}
	spiceToken := strings.TrimSpace(string(read(filepath.Join(dir, "spice-key"))))
	spice, err := spicedb.NewClient(spicedb.Config{Endpoint: "127.0.0.1:55051", BearerToken: spiceToken, ModelRevision: model, AllowInsecureLoopback: true}, permissionCatalog)
	if err != nil {
		t.Fatal(err)
	}
	defer spice.Close()
	spiceConn, err := grpc.NewClient("127.0.0.1:55051", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer spiceConn.Close()
	graphCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+spiceToken)
	schema := spicepb.NewSchemaServiceClient(spiceConn)
	if _, err := schema.WriteSchema(graphCtx, &spicepb.WriteSchemaRequest{Schema: string(read("../../internal/access/schema/m8.zed"))}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"schema.sql", "schema_policy_v2.sql"} {
		apply(prefix, string(read("../../internal/access/adapters/ydbcheckpoint/"+name)))
	}
	checkpoint, err := ydbcheckpoint.New(db, prefix, "staging-access", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tenantID, err := domain.NewTenantID(tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	resources, err := accessrm.NewResourceProjectionWorker(catalog, checkpoint, spice, permissionCatalog, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	projector, err := projection.New(permissionCatalog, spice, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	bindings := stagingBindings{}
	worker, err := projection.NewWorker(projector, bindings, checkpoint, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	reconcile := func(kind projection.Kind, id string) error {
		return resources.ReconcileKey(ctx, projection.Key{TenantID: tenantID, Kind: kind, AggregateID: id})
	}
	var policyHead uint64
	projectBindings := func(beforeProjection func() error, snapshots ...projection.Snapshot) error {
		mutation := policyjournal.Mutation{TenantID: tenantID, ExpectedHead: policyHead,
			Bootstrap: policyHead == 0, ID: uuid.NewString()}
		for _, snapshot := range snapshots {
			bindings[snapshot.Key] = snapshot
			mutation.Jobs = append(mutation.Jobs, policyjournal.Job{Key: snapshot.Key, RequiredRevision: snapshot.Revision})
		}
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		head, err := checkpoint.PublishPolicyMutationTx(ctx, tx, mutation)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if beforeProjection != nil {
			if err := beforeProjection(); err != nil {
				return err
			}
		}
		for _, snapshot := range snapshots {
			if err := worker.ReconcileKey(ctx, snapshot.Key); err != nil {
				return err
			}
			if err := checkpoint.CommitPolicyJob(ctx, head, snapshot.Key); err != nil {
				return err
			}
		}
		policyHead = head
		return nil
	}
	creator := stagingBinding(t, tenantID, "tenant", tenant.ID, stagingCreateAction, "staging-user")
	secondCreator := stagingBinding(t, tenantID, "tenant", tenant.ID, stagingCreateAction, "staging-second")
	if err := projectBindings(nil, creator, secondCreator); err != nil {
		t.Fatal(err)
	}

	stageSecret, browserToken, deniedToken, secondToken := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	var expectedSecret atomic.Value
	expectedSecret.Store(stageSecret)
	const issuer = "https://identity.staging.invalid"
	const audience = "m8-resource-manager-staging"
	const accessAudience = "m8-access-staging"
	var revoked atomic.Bool
	subjectFor := func(token string) string {
		switch token {
		case browserToken:
			if !revoked.Load() {
				return "staging-user"
			}
		case secondToken:
			return "staging-second"
		case deniedToken:
			return "unprivileged-user"
		}
		return ""
	}
	idp := stagingTLSServer(t, dir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, secret, ok := r.BasicAuth()
		if r.Method != http.MethodPost || !ok || client != "rm-staging" || secret != expectedSecret.Load().(string) || r.ParseForm() != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		subject := subjectFor(r.Form.Get("token"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"active": subject != "", "token_type": "Bearer", "iss": issuer, "sub": subject, "subject_type": "user", "aud": []string{audience, accessAudience}, "tenant_id": tenant.ID, "exp": time.Now().Add(time.Minute).Unix()})
	}))
	defer idp.Close()
	pdp, err := accessrm.NewProductionPDP(ctx, stagingResolver{}, catalog, checkpoint, spice, model)
	if err != nil {
		t.Fatal(err)
	}
	var nextEvaluation atomic.Pointer[stagingPDPGate]
	access := stagingTLSServer(t, dir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate := nextEvaluation.Swap(nil); gate != nil {
			close(gate.entered)
			select {
			case <-gate.release:
			case <-r.Context().Done():
				return
			}
		}
		subject := subjectFor(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if subject == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id, _ := domain.NewTenantID(tenant.ID)
		person, _ := domain.NewSubject("user", subject)
		principal := authzen.Principal{TenantID: id, Subject: person}
		pdp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), stagingPrincipalKey{}, principal)))
	}))
	defer access.Close()

	cfg := stagingResourceManagerConfig(t, dir, prefix, topic, slot, podUID, stageSecret)
	cfg.OrganizationAuthorization = orgaccess.OrganizationAuthorizationConfig{
		IntrospectionURL: idp.URL, Issuer: issuer, Audience: audience, AccessAudience: accessAudience, ClientID: "rm-staging",
		AccessURL: access.URL, Action: stagingCreateAction, CAFile: cfg.PilotTLSCertFile,
	}
	grantRead := func(id, principal string) func() error {
		t.Helper()
		binding := stagingBinding(t, tenantID, "organization", id, ports.OrganizationReadAction, principal)
		if err := projectBindings(nil, binding); err != nil {
			t.Fatal(err)
		}
		return func() error {
			binding.RoleBinding = nil
			binding.Revision++
			return projectBindings(nil, binding)
		}
	}
	beforeCreate := func() error { return reconcile(projection.KindRMTenant, tenant.ID) }
	staleTenant := func() error {
		_, err := catalog.Update(ctx, v1engine.Tenant, tenant.ID, tenant.Revision, tenant.Name+" updated", tenant.Description, tenant.Labels)
		return err
	}
	replacementSecret := uuid.NewString()
	rotate := func() { expectedSecret.Store(replacementSecret) }
	beforeReplay := func(id string) error { return reconcile(projection.KindRMOrganization, id) }
	id := verifyNetworkOrganization(t, ctx, cfg, tenant.ID, otherTenant.ID, browserToken, deniedToken, secondToken, &revoked, beforeCreate, staleTenant, beforeReplay, grantRead, rotate, &nextEvaluation)
	replacement := cfg.IdentityClientSecretFile + ".replacement"
	if err := os.WriteFile(replacement, []byte(replacementSecret), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, cfg.IdentityClientSecretFile); err != nil {
		t.Fatal(err)
	}

	revokeGrant := func(beforeProjection func() error) error {
		creator.RoleBinding = nil
		creator.Revision++
		return projectBindings(beforeProjection, creator)
	}
	verifyRevokedOrganizationGrant(t, ctx, cfg, browserToken, tenant.ID, id, revokeGrant)
	verifyStagingPublication(t, ctx, cfg, driver, db, tenant.ID, id)
	if os.Getenv("M8_RM_STAGING_LOAD_DURATION") != "" {
		if os.Getenv("M8_RM_STAGING_RECOVERY") == "1" {
			t.Fatal("run workload and recovery drills in separate clean databases")
		}
		runOrganizationStagingLoad(t, cfg, slot, tx, driver, db, tenant.ID, id, secondToken)
	}
	verifyStagingRecovery(t, ctx, cfg, slot, tx, driver, db, tenant.ID, id)
}

func stagingBinding(t *testing.T, tenant domain.TenantID, kind, id, action, person string) projection.Snapshot {
	t.Helper()
	permission, err := domain.NewPermission(action)
	if err != nil {
		t.Fatal(err)
	}
	role, err := domain.NewRole(domain.RoleInput{TenantID: tenant, ID: uuid.NewString(), Name: "staging_role", Permissions: []domain.Permission{permission}, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	subject, err := domain.NewSubject("user", person)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := domain.NewResource(kind, id)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := domain.NewRoleBinding(domain.RoleBindingInput{TenantID: tenant, RoleID: role.ID(), ID: uuid.NewString(), Scope: scope, Subject: subject, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	key := projection.Key{TenantID: tenant, Kind: projection.KindRoleBinding, AggregateID: binding.ID()}
	return projection.Snapshot{Key: key, Revision: 1, RoleBinding: &projection.RoleBindingState{Role: role, Binding: binding}}
}

func stagingTLSServer(t *testing.T, dir string, handler http.Handler) *httptest.Server {
	t.Helper()
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "certs", "cert.pem"), filepath.Join(dir, "certs", "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	server.StartTLS()
	return server
}

func stagingResourceManagerConfig(t *testing.T, dir, prefix, topic string, slot event.ReplicaSlot, uid, secret string) Config {
	t.Helper()
	address := func() string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		return listener.Addr().String()
	}
	secretFile := filepath.Join(t.TempDir(), "identity-secret")
	if err := os.WriteFile(secretFile, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "certs", "cert.pem")
	return Config{
		HTTP: HTTPConfig{Address: address()}, GRPC: grpcserver.Config{Address: address()},
		HealthHTTP: HealthHTTPConfig{Address: "127.0.0.1:0"},
		YDBDSN:     "grpcs://localhost:2135/local", YDBTablePrefix: prefix,
		PilotTLSCertFile: cert, PilotTLSKeyFile: filepath.Join(dir, "certs", "key.pem"), IdentityClientSecretFile: secretFile,
		OrganizationEvents: resourcemanager.OrganizationEventConfig{Topic: topic, Namespace: slot.Namespace,
			PodName: slot.PodName, StatefulSetUID: slot.StatefulSetUID, PodUID: uid, TokenFile: filepath.Join(dir, "ydb-token"), CAFile: cert},
	}
}

func startStagingResourceManager(t *testing.T, ctx context.Context, cfg Config) (func(), *tls.Config) {
	t.Helper()
	dir := filepath.Dir(cfg.OrganizationEvents.TokenFile)
	cmd := exec.Command(filepath.Join(dir, "resource-manager"))
	cmd.Env = []string{
		"M8_HTTP_ADDR=" + cfg.HTTP.Address,
		"M8_GRPC_ADDR=" + cfg.GRPC.Address,
		"M8_HEALTH_HTTP_ADDR=" + cfg.HealthHTTP.Address,
		"M8_RM_YDB_DSN=" + cfg.YDBDSN,
		"M8_RM_YDB_TABLE_PREFIX=" + cfg.YDBTablePrefix,
		"M8_RM_YDB_CA_FILE=" + cfg.OrganizationEvents.CAFile,
		"M8_RM_ORGANIZATION_PILOT_TOPIC=" + cfg.OrganizationEvents.Topic,
		"YDB_TOKEN_FILE=" + cfg.OrganizationEvents.TokenFile,
		"POD_NAMESPACE=" + cfg.OrganizationEvents.Namespace,
		"STATEFULSET_UID=" + cfg.OrganizationEvents.StatefulSetUID,
		"POD_NAME=" + cfg.OrganizationEvents.PodName,
		"POD_UID=" + cfg.OrganizationEvents.PodUID,
		"M8_RM_IDENTITY_INTROSPECTION_URL=" + cfg.OrganizationAuthorization.IntrospectionURL,
		"M8_RM_IDENTITY_ISSUER=" + cfg.OrganizationAuthorization.Issuer,
		"M8_RM_IDENTITY_AUDIENCE=" + cfg.OrganizationAuthorization.Audience,
		"M8_RM_IDENTITY_CLIENT_ID=" + cfg.OrganizationAuthorization.ClientID,
		"M8_RM_IDENTITY_CLIENT_SECRET_FILE=" + cfg.IdentityClientSecretFile,
		"M8_RM_ACCESS_URL=" + cfg.OrganizationAuthorization.AccessURL,
		"M8_RM_ACCESS_AUDIENCE=" + cfg.OrganizationAuthorization.AccessAudience,
		"M8_RM_ORGANIZATION_CREATE_ACTION=" + cfg.OrganizationAuthorization.Action,
		"M8_RM_AUTH_CA_FILE=" + cfg.OrganizationAuthorization.CAFile,
		"M8_RM_PILOT_TLS_CERT_FILE=" + cfg.PilotTLSCertFile,
		"M8_RM_PILOT_TLS_KEY_FILE=" + cfg.PilotTLSKeyFile,
	}
	logFile, err := os.CreateTemp(t.TempDir(), "resource-manager.log")
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Resource Manager shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("Resource Manager did not shut down")
		}
	}
	t.Cleanup(stop)
	pem, err := os.ReadFile(cfg.PilotTLSCertFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("invalid staging TLS certificate")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	grpcTLS := tlsConfig.Clone()
	grpcTLS.NextProtos = []string{"h2"}
	timer := time.NewTicker(100 * time.Millisecond)
	defer timer.Stop()
	for {
		network := &net.Dialer{Timeout: 250 * time.Millisecond}
		grpcConn, grpcErr := tls.DialWithDialer(network, "tcp", cfg.GRPC.Address, grpcTLS)
		httpConn, httpErr := tls.DialWithDialer(network, "tcp", cfg.HTTP.Address, tlsConfig)
		if grpcConn != nil {
			grpcConn.Close()
		}
		if httpConn != nil {
			httpConn.Close()
		}
		if grpcErr == nil && httpErr == nil {
			return stop, tlsConfig
		}
		select {
		case err := <-done:
			stopped = true
			data, _ := os.ReadFile(logFile.Name())
			t.Fatalf("Resource Manager exited during startup: %v: %s", err, data)
		case <-ready.Done():
			t.Fatalf("Resource Manager TLS listeners did not become ready: %v / %v", grpcErr, httpErr)
		case <-timer.C:
		}
	}
}

func stagingCreate(tenant, key string) *pb.CreateResourceRequest {
	return &pb.CreateResourceRequest{IdempotencyKey: key, Resource: &pb.ResourceRecord{
		Resource: &pb.ResourceRecord_Organization{Organization: &pb.Organization{
			TenantId: tenant, Metadata: &pb.ResourceMetadata{Name: "Staging organization"},
		}},
	}}
}

func verifyNetworkOrganization(t *testing.T, ctx context.Context, cfg Config, tenant, other, token, denied, second string, revoked *atomic.Bool, beforeCreate, staleTenant func() error, beforeReplay func(string) error, grantRead func(string, string) func() error, rotate func(), nextEvaluation *atomic.Pointer[stagingPDPGate]) string {
	t.Helper()
	stop, tlsConfig := startStagingResourceManager(t, ctx, cfg)
	conn, err := grpc.NewClient(cfg.GRPC.Address, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig.Clone())))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewResourceManagerServiceClient(conn)
	call := func(token string, req *pb.CreateResourceRequest) (*pb.ResourceRecord, error) {
		c, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		if token != "" {
			c = metadata.AppendToOutgoingContext(c, "authorization", "Bearer "+token)
		}
		return client.CreateResource(c, req)
	}
	req := stagingCreate(tenant, "staging")
	invalid := stagingCreate(tenant, "invalid")
	invalid.GetResource().GetOrganization().GetMetadata().Name = strings.Repeat("x", 257)
	if _, err := call(token, invalid); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid command over gRPC: %v", err)
	}
	if _, err := call("", req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing identity: %v", err)
	}
	if _, err := call(token, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing Tenant projection: %v", err)
	}
	if err := beforeCreate(); err != nil {
		t.Fatal(err)
	}
	if _, err := call(denied, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("missing graph grant: %v", err)
	}
	if _, err := call(token, stagingCreate(other, "cross-tenant")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-tenant create: %v", err)
	}
	if err := staleTenant(); err != nil {
		t.Fatal(err)
	}
	if _, err := call(token, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("stale Tenant projection: %v", err)
	}
	if err := beforeCreate(); err != nil {
		t.Fatal(err)
	}
	created, err := call(token, req)
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetOrganization().GetMetadata().GetId()
	if id == "" || created.GetOrganization().GetTenantId() != tenant {
		t.Fatalf("unexpected organization: %v", created)
	}

	if err := beforeReplay(id); err != nil {
		t.Fatal(err)
	}
	if _, err := call(token, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("replay without object visibility: %v", err)
	}
	grantRead(id, "staging-user")
	if result, err := call(second, req); result != nil || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("same-Tenant principal without read permission: %v, %v", result, err)
	}
	conflicting := stagingCreate(tenant, "staging")
	conflicting.GetResource().GetOrganization().GetMetadata().Name = "Different"
	if _, err := call(second, conflicting); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("conflict must not reveal receipt to unauthorized principal: %v", err)
	}
	if _, err := call(token, conflicting); status.Code(err) != codes.Aborted {
		t.Fatalf("authorized fingerprint conflict: %v", err)
	}
	revokeRead := grantRead(id, "staging-second")
	if result, err := call(second, req); err != nil || result.GetOrganization().GetMetadata().GetId() != id {
		t.Fatalf("same-Tenant principal with read permission: %v", err)
	}
	if err := revokeRead(); err != nil {
		t.Fatal(err)
	}
	if result, err := call(second, req); result != nil || status.Code(err) != codes.PermissionDenied {
		t.Fatalf("same-Tenant principal after read revocation: %v, %v", result, err)
	}
	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig.Clone()}, Timeout: 8 * time.Second}
	defer httpClient.CloseIdleConnections()
	httpCall := func(header string, command *pb.CreateResourceRequest) (*http.Response, error) {
		body, err := protojson.Marshal(command)
		if err != nil {
			return nil, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+cfg.HTTP.Address+"/resource-manager/v1/resources", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(header, "Bearer "+token)
		request.Header.Set("X-Tenant-ID", other)
		return httpClient.Do(request)
	}
	malformed, err := httpCall("Authorization", invalid)
	if err != nil {
		t.Fatal(err)
	}
	malformed.Body.Close()
	if malformed.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid command over HTTPS: HTTP %d", malformed.StatusCode)
	}
	spoofed, err := httpCall("Grpc-Metadata-Authorization", req)
	if err != nil {
		t.Fatal(err)
	}
	spoofed.Body.Close()
	if spoofed.StatusCode != http.StatusUnauthorized {
		t.Fatalf("gateway metadata spoof: HTTP %d", spoofed.StatusCode)
	}
	replay, err := httpCall("Authorization", req)
	if err != nil {
		t.Fatal(err)
	}
	replayBody, err := io.ReadAll(replay.Body)
	replay.Body.Close()
	var replayed pb.ResourceRecord
	if err != nil || replay.StatusCode != http.StatusOK || protojson.Unmarshal(replayBody, &replayed) != nil || replayed.GetOrganization().GetMetadata().GetId() != id {
		t.Fatalf("HTTPS receipt replay: HTTP %d, %v", replay.StatusCode, err)
	}
	revoked.Store(true)
	if _, err := call(token, req); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked identity replay: %v", err)
	}
	revoked.Store(false)
	verifyStagingDrain(t, ctx, cfg, id, stop, func() (*pb.ResourceRecord, error) {
		return call(token, req)
	}, nextEvaluation)
	rotate()
	stopOld, rotatedTLS := startStagingResourceManager(t, ctx, cfg)
	defer stopOld()
	oldTransport, err := grpc.NewClient(cfg.GRPC.Address, grpc.WithTransportCredentials(credentials.NewTLS(rotatedTLS)))
	if err != nil {
		t.Fatal(err)
	}
	defer oldTransport.Close()
	oldCaller := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	if _, err := pb.NewResourceManagerServiceClient(oldTransport).CreateResource(oldCaller, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("retired introspection client secret: %v", err)
	}
	t.Log("TLS gRPC create, HTTPS replay, graceful drain of active authorization, token denials and tenant isolation verified")
	return id
}

func verifyStagingDrain(t *testing.T, ctx context.Context, cfg Config, id string, stop func(), call func() (*pb.ResourceRecord, error), nextEvaluation *atomic.Pointer[stagingPDPGate]) {
	t.Helper()
	gate := &stagingPDPGate{entered: make(chan struct{}), release: make(chan struct{})}
	nextEvaluation.Store(gate)
	result := make(chan error, 1)
	go func() {
		item, err := call()
		if err == nil && item.GetOrganization().GetMetadata().GetId() != id {
			err = errors.New("drained command returned a different Organization")
		}
		result <- err
	}()
	select {
	case <-gate.entered:
	case err := <-result:
		t.Fatalf("command completed before reaching the drain gate: %v", err)
	case <-time.After(time.Second):
		close(gate.release)
		t.Fatal("command did not reach AuthZEN")
	}
	stopped := make(chan struct{})
	go func() {
		stop()
		close(stopped)
	}()
	probe := &http.Client{Timeout: 100 * time.Millisecond}
	wait, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	unready := false
	for wait.Err() == nil {
		req, err := http.NewRequestWithContext(wait, http.MethodGet, "http://"+cfg.HealthHTTP.Address+"/readyz", nil)
		if err != nil {
			break
		}
		response, err := probe.Do(req)
		if response != nil {
			response.Body.Close()
		}
		if err != nil || response.StatusCode != http.StatusOK {
			unready = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(gate.release)
	err := <-result
	<-stopped
	if !unready || err != nil {
		t.Fatalf("active command did not drain after readiness loss: unready=%v, command=%v", unready, err)
	}
}

func verifyStagingPublication(t *testing.T, ctx context.Context, cfg Config, driver *sdk.Driver, db *sql.DB, tenant, id string) {
	t.Helper()
	checks := []struct {
		table, where string
		want         int
	}{
		{"resource_records", " WHERE kind='organization'", 1},
		{"org_structure_heads", " WHERE active_revision=1 AND active_snapshot_id != ''", 1},
		{"resource_create_requests", " WHERE resource_kind='organization'", 1},
		{"outbox", " WHERE aggregate_type='organization'", 0},
	}
	for _, check := range checks {
		statement := "SELECT COUNT(*) FROM `" + cfg.YDBTablePrefix + "/m8-resource-manager/" + check.table + "`" + check.where + ";"
		var count int
		if err := db.QueryRowContext(ctx, statement).Scan(&count); err != nil || count != check.want {
			t.Fatalf("%s: count=%d want=%d: %v", check.table, count, check.want, err)
		}
	}
	topic, err := driver.Topic().Describe(ctx, cfg.OrganizationEvents.Topic, topicoptions.IncludePartitionStats())
	if err != nil || len(topic.Partitions) != 1 || topic.Partitions[0].PartitionStats.PartitionsOffset.End != 1 {
		t.Fatalf("unexpected staging topic: %v", err)
	}
	reader, err := driver.Topic().StartReader("staging", topicoptions.ReadTopic(cfg.OrganizationEvents.Topic))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close(ctx)
	message, err := reader.ReadMessage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := io.ReadAll(message)
	if err != nil {
		t.Fatal(err)
	}
	envelope := new(eventpb.Event)
	body := new(pb.ResourceChangedEvent)
	if err := proto.Unmarshal(payload, envelope); err != nil {
		t.Fatal(err)
	}
	if err := envelope.GetPayload().UnmarshalTo(body); err != nil {
		t.Fatal(err)
	}
	if envelope.GetAggregateId() != id || envelope.GetTenantId() != tenant || body.GetMetadata().GetActorPrincipalId() != "staging-user" || body.GetChange() != pb.ResourceChangeKind_RESOURCE_CHANGE_KIND_CREATED {
		t.Fatal("unexpected staging event data")
	}
	t.Log("one Organization, structure head, command receipt and typed event verified after restart and revocation")
}

func verifyRevokedOrganizationGrant(t *testing.T, ctx context.Context, cfg Config, token, tenant, id string, revoke func(func() error) error) {
	t.Helper()
	stop, tlsConfig := startStagingResourceManager(t, ctx, cfg)
	defer stop()
	conn, err := grpc.NewClient(cfg.GRPC.Address, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewResourceManagerServiceClient(conn)
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	if item, err := client.CreateResource(ctx, stagingCreate(tenant, "staging")); err != nil || item.GetOrganization().GetMetadata().GetId() != id {
		t.Fatalf("authorized receipt replay after process restart: %v", err)
	}
	if err := revoke(func() error {
		_, err := client.CreateResource(ctx, stagingCreate(tenant, "staging"))
		if status.Code(err) != codes.Unavailable {
			return fmt.Errorf("pending Access policy was not masked as unavailable: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = client.CreateResource(ctx, stagingCreate(tenant, "staging"))
	if status.Code(err) != codes.PermissionDenied || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("revoked Access grant replay after Resource Manager restart: %v", err)
	}
	t.Log("Resource Manager restarted with the rotated introspection secret and denied replay after policy revocation")
}
