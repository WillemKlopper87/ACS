package parameters

import (
	"encoding/json"
	"strings"
)

// MaskForDisplay is the value of a parameter as it may be stored outside the
// parameter cache or shown to a caller: a secret (passphrase, password, key)
// is replaced by SecretRedacted, a subscriber identifier (IMSI, ICCID,
// MSISDN, IMEI, EID) is masked, anything else is returned as is. Full
// identifiers are disclosed only by the audited superadmin reveal.
func MaskForDisplay(name, value string) string {
	if value == "" {
		return value
	}
	if IsSecretParameter(name) {
		return SecretRedacted
	}
	if kind := SubscriberIdentifierKind(name); kind != "" {
		return MaskSubscriberIdentifier(kind, value)
	}
	return value
}

// MaskResultDetail masks parameter values inside a job's result detail: the
// "params" map a USP Get stores, and top-level keys that are parameter paths.
// A detail of any other shape, or one that is not a JSON object, is returned
// unchanged, as is one with nothing to mask.
func MaskResultDetail(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	changed := maskPathValues(doc, true)
	// Inside "params" every key is a parameter, whatever it looks like.
	if params, ok := doc["params"].(map[string]any); ok && maskPathValues(params, false) {
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return out
}

// maskPathValues masks string values by their key's parameter name, in
// place, and reports whether anything changed. With pathsOnly, only keys
// that look like parameter paths are considered (a top-level detail mixes
// paths with fields such as msg_type).
func maskPathValues(m map[string]any, pathsOnly bool) bool {
	changed := false
	for k, v := range m {
		s, ok := v.(string)
		if !ok || (pathsOnly && !strings.Contains(k, ".")) {
			continue
		}
		if masked := MaskForDisplay(k, s); masked != s {
			m[k] = masked
			changed = true
		}
	}
	return changed
}
