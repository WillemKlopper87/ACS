package main

import (
	"acs/internal/config"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strings"

	"acs/internal/netguard"
	"acs/internal/usp"
)

// controllerIDPattern is the shape ACS_USP_CONTROLLER_ID must take: safe
// to embed in a topic name (MQTT) and a URL query parameter (WebSocket
// eid) without further escaping.
var controllerIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// minControllerIDBytes keeps a careless one-character id ("c") from
// becoming this controller's permanent identity: an agent's controller
// table stores the resulting endpoint id verbatim (see main.go's
// package doc), so this is enforced at startup rather than left to a
// convention nobody checks.
const minControllerIDBytes = 8

const (
	deploymentProfileLab        = "lab"
	deploymentProfileProduction = "production"
)

// placeholderControllerIDs are rejected outright regardless of shape or
// length -- the strings an operator types when they mean to come back
// and set a real value later, and then don't. Comparison is
// case-insensitive with '-', '_', and '.' stripped, mirroring
// internal/config's placeholder check.
var placeholderControllerIDs = map[string]bool{
	"changeme": true, "changethis": true, "changeit": true,
	"test": true, "testing": true, "dev": true, "development": true,
	"default": true, "example": true, "sample": true, "placeholder": true,
	"controller": true, "myacs": true, "acs": true, "uspc": true,
}

// serviceConfig is cmd/uspc's parsed, validated startup configuration.
// Named serviceConfig, not config, because internal/config is imported
// by name into main.go's scope.
type serviceConfig struct {
	// DeploymentProfile is either "lab" or "production". Lab retains
	// explicit compatibility escape hatches for hardware investigation;
	// production fails closed on plaintext USP and a missing network
	// allowlist.
	DeploymentProfile string

	// ControllerID is this controller's own USP endpoint id
	// (self::<ACS_USP_CONTROLLER_ID>), stamped as From on every record
	// this process sends and checked as To on every record it accepts.
	ControllerID usp.EndpointID

	WSAddr string
	WSPath string

	MQTTAddr            string
	MQTTControllerTopic string

	// TLSCert and TLSKey are either both empty (plaintext, requires
	// AllowPlaintext in lab) or both set (both transports serve TLS).
	TLSCert        string
	TLSKey         string
	AllowPlaintext bool
	// TLSClientCA is the PEM CA bundle used to verify agent client
	// certificates. Production requires it because mTLS is the
	// cryptographic transport principal for both MQTT and WebSocket.
	TLSClientCA string

	HTTPAddr string

	// PostgresDSN is this controller's connection string for the
	// identity reconciler and durable USP transport-principal authority.
	PostgresDSN string

	// AllowedCIDRs is the network-level half of the USP agent allowlist.
	// Lab keeps the historical empty-is-permissive behaviour; production
	// requires at least one non-universal network. It is defence in depth,
	// not an identity signal.
	AllowedCIDRs []*net.IPNet
}

