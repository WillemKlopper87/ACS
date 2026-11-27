package parameters

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMaskForDisplay(t *testing.T) {
	const imsi = "655010000000011"
	cases := []struct{ name, value, want string }{
		{"Device.WiFi.AccessPoint.1.Security.KeyPassphrase", "hunter2-wifi", SecretRedacted},
		{"Device.ManagementServer.ConnectionRequestPassword", "cr-pass", SecretRedacted},
		{"Device.WiFi.AccessPoint.1.Security.KeyPassphrase", "", ""},
		{"Device.DeviceInfo.SoftwareVersion", "1.2501", "1.2501"},
	}
	for _, c := range cases {
		if got := MaskForDisplay(c.name, c.value); got != c.want {
			t.Errorf("MaskForDisplay(%q) = %q, want %q", c.name, got, c.want)
		}
	}
	got := MaskForDisplay("Device.Cellular.Interface.1.USIM.IMSI", imsi)
	if got == imsi || strings.Contains(got, imsi) || got == "" {
		t.Fatalf("IMSI not masked: %q", got)
	}
}

func TestMaskResultDetail(t *testing.T) {
	const imsi = "655010000000011"
	raw := json.RawMessage(`{"msg_type":"GET_RESP","params":{"Device.Cellular.Interface.1.USIM.IMSI":"` + imsi + `","Device.WiFi.AccessPoint.1.Security.KeyPassphrase":"hunter2-wifi","Device.DeviceInfo.SoftwareVersion":"1.2501"}}`)
	out := string(MaskResultDetail(raw))
	if strings.Contains(out, imsi) || strings.Contains(out, "hunter2-wifi") {
		t.Fatalf("detail still carries a raw value: %s", out)
	}
	if !strings.Contains(out, `"1.2501"`) || !strings.Contains(out, `"msg_type":"GET_RESP"`) {
		t.Fatalf("non-sensitive content lost: %s", out)
	}
	// A detail of another shape, or not JSON at all, passes through.
	for _, keep := range []string{`{"instance_number":3}`, `not json`, ``} {
		if got := string(MaskResultDetail(json.RawMessage(keep))); got != keep {
			t.Fatalf("MaskResultDetail(%q) = %q", keep, got)
		}
	}
	// Inside "params" every key is a parameter, dotted or not.
	leaf := string(MaskResultDetail(json.RawMessage(`{"params":{"KeyPassphrase":"hunter2-wifi","IMSI":"` + imsi + `"}}`)))
	if strings.Contains(leaf, "hunter2-wifi") || strings.Contains(leaf, imsi) {
		t.Fatalf("an undotted key in params was not masked: %s", leaf)
	}
	// Keys holding parameter paths at the top level (GetParameterAttributes
	// style) are masked by name too.
	top := string(MaskResultDetail(json.RawMessage(`{"Device.Cellular.Interface.1.USIM.ICCID":"8927000000000000011"}`)))
	if strings.Contains(top, "8927000000000000011") {
		t.Fatalf("top-level identifier not masked: %s", top)
	}
}
