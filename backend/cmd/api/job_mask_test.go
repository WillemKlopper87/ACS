package main

import (
	"strings"
	"testing"

	"acs/internal/jobs"
	"acs/internal/operators"
	"acs/internal/tenancy"
)

// Job rows written before results were masked at the source may still hold
// raw values; every job listing masks them on the way out, so a read-only
// operator never sees a full identifier or a secret there (security review,
// batch 1).
func TestIntegration_JobResultDetailIsMasked(t *testing.T) {
	e := newTestEnv(t)
	cust := e.customer("Masked jobs")
	dev := e.device("JM0001", &cust)
	e.operator("viewer", operators.RoleReadOnly, tenancy.Scope{Type: tenancy.ScopeCustomer, ID: cust})
	job, err := e.h.jobs.Create(e.ctx, dev, jobs.TypeGetParameter, jobs.GetParameterPayload{Paths: []string{"Device.Cellular."}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	raw := map[string]any{"msg_type": "GET_RESP", "params": map[string]string{
		"Device.Cellular.Interface.1.USIM.IMSI":            "655010000000011",
		"Device.WiFi.AccessPoint.1.Security.KeyPassphrase": "hunter2-secret",
		"Device.DeviceInfo.SoftwareVersion":                "11.0.7",
	}}
	if err := e.h.jobs.MarkSuccessWithDetail(e.ctx, job.ID, raw); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/jobs/" + job.CommandKey, "/api/v1/jobs", "/api/v1/devices/" + dev + "/jobs"} {
		got := e.call("viewer", "GET", path, nil)
		if got.code != 200 {
			t.Fatalf("%s = %d %s", path, got.code, got.body)
		}
		if strings.Contains(got.body, "655010000000011") || strings.Contains(got.body, "hunter2-secret") {
			t.Fatalf("%s leaks a raw value: %s", path, got.body)
		}
		if !strings.Contains(got.body, "11.0.7") {
			t.Fatalf("%s lost the plain value: %s", path, got.body)
		}
	}
}
