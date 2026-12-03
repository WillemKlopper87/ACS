package main

import (
	"testing"

	"acs/internal/config"
)

func TestConnReqAllowBasicDefaults(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == connReqAllowBasicEnv {
				return v
			}
			return ""
		}
	}
	cases := []struct {
		profile, value string
		want           bool
	}{
		{config.ProfileProduction, "", false},
		{config.ProfileProduction, "true", true},
		{config.ProfileProduction, "false", false},
		{config.ProfileLab, "", true}, // lab keeps the behaviour from before the switch
		{config.ProfileLab, "false", false},
		{config.ProfileLab, "1", true},
	}
	for _, c := range cases {
		got, err := connReqAllowBasic(env(c.value), c.profile)
		if err != nil || got != c.want {
			t.Errorf("profile %s, %s=%q: got %v, %v; want %v", c.profile, connReqAllowBasicEnv, c.value, got, err, c.want)
		}
	}
	if _, err := connReqAllowBasic(env("yes please"), config.ProfileLab); err == nil {
		t.Error("an unrecognised value was accepted")
	}
}
