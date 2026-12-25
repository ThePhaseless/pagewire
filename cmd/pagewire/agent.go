package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/ThePhaseless/pagewire/internal/agent"
	"github.com/ThePhaseless/pagewire/internal/device"
	"github.com/ThePhaseless/pagewire/internal/services"
)

const agentUsage = `usage: pagewire agent prepare|run [flags]

commands:
  prepare  write the s6 scandir and the Avahi config, before s6-svscan starts
  run      run the device's services and report to the panel

Each flag falls back to its environment variable: --panel-url to
PAGEWIRE_PANEL_URL, --ipp-port to PAGEWIRE_IPP_PORT, and so on.
Run "pagewire agent <command> --help" for its flags.
`

// envVar is one C2 variable and its flag.
type envVar struct{ name, def, usage string }

// settingVars are read by services.Load, for prepare and run alike.
var settingVars = []envVar{
	{"PAGEWIRE_DATA_DIR", services.DefaultDataDir, "drivers, blobs and state"},
	{"PAGEWIRE_INTERFACE", "", "interface for mDNS and the auto advertise address"},
	{"PAGEWIRE_ADVERTISE_ADDRESS", "", "IP literal LAN clients reach the device on; empty: auto"},
	{"PAGEWIRE_REACH_ADDRESS", "", "IP literal the panel connects to; empty: the report's source address"},
	{"PAGEWIRE_USB_RESTART", "on", "on: restart the container once for a needed USB device missing from it; off: only report it"},
	{"PAGEWIRE_MDNS", "on", "on or off"},
	{"PAGEWIRE_IPP_PORT", "8001", "first of 5 consecutive printer-application ports"},
	{"PAGEWIRE_IPPUSB_PORTS", "60000-60009", "ipp-usb port range"},
	{"PAGEWIRE_ESCL_PORT", "8090", "AirSane eSCL port"},
	{"PAGEWIRE_LOG_LEVEL", "info", "debug, info, warn or error"},
}

// runVars are read by run alone.
var runVars = []envVar{
	{"PAGEWIRE_PANEL_URL", "", "agent endpoint base, e.g. http://pagewire:8081 (required)"},
	{"PAGEWIRE_AGENT_TOKEN", "", "shared agent token; exactly one of this and the token file"},
	{"PAGEWIRE_AGENT_TOKEN_FILE", "", "file holding the shared agent token, re-read per report"},
	{"PAGEWIRE_DEVICE_NAME", "", "workload name; empty: the host name"},
	{"PAGEWIRE_DRIVER_LOCK", "/usr/share/pagewire/drivers.lock", "driver lock file"},
	{"PAGEWIRE_DRIVER_REGISTRY", "", "registry mirror for driver bundles; empty: the lock's"},
}

// flagName is the flag of a C2 variable: PAGEWIRE_IPPUSB_PORTS is --ippusb-ports.
func flagName(env string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(env, "PAGEWIRE_")), "_", "-")
}

// envFlags defines one flag per variable and returns a getenv over them: a
// flag given on the command line, else the environment, else def. The
// environment is not the flag's printed default, so usage output never shows
// PAGEWIRE_AGENT_TOKEN.
func envFlags(fl *flag.FlagSet, vars ...[]envVar) func(string) string {
	vals := map[string]*string{}
	for _, list := range vars {
		for _, v := range list {
			vals[v.name] = fl.String(flagName(v.name), v.def, v.usage+" ("+v.name+")")
		}
	}
	return func(name string) string {
		p := vals[name]
		if p == nil {
			return ""
		}
		set := false
		fl.Visit(func(f *flag.Flag) { set = set || f.Name == flagName(name) })
		if e := os.Getenv(name); !set && e != "" {
			return e
		}
		return *p
	}
}

// agentCmd runs `agent prepare|run` (C2).
func agentCmd(ctx context.Context, args []string) error {
	if len(args) < 1 { // not == 0: gosec G602 misreads that guard, securego/gosec#1877
		return errors.New(strings.TrimSpace(agentUsage))
	}

	fl := flag.NewFlagSet("agent "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "prepare":
		getenv := envFlags(fl, settingVars)
		if err := parseAgentFlags(fl, args[1:]); err != nil {
			return err
		}
		s, err := loadSettings(getenv)
		if err != nil {
			return err
		}
		return services.Prepare(s, os.Getuid(), os.Getgid())
	case "run":
		getenv := envFlags(fl, settingVars, runVars)
		var c agent.Config
		fl.StringVar(&c.SysRoot, "sys-root", "/sys", "sysfs root")
		fl.StringVar(&c.DevRoot, "dev-root", "/dev", "device node root")
		fl.StringVar(&c.DBusAddress, "dbus-address", device.DBusAddress, "D-Bus system bus")
		if err := parseAgentFlags(fl, args[1:]); err != nil {
			return err
		}
		s, err := loadSettings(getenv)
		if err != nil {
			return err
		}
		c.Settings = s
		c.PanelURL, c.Token, c.TokenFile = getenv("PAGEWIRE_PANEL_URL"), getenv("PAGEWIRE_AGENT_TOKEN"), getenv("PAGEWIRE_AGENT_TOKEN_FILE")
		c.Name = getenv("PAGEWIRE_DEVICE_NAME")
		c.DriverLock, c.DriverRegistry = getenv("PAGEWIRE_DRIVER_LOCK"), getenv("PAGEWIRE_DRIVER_REGISTRY")
		return agent.Run(ctx, c)
	default:
		return fmt.Errorf("unknown agent command %q (want prepare or run)", args[0])
	}
}

// loadSettings applies the log level and validates the device settings.
func loadSettings(getenv func(string) string) (services.Settings, error) {
	if err := setLogLevel(getenv("PAGEWIRE_LOG_LEVEL")); err != nil {
		return services.Settings{}, fmt.Errorf("PAGEWIRE_LOG_LEVEL: %w", err)
	}
	return services.Load(getenv)
}

func parseAgentFlags(fl *flag.FlagSet, args []string) error {
	if err := fl.Parse(args); err != nil {
		return err
	}
	if fl.NArg() > 0 {
		return fmt.Errorf("%s takes no arguments, got %q", fl.Name(), fl.Args())
	}
	return nil
}
