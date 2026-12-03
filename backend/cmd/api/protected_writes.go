package main

import (
	"net/http"

	"acs/internal/jobs"
	"acs/internal/parameters"
)

// refuseProtectedWrite answers 403 with the reason when names include a
// parameter that can cut a CPE off from the ACS (parameters.ProtectedReason),
// and reports whether it did. Job creation refuses these writes anyway;
// checking first gives the operator the reason up front, and keeps
// templates, policies and schedules that could never be applied from being
// saved at all.
func refuseProtectedWrite(w http.ResponseWriter, names ...string) bool {
	if err := parameters.CheckProtected(names...); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return true
	}
	return false
}

func writeNames(p jobs.SetParameterPayload) []string {
	names := make([]string, 0, len(p.Parameters))
	for _, w := range p.Parameters {
		names = append(names, w.Name)
	}
	return names
}

// refuseMaskedSecret answers 400 when a secret parameter's value is the
// mask the API returns in its place (parameters.SecretRedacted): a
// template or policy copied from a listing and saved again would
// otherwise store, and later write to devices, the mask as the secret.
func refuseMaskedSecret(w http.ResponseWriter, name, value string) bool {
	if value != parameters.SecretRedacted || !parameters.IsSecretParameter(name) {
		return false
	}
	http.Error(w, name+" is a secret and its value is masked in responses: send the value itself, not "+parameters.SecretRedacted, http.StatusBadRequest)
	return true
}
