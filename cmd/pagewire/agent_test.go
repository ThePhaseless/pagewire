package main

import (
	"flag"
	"io"
	"strings"
	"testing"
)

func TestAgentFlagNames(t *testing.T) {
	for env, want := range map[string]string{
		"PAGEWIRE_PANEL_URL":        "panel-url",
		"PAGEWIRE_AGENT_TOKEN_FILE": "agent-token-file",
		"PAGEWIRE_IPPUSB_PORTS":     "ippusb-ports",
		"PAGEWIRE_MDNS":             "mdns",
	} {
		if got := flagName(env); got != want {
			t.Errorf("flagName(%s) = %q, want %q", env, got, want)
		}
	}
}

// Each variable is a flag: a flag on the command line wins, then the
// environment, then the C2 default; usage never prints the environment.
func TestAgentEnvFlags(t *testing.T) {
	t.Setenv("PAGEWIRE_IPP_PORT", "9001")
	t.Setenv("PAGEWIRE_MDNS", "off")
	t.Setenv("PAGEWIRE_ESCL_PORT", "")
	t.Setenv("PAGEWIRE_PANEL_URL", "http://env:8081")
	t.Setenv("PAGEWIRE_AGENT_TOKEN", "s3cret-token")
	fl := flag.NewFlagSet("agent run", flag.ContinueOnError)
	var usage strings.Builder
	fl.SetOutput(&usage)
	getenv := envFlags(fl, settingVars, runVars)
	fl.PrintDefaults()
	if strings.Contains(usage.String(), "s3cret-token") {
		t.Errorf("usage shows the token from the environment:\n%s", usage.String())
	}
	if err := parseAgentFlags(fl, []string{"--mdns", "on", "--device-name", "Dev1"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"PAGEWIRE_IPP_PORT":    "9001",            // environment
		"PAGEWIRE_MDNS":        "on",              // flag over environment
		"PAGEWIRE_ESCL_PORT":   "8090",            // C2 default
		"PAGEWIRE_PANEL_URL":   "http://env:8081", // environment
		"PAGEWIRE_DEVICE_NAME": "Dev1",            // flag
		"PAGEWIRE_AGENT_TOKEN": "s3cret-token",    // environment
		"PAGEWIRE_UNKNOWN":     "",
	} {
		if got := getenv(name); got != want {
			t.Errorf("getenv(%s) = %q, want %q", name, got, want)
		}
	}
	s, err := loadSettings(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if s.Ports.IPP != 9001 || s.Ports.ESCL != 8090 || !s.MDNS {
		t.Errorf("settings = %+v, want IPP 9001, eSCL 8090, mDNS on", s)
	}

	// prepare takes no run variables.
	fl = flag.NewFlagSet("agent prepare", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	envFlags(fl, settingVars)
	if err := parseAgentFlags(fl, []string{"--panel-url", "x"}); err == nil || !strings.Contains(err.Error(), "panel-url") {
		t.Errorf("prepare --panel-url: %v, want an unknown flag", err)
	}
}
