package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"acs/internal/operators"
	"acs/internal/parameters"
	"acs/internal/tenancy"
)

// TestIntegration_TemplatePolicySecretsMasked: a config template or policy
// that sets a secret parameter (a Wi-Fi passphrase, an admin password)
// keeps the real value for applying, but no response returns it — not
// to readonly, not to the author. Sending the mask back is refused rather
// than stored as the device's new secret.
func TestIntegration_TemplatePolicySecretsMasked(t *testing.T) {
	e := newTestEnv(t)
	e.operator("root", "superadmin")
	cust := e.customer("ISP A")
	e.operator("ro", operators.RoleReadOnly, tenancy.Scope{Type: tenancy.ScopeCustomer, ID: cust})
	const pass = "s3cret-wifi-pass-1234"
	const adminPw = "admin-pw-5678"
	passPath := "Device.WiFi.AccessPoint.1.Security.KeyPassphrase"
	ssidPath := "Device.WiFi.SSID.1.SSID"

	r := e.call("root", "POST", "/api/v1/config-templates", map[string]any{"name": "wifi", "customer_id": cust, "parameters": []map[string]string{
		{"name": ssidPath, "value": "HomeNet", "type": "string"},
		{"name": passPath, "value": pass, "type": "string"},
	}})
	if r.code != http.StatusCreated || strings.Contains(r.body, pass) || !strings.Contains(r.body, "HomeNet") {
		t.Fatalf("create template = %d %s", r.code, r.body)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(r.body), &created)

	r = e.call("root", "POST", "/api/v1/policies", map[string]any{"name": "admin-pw", "parameter_name": "Device.Users.User.1.X_ALU_AdminPassword", "desired_value": adminPw, "customer_id": cust})
	if r.code != http.StatusCreated || strings.Contains(r.body, adminPw) {
		t.Fatalf("create policy = %d %s", r.code, r.body)
	}

	for _, who := range []string{"ro", "root"} {
		r := e.call(who, "GET", "/api/v1/config-templates", nil)
		if r.code != 200 || strings.Contains(r.body, pass) || !strings.Contains(r.body, parameters.SecretRedacted) || !strings.Contains(r.body, "HomeNet") {
			t.Errorf("%s lists templates: %d %s", who, r.code, r.body)
		}
		r = e.call(who, "GET", "/api/v1/policies", nil)
		if r.code != 200 || strings.Contains(r.body, adminPw) || !strings.Contains(r.body, parameters.SecretRedacted) {
			t.Errorf("%s lists policies: %d %s", who, r.code, r.body)
		}
	}

	// Stored intact: applying still writes the real value.
	tpl, err := e.h.templates.ByID(e.ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range tpl.Parameters {
		if p.Name == passPath && p.Value != pass {
			t.Fatalf("stored template passphrase = %q, want the real value", p.Value)
		}
	}

	// A console round-trip (copy a template, re-save it) sends the mask.
	r = e.call("root", "POST", "/api/v1/config-templates", map[string]any{"name": "wifi-copy", "parameters": []map[string]string{
		{"name": passPath, "value": parameters.SecretRedacted, "type": "string"},
	}})
	if r.code != http.StatusBadRequest {
		t.Errorf("template with the mask as a secret = %d %s, want 400", r.code, r.body)
	}
	r = e.call("root", "POST", "/api/v1/policies", map[string]any{"name": "pw-copy", "parameter_name": "Device.Users.User.1.Password", "desired_value": parameters.SecretRedacted})
	if r.code != http.StatusBadRequest {
		t.Errorf("policy with the mask as a secret = %d %s, want 400", r.code, r.body)
	}
}
