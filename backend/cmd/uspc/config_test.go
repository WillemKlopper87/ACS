package main

import (
	"log/slog"
	"testing"
)

// mapGetenv builds a getenv func backed by m, so loadConfig can be
// tested without touching the process environment.
func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestControllerIDFailsClosed(t *testing.T) {
	cases := map[string]string{
		"empty":       "",
		"tooShort":    "1234567", // 7 bytes
		"placeholder": "change-me",
		"hasSpace":    "has space",
	}
	for name, id := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := loadConfig(mapGetenv(map[string]string{
				"ACS_USP_CONTROLLER_ID":   id,
				"ACS_USP_ALLOW_PLAINTEXT": "true",
				"ACS_USP_POSTGRES_DSN":    "postgres://localhost/acs_test",
			}), slog.Default())
			if err == nil {
				t.Fatalf("loadConfig() with ACS_USP_CONTROLLER_ID=%q = nil error, want error", id)
			}
		})
	}
}

func TestTLSPairRequired(t *testing.T) {
	_, err := loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID": "ci-controller",
		"ACS_USP_TLS_CERT":      "/tmp/cert.pem",
		"ACS_USP_POSTGRES_DSN":  "postgres://localhost/acs_test",
		// ACS_USP_TLS_KEY deliberately unset
	}), slog.Default())
	if err == nil {
		t.Fatal("loadConfig() with a TLS cert but no key = nil error, want error")
	}

	_, err = loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID": "ci-controller",
		"ACS_USP_TLS_KEY":       "/tmp/key.pem",
		"ACS_USP_POSTGRES_DSN":  "postgres://localhost/acs_test",
		// ACS_USP_TLS_CERT deliberately unset
	}), slog.Default())
	if err == nil {
		t.Fatal("loadConfig() with a TLS key but no cert = nil error, want error")
	}

	_, err = loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID":  "ci-controller",
		"ACS_USP_CLIENT_CA_CERT": "/tmp/client-ca.pem",
		"ACS_USP_POSTGRES_DSN":   "postgres://localhost/acs_test",
	}), slog.Default())
	if err == nil {
		t.Fatal("loadConfig() with a client CA but no server TLS keypair = nil error, want error")
	}
}

func TestPlaintextRequiresOptIn(t *testing.T) {
	_, err := loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID": "ci-controller",
		"ACS_USP_POSTGRES_DSN":  "postgres://localhost/acs_test",
	}), slog.Default())
	if err == nil {
		t.Fatal("loadConfig() with no TLS and no plaintext opt-in = nil error, want error")
	}

	cfg, err := loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID":   "ci-controller",
		"ACS_USP_ALLOW_PLAINTEXT": "true",
		"ACS_USP_POSTGRES_DSN":    "postgres://localhost/acs_test",
		"ACS_USP_WS_ADDR":         "127.0.0.1:9877",
		"ACS_USP_MQTT_ADDR":       "127.0.0.1:1883",
	}), slog.Default())
	if err != nil {
		t.Fatalf("loadConfig() with ACS_USP_ALLOW_PLAINTEXT=true = %v, want nil error", err)
	}
	if !cfg.AllowPlaintext {
		t.Error("cfg.AllowPlaintext = false, want true")
	}
	if cfg.DeploymentProfile != deploymentProfileLab {
		t.Errorf("DeploymentProfile = %q, want %q", cfg.DeploymentProfile, deploymentProfileLab)
	}
}

// validUspcConfigEnv returns a fresh map with every required
// loadConfig value set to something valid, so each AllowedCIDRs test
// below fails (or not) on the CIDR rule alone.
func validUspcConfigEnv() map[string]string {
	return map[string]string{
		"ACS_USP_CONTROLLER_ID":   "ci-controller",
		"ACS_USP_ALLOW_PLAINTEXT": "true",
		"ACS_USP_POSTGRES_DSN":    "postgres://localhost/acs_test",
		"ACS_USP_WS_ADDR":         "127.0.0.1:9877",
		"ACS_USP_MQTT_ADDR":       "127.0.0.1:1883",
	}
}

func validProductionUspcConfigEnv() map[string]string {
	return map[string]string{
		"ACS_DEPLOYMENT_PROFILE": "production",
		"ACS_METRICS_TOKEN":      "a-scrape-token-of-thirty-two-chars-0123",
		"ACS_USP_CONTROLLER_ID":  "ci-controller",
		"ACS_USP_TLS_CERT":       "/tmp/cert.pem",
		"ACS_USP_TLS_KEY":        "/tmp/key.pem",
		"ACS_USP_CLIENT_CA_CERT": "/tmp/client-ca.pem",
		"ACS_USP_POSTGRES_DSN":   "postgres://localhost/acs_test",
		"ACS_USP_ALLOWED_CIDRS":  "10.0.0.0/8",
	}
}

func TestLoadConfigParsesAllowedCIDRs(t *testing.T) {
	env := validUspcConfigEnv()
	env["ACS_USP_ALLOWED_CIDRS"] = "10.0.0.0/8,192.168.1.0/24"
	cfg, err := loadConfig(mapGetenv(env), slog.Default())
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.AllowedCIDRs) != 2 {
		t.Fatalf("AllowedCIDRs = %v, want 2 entries", cfg.AllowedCIDRs)
	}
}

func TestLoadConfigAllowedCIDRsEmptyIsPermissive(t *testing.T) {
	env := validUspcConfigEnv()
	cfg, err := loadConfig(mapGetenv(env), slog.Default())
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(cfg.AllowedCIDRs) != 0 {
		t.Errorf("AllowedCIDRs = %v, want empty when unset", cfg.AllowedCIDRs)
	}
}

