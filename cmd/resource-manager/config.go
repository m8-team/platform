package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	grpcserver "github.com/m8-team/platform/internal/platform/server/grpc"
	"github.com/m8-team/platform/internal/resourcemanager"
	"github.com/m8-team/platform/internal/resourcemanager/adapter/orgaccess"
	"github.com/m8-team/platform/internal/resourcemanager/app/ports"
)

const (
	envDebug                = "M8_DEBUG"
	envHTTPAddress          = "M8_HTTP_ADDR"
	envHealthHTTPAddress    = "M8_HEALTH_HTTP_ADDR"
	envGRPCAddress          = "M8_GRPC_ADDR"
	envAllowUnauthenticated = "M8_RM_ALLOW_UNAUTHENTICATED"
	envSoftDeleteRetention  = "M8_RM_SOFT_DELETE_RETENTION"
	envPageTokenKey         = "M8_RM_PAGE_TOKEN_KEY"
	envYDBDSN               = "M8_RM_YDB_DSN"
	envYDBPrefix            = "M8_RM_YDB_TABLE_PREFIX"
	envAccessRevision       = "M8_RM_ACCESS_MODEL_REVISION"
)

const (
	defaultHTTPAddress         = ":8080"
	defaultHealthHTTPAddress   = ":8081"
	defaultGRPCAddress         = ":9090"
	defaultSoftDeleteRetention = 30 * 24 * time.Hour
	minimumPageTokenKeyLength  = 32
)

var ErrInvalidConfigValue = errors.New("invalid config value")

type Config struct {
	Debug                     bool
	HTTP                      HTTPConfig
	HealthHTTP                HealthHTTPConfig
	GRPC                      grpcserver.Config
	AllowUnauthenticated      bool
	SoftDeleteRetention       time.Duration
	PageTokenKey              []byte
	YDBDSN                    string
	YDBTablePrefix            string
	AccessModelRevision       string
	OrganizationEvents        resourcemanager.OrganizationEventConfig
	OrganizationAuthorization orgaccess.OrganizationAuthorizationConfig
	IdentityClientSecretFile  string
	PilotTLSCertFile          string
	PilotTLSKeyFile           string
}

func LoadConfig() (Config, error) {
	return loadConfig(os.LookupEnv)
}

func loadConfig(lookup func(string) (string, bool)) (Config, error) {
	debug, err := boolEnv(lookup, envDebug, false)
	if err != nil {
		return Config{}, err
	}
	httpAddress := stringEnv(lookup, envHTTPAddress, defaultHTTPAddress)
	healthHTTPAddress := stringEnv(lookup, envHealthHTTPAddress, defaultHealthHTTPAddress)
	grpcAddress := stringEnv(lookup, envGRPCAddress, defaultGRPCAddress)
	allowUnauthenticated, err := boolEnv(lookup, envAllowUnauthenticated, false)
	if err != nil {
		return Config{}, err
	}
	softDeleteRetention, err := durationEnv(lookup, envSoftDeleteRetention, defaultSoftDeleteRetention)
	if err != nil {
		return Config{}, err
	}
	pageTokenKey := []byte(stringEnv(lookup, envPageTokenKey, ""))
	if len(pageTokenKey) > 0 && len(pageTokenKey) < minimumPageTokenKeyLength {
		return Config{}, fmt.Errorf(
			"%w: %s must contain at least %d bytes",
			ErrInvalidConfigValue,
			envPageTokenKey,
			minimumPageTokenKeyLength,
		)
	}

	return Config{
		Debug:                debug,
		HTTP:                 HTTPConfig{Address: httpAddress},
		AllowUnauthenticated: allowUnauthenticated,
		SoftDeleteRetention:  softDeleteRetention,
		PageTokenKey:         pageTokenKey,
		YDBDSN:               stringEnv(lookup, envYDBDSN, ""),
		YDBTablePrefix:       stringEnv(lookup, envYDBPrefix, "/local/m8"),
		AccessModelRevision:  stringEnv(lookup, envAccessRevision, ""),
		OrganizationEvents: resourcemanager.OrganizationEventConfig{
			Topic:          stringEnv(lookup, "M8_RM_ORGANIZATION_PILOT_TOPIC", ""),
			CAFile:         stringEnv(lookup, "M8_RM_YDB_CA_FILE", ""),
			Namespace:      stringEnv(lookup, "POD_NAMESPACE", ""),
			StatefulSetUID: stringEnv(lookup, "STATEFULSET_UID", ""),
			PodName:        stringEnv(lookup, "POD_NAME", ""),
			PodUID:         stringEnv(lookup, "POD_UID", ""),
			TokenFile:      stringEnv(lookup, "YDB_TOKEN_FILE", ""),
		},
		OrganizationAuthorization: orgaccess.OrganizationAuthorizationConfig{
			IntrospectionURL: stringEnv(lookup, "M8_RM_IDENTITY_INTROSPECTION_URL", ""),
			Issuer:           stringEnv(lookup, "M8_RM_IDENTITY_ISSUER", ""),
			Audience:         stringEnv(lookup, "M8_RM_IDENTITY_AUDIENCE", ""),
			ClientID:         stringEnv(lookup, "M8_RM_IDENTITY_CLIENT_ID", ""),
			AccessURL:        stringEnv(lookup, "M8_RM_ACCESS_URL", ""),
			Action:           stringEnv(lookup, "M8_RM_ORGANIZATION_CREATE_ACTION", ports.OrganizationCreateAction),
			AccessAudience:   stringEnv(lookup, "M8_RM_ACCESS_AUDIENCE", ""),
			CAFile:           stringEnv(lookup, "M8_RM_AUTH_CA_FILE", ""),
		},
		IdentityClientSecretFile: stringEnv(lookup, "M8_RM_IDENTITY_CLIENT_SECRET_FILE", ""),
		PilotTLSCertFile:         stringEnv(lookup, "M8_RM_PILOT_TLS_CERT_FILE", ""),
		PilotTLSKeyFile:          stringEnv(lookup, "M8_RM_PILOT_TLS_KEY_FILE", ""),
		HealthHTTP: HealthHTTPConfig{
			Address: healthHTTPAddress,
		},
		GRPC: grpcserver.Config{Address: grpcAddress},
	}, nil
}

func stringEnv(lookup func(string) (string, bool), name string, defaultValue string) string {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return defaultValue
	}

	return strings.TrimSpace(value)
}

func boolEnv(lookup func(string) (string, bool), name string, defaultValue bool) (bool, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return defaultValue, nil
	}

	parsed, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return false, fmt.Errorf("%w: %s=%q must be a boolean", ErrInvalidConfigValue, name, value)
	}

	return parsed, nil
}

func durationEnv(
	lookup func(string) (string, bool),
	name string,
	defaultValue time.Duration,
) (time.Duration, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return defaultValue, nil
	}

	parsed, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%w: %s=%q must be a positive duration", ErrInvalidConfigValue, name, value)
	}
	return parsed, nil
}