// loadConfig reads and validates cmd/uspc's configuration via getenv,
// rather than the process environment directly, so it is testable
// without os.Setenv. Every production security requirement fails closed.
func loadConfig(getenv func(string) string, log *slog.Logger) (serviceConfig, error) {
	var problems []string

	profile := strings.ToLower(strings.TrimSpace(getenv("ACS_DEPLOYMENT_PROFILE")))
	if profile == "" {
		profile = deploymentProfileLab
	}
	if profile != deploymentProfileLab && profile != deploymentProfileProduction {
		problems = append(problems, fmt.Sprintf("ACS_DEPLOYMENT_PROFILE must be %q or %q", deploymentProfileLab, deploymentProfileProduction))
	}

	rawID := getenv("ACS_USP_CONTROLLER_ID")
	if err := validateControllerID(rawID); err != nil {
		problems = append(problems, err.Error())
	}

	tlsCert := getenv("ACS_USP_TLS_CERT")
	tlsKey := getenv("ACS_USP_TLS_KEY")
	clientCA := getenv("ACS_USP_CLIENT_CA_CERT")
	if (tlsCert == "") != (tlsKey == "") {
		problems = append(problems, "ACS_USP_TLS_CERT and ACS_USP_TLS_KEY must both be set or both be empty")
	}
	if clientCA != "" && (tlsCert == "" || tlsKey == "") {
		problems = append(problems, "ACS_USP_CLIENT_CA_CERT requires ACS_USP_TLS_CERT and ACS_USP_TLS_KEY")
	}

	allowPlaintext := getenv("ACS_USP_ALLOW_PLAINTEXT") == "true"
	if tlsCert == "" && tlsKey == "" && !allowPlaintext {
		problems = append(problems, "no TLS certificate is configured (ACS_USP_TLS_CERT/ACS_USP_TLS_KEY) and ACS_USP_ALLOW_PLAINTEXT is not \"true\" -- refusing to serve USP in plaintext")
	}
	if profile == deploymentProfileProduction && allowPlaintext {
		problems = append(problems, "ACS_USP_ALLOW_PLAINTEXT=true is forbidden when ACS_DEPLOYMENT_PROFILE=production")
	}
	if profile == deploymentProfileProduction && (tlsCert == "" || tlsKey == "") {
		problems = append(problems, "ACS_DEPLOYMENT_PROFILE=production requires ACS_USP_TLS_CERT and ACS_USP_TLS_KEY")
	}
	if profile == deploymentProfileProduction && clientCA == "" {
		problems = append(problems, "ACS_DEPLOYMENT_PROFILE=production requires ACS_USP_CLIENT_CA_CERT for mTLS agent authentication")
	}

	if profile == deploymentProfileProduction {
		if p := config.MetricsTokenProblem(getenv); p != "" {
			problems = append(problems, p)
		}
	}

	postgresDSN := getenv("ACS_USP_POSTGRES_DSN")
	if postgresDSN == "" {
		problems = append(problems, "ACS_USP_POSTGRES_DSN is required")
	}

	allowedCIDRs, err := netguard.ParseCIDRList(getenv("ACS_USP_ALLOWED_CIDRS"))
	if err != nil {
		problems = append(problems, fmt.Sprintf("ACS_USP_ALLOWED_CIDRS: %v", err))
	}
	if profile == deploymentProfileProduction && len(allowedCIDRs) == 0 {
		problems = append(problems, "ACS_DEPLOYMENT_PROFILE=production requires ACS_USP_ALLOWED_CIDRS")
	}
	if profile == deploymentProfileProduction {
		for _, network := range allowedCIDRs {
			if isUniversalCIDR(network) {
				problems = append(problems, fmt.Sprintf("ACS_USP_ALLOWED_CIDRS contains universal network %q in production", network.String()))
			}
		}
	}

	// Plaintext USP carries no client identity: anyone who can reach the
	// listener can claim a pre-registered agent's EndpointID. Outside
	// loopback it therefore needs a real network allowlist.
	if allowPlaintext && !hasRestrictiveCIDR(allowedCIDRs) {
		for _, key := range []string{"ACS_USP_WS_ADDR", "ACS_USP_MQTT_ADDR"} {
			addr := getenv(key)
			if addr == "" {
				addr = map[string]string{"ACS_USP_WS_ADDR": ":9877", "ACS_USP_MQTT_ADDR": ":1883"}[key]
			}
			if !isLoopbackListenAddr(addr) {
				problems = append(problems, fmt.Sprintf("%s=%q serves plaintext USP beyond loopback: set ACS_USP_ALLOWED_CIDRS to the agents' networks (not 0.0.0.0/0), or listen on 127.0.0.1", key, addr))
			}
		}
	}

	if len(problems) > 0 {
		return serviceConfig{}, fmt.Errorf("uspc: invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}

	if log == nil {
		log = slog.Default()
	}

	return serviceConfig{
		DeploymentProfile: profile,
		ControllerID:      usp.FormatEndpointID("self", rawID),

		WSAddr: envOrDefault(getenv, log, "ACS_USP_WS_ADDR", ":9877"),
		WSPath: envOrDefault(getenv, log, "ACS_USP_WS_PATH", "/usp"),

		MQTTAddr:            envOrDefault(getenv, log, "ACS_USP_MQTT_ADDR", ":1883"),
		MQTTControllerTopic: envOrDefault(getenv, log, "ACS_USP_MQTT_CONTROLLER_TOPIC", "/usp/controller"),

		TLSCert:        tlsCert,
		TLSKey:         tlsKey,
		TLSClientCA:    clientCA,
		AllowPlaintext: allowPlaintext,

		HTTPAddr: envOrDefault(getenv, log, "ACS_USP_HTTP_ADDR", ":8092"),

		PostgresDSN: postgresDSN,

		AllowedCIDRs: allowedCIDRs,
	}, nil
}

// hasRestrictiveCIDR reports whether the allowlist names at least one
// network and none of them is universal.
func hasRestrictiveCIDR(networks []*net.IPNet) bool {
	if len(networks) == 0 {
		return false
	}
	for _, n := range networks {
		if isUniversalCIDR(n) {
			return false
		}
	}
	return true
}

// isLoopbackListenAddr reports whether a listen address binds loopback only.
// An empty host (":1883") or a wildcard binds every interface.
func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isUniversalCIDR(network *net.IPNet) bool {
	if network == nil {
		return false
	}
	ones, bits := network.Mask.Size()
	return ones == 0 && (bits == 32 || bits == 128)
}

// validateControllerID enforces the ACS_USP_CONTROLLER_ID rules: present,
// long enough to not be a careless guess, safe to embed unescaped in a
// topic/query-parameter, and not a value that reads as a placeholder.
func validateControllerID(id string) error {
	if id == "" {
		return errors.New("ACS_USP_CONTROLLER_ID is required")
	}
	if len(id) < minControllerIDBytes {
		return fmt.Errorf("ACS_USP_CONTROLLER_ID is too short (%d bytes, need at least %d)", len(id), minControllerIDBytes)
	}
	if !controllerIDPattern.MatchString(id) {
		return fmt.Errorf("ACS_USP_CONTROLLER_ID %q does not match %s", id, controllerIDPattern.String())
	}
	if isPlaceholderControllerID(id) {
		return fmt.Errorf("ACS_USP_CONTROLLER_ID is set to a placeholder value (%q) -- choose a real, stable identifier", id)
	}
	return nil
}

func isPlaceholderControllerID(id string) bool {
	norm := strings.ToLower(id)
	norm = strings.NewReplacer("-", "", "_", "", ".", "").Replace(norm)
	return placeholderControllerIDs[norm]
}

// envOrDefault returns getenv(key), or fallback when that is empty --
// logging at debug level whenever the fallback is the value actually
// applied, so a summary of this service's effective configuration is
// available without having to cross-reference every env var against
// its default.
func envOrDefault(getenv func(string) string, log *slog.Logger, key, fallback string) string {
	if v := getenv(key); v != "" {
		return v
	}
	log.Debug("uspc: applying default", "key", key, "value", fallback)
	return fallback
}