func TestLoadConfigRejectsInvalidCIDR(t *testing.T) {
	env := validUspcConfigEnv()
	env["ACS_USP_ALLOWED_CIDRS"] = "not-a-cidr"
	if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
		t.Error("loadConfig with an invalid CIDR succeeded, want an error")
	}
}

func TestProductionProfileRequiresTLSAndRestrictiveCIDRs(t *testing.T) {
	cfg, err := loadConfig(mapGetenv(validProductionUspcConfigEnv()), slog.Default())
	if err != nil {
		t.Fatalf("valid production config: %v", err)
	}
	if cfg.DeploymentProfile != deploymentProfileProduction {
		t.Errorf("DeploymentProfile = %q, want production", cfg.DeploymentProfile)
	}
	if cfg.AllowPlaintext {
		t.Error("production config unexpectedly allows plaintext")
	}
	if cfg.TLSClientCA == "" {
		t.Error("production config lost the configured client CA")
	}

	t.Run("plaintext forbidden", func(t *testing.T) {
		env := validProductionUspcConfigEnv()
		delete(env, "ACS_USP_TLS_CERT")
		delete(env, "ACS_USP_TLS_KEY")
		env["ACS_USP_ALLOW_PLAINTEXT"] = "true"
		if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
			t.Fatal("production plaintext config succeeded, want error")
		}
	})

	t.Run("client ca required", func(t *testing.T) {
		env := validProductionUspcConfigEnv()
		delete(env, "ACS_USP_CLIENT_CA_CERT")
		if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
			t.Fatal("production config without client CA succeeded, want error")
		}
	})

	t.Run("cidr required", func(t *testing.T) {
		env := validProductionUspcConfigEnv()
		delete(env, "ACS_USP_ALLOWED_CIDRS")
		if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
			t.Fatal("production config without CIDR allowlist succeeded, want error")
		}
	})

	t.Run("universal ipv4 rejected", func(t *testing.T) {
		env := validProductionUspcConfigEnv()
		env["ACS_USP_ALLOWED_CIDRS"] = "0.0.0.0/0"
		if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
			t.Fatal("production config with 0.0.0.0/0 succeeded, want error")
		}
	})

	t.Run("universal ipv6 rejected", func(t *testing.T) {
		env := validProductionUspcConfigEnv()
		env["ACS_USP_ALLOWED_CIDRS"] = "::/0"
		if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
			t.Fatal("production config with ::/0 succeeded, want error")
		}
	})
}

func TestLoadConfigRejectsUnknownDeploymentProfile(t *testing.T) {
	env := validUspcConfigEnv()
	env["ACS_DEPLOYMENT_PROFILE"] = "prod-ish"
	if _, err := loadConfig(mapGetenv(env), slog.Default()); err == nil {
		t.Fatal("unknown deployment profile succeeded, want error")
	}
}

func TestPostgresDSNRequired(t *testing.T) {
	_, err := loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID":   "ci-controller",
		"ACS_USP_ALLOW_PLAINTEXT": "true",
	}), slog.Default())
	if err == nil {
		t.Fatal("loadConfig() with no ACS_USP_POSTGRES_DSN = nil error, want error")
	}

	cfg, err := loadConfig(mapGetenv(map[string]string{
		"ACS_USP_CONTROLLER_ID":   "ci-controller",
		"ACS_USP_ALLOW_PLAINTEXT": "true",
		"ACS_USP_POSTGRES_DSN":    "postgres://localhost/acs_test",
		"ACS_USP_WS_ADDR":         "127.0.0.1:9877",
		"ACS_USP_MQTT_ADDR":       "127.0.0.1:1883",
	}), slog.Default())
	if err != nil {
		t.Fatalf("loadConfig() with ACS_USP_POSTGRES_DSN set = %v, want nil error", err)
	}
	if cfg.PostgresDSN != "postgres://localhost/acs_test" {
		t.Errorf("cfg.PostgresDSN = %q, want the configured DSN", cfg.PostgresDSN)
	}
}

// Plaintext USP has no client identity at all, so a lab listener reachable
// from any network lets anyone register as a pre-registered device or forge
// its replies (security review, batch 1, finding 1). Plaintext is allowed
// only on loopback, or behind a non-universal ACS_USP_ALLOWED_CIDRS.
func TestPlaintextOnPublicAddressRequiresAllowedCIDRs(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr bool
	}{
		{"default addresses, no CIDRs", map[string]string{}, true},
		{"wildcard MQTT only", map[string]string{"ACS_USP_WS_ADDR": "127.0.0.1:9877", "ACS_USP_MQTT_ADDR": "0.0.0.0:1883"}, true},
		{"universal CIDR", map[string]string{"ACS_USP_ALLOWED_CIDRS": "0.0.0.0/0"}, true},
		{"loopback only", map[string]string{"ACS_USP_WS_ADDR": "127.0.0.1:9877", "ACS_USP_MQTT_ADDR": "localhost:1883"}, false},
		{"IPv6 loopback", map[string]string{"ACS_USP_WS_ADDR": "[::1]:9877", "ACS_USP_MQTT_ADDR": "[::1]:1883"}, false},
		{"public with CIDRs", map[string]string{"ACS_USP_ALLOWED_CIDRS": "198.51.100.0/24"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"ACS_USP_CONTROLLER_ID":   "ci-controller",
				"ACS_USP_ALLOW_PLAINTEXT": "true",
				"ACS_USP_POSTGRES_DSN":    "postgres://localhost/acs_test",
			}
			for k, v := range tc.env {
				env[k] = v
			}
			_, err := loadConfig(mapGetenv(env), slog.Default())
			if (err != nil) != tc.wantErr {
				t.Fatalf("loadConfig err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
