package main

import (
	"testing"

	"acs/internal/cwmp"
)

// UDPConnectionRequestAddress comes from the CPE and is later dialled by
// cmd/api's Annex G path: only a literal IP:port may be stored.
func TestExtractSTUNStatusKeepsOnlyLiteralIPPort(t *testing.T) {
	cases := map[string]string{
		"203.0.113.9:30000":       "203.0.113.9:30000",
		"[2001:db8::1]:7547":      "[2001:db8::1]:7547",
		"[::ffff:203.0.113.9]:99": "203.0.113.9:99",
		"cpe.example.net:30000":   "",
		"localhost:30000":         "",
		"203.0.113.9":             "",
		"203.0.113.9:0":           "",
		"":                        "",
	}
	for in, want := range cases {
		addr, _, ok := extractSTUNStatus([]cwmp.ParameterValueStruct{
			{Name: "Device.ManagementServer.UDPConnectionRequestAddress", Value: in},
			{Name: "Device.ManagementServer.NATDetected", Value: "true"},
		})
		if !ok {
			t.Fatalf("%q: ok = false", in)
		}
		if addr != want {
			t.Errorf("extractSTUNStatus(%q) addr = %q, want %q", in, addr, want)
		}
	}
}
