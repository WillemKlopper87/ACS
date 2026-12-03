package main

import (
	"net/http/httptest"
	"testing"
)

// TestIsServiceRoute pins the internal service token's allowlist to the
// exact path shapes internal/bss calls. Prefix/suffix matching let
// PUT .../webgui/proxy/<x>/parameters through to the web-GUI proxy, and
// GET /devices/ids and /devices/summary through as "one device".
func TestIsServiceRoute(t *testing.T) {
	const dev = "/api/v1/devices/dev-1"
	cases := []struct {
		method, target string
		want           bool
	}{
		// The calls acsclient makes.
		{"PUT", dev + "/parameters", true},
		{"GET", dev + "/parameters?paths=Device.DeviceInfo.UpTime", true},
		{"GET", dev, true},
		{"GET", dev + "/parameter-names", true},
		{"GET", dev + "/wifi/networks", true},
		{"GET", "/api/v1/jobs/ck-1", true},
		{"POST", dev + "/reboot", true},
		{"POST", dev + "/factory-reset", true},
		{"POST", dev + "/parameters/refresh-status", true},

		// The web-GUI proxy and the console, however the path is dressed.
		{"PUT", dev + "/webgui/proxy/x/parameters", false},
		{"PUT", dev + "/webgui/proxy/parameters", false},
		{"GET", dev + "/webgui/proxy/a/b/parameters?paths=x", false},
		{"POST", dev + "/webgui/proxy/reboot", false},
		{"POST", dev + "/webgui/proxy/x/parameters/refresh-status", false},
		{"GET", dev + "/webgui/proxy/wifi/networks", false},
		{"GET", dev + "/cli/connect", false},
		{"GET", dev + "/webgui", false},
		{"PUT", "/api/v1/devices/webgui/parameters", false},
		{"PUT", "/api/v1/devices/cli/parameters", false},

		// Fleet-wide reads that the 4-slash rule used to let through.
		{"GET", "/api/v1/devices/ids", false},
		{"GET", "/api/v1/devices/summary", false},
		{"GET", "/api/v1/devices/", false},
		{"GET", "/api/v1/devices", false},

		// Other shapes.
		{"GET", dev + "/parameters", false}, // no paths= list
		{"PUT", "/api/v1/devices//parameters", false},
		{"PUT", dev + "/x/parameters", false},
		{"GET", "/api/v1/jobs/ck-1/extra", false},
		{"GET", "/api/v1/jobs/", false},
		{"DELETE", dev + "/parameters", false},
		{"POST", dev + "/x/reboot", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, c.target, nil)
		if got := isServiceRoute(r); got != c.want {
			t.Errorf("isServiceRoute(%s %s) = %v, want %v", c.method, c.target, got, c.want)
		}
	}
}
