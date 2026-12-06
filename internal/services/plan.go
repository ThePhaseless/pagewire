package services

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
)

// Service kinds: the template under s6.TemplateDir a service's run links to.
const (
	KindIPPUSB     = "ipp-usb"
	KindPrinterApp = "printer-app"
	KindAirSane    = "airsane"
	KindSimPrinter = "sim-printer"
)

// Service is one dynamic s6 service the spec needs.
type Service struct {
	Name string            `json:"name"`
	Kind string            `json:"kind"`
	Env  map[string]string `json:"env"` // bare values; s6.WriteService adds the newline
	Hash string            `json:"hash"`
	// The config ids the service serves.
	Printers []string `json:"printers"`
	Scanners []string `json:"scanners"`

	family string   // printer-app: the catalog family
	files  []string // config file paths this service reads
	usb    []device.USBKey
	blobs  []string // blob ids whose installs restart it
}

// PlanError fails one printer of a plan; the other services are planned.
type PlanError struct {
	Printer string // config id
	Err     error
}

func (e *PlanError) Error() string { return "printer " + e.Printer + ": " + e.Err.Error() }
func (e *PlanError) Unwrap() error { return e.Err }

// Plan returns the dynamic services spec needs and the config files they
// read (path -> content), ported from main's k8s.Plan: one ipp-usb when any
// printer or scanner is ipp-usb; one printer-app-<family> per PAPPL family,
// in catalog order; one sim-printer-<i> per simulated printer; one airsane
// for the airsane and simulated scanners; nothing for a probe spec.
//
// nodes maps a USB key to its usbfs path; airsane hashes the paths of its
// bound scanners. blobs are the install states; only installed (id, version)
// pairs enter a hash. A simulated printer that cannot run gets a *PlanError
// in the joined error while the services are still returned; any other error
// returns no services.
func Plan(spec *device.Spec, s Settings, cat *catalog.Catalog, nodes map[device.USBKey]string, blobs []device.BlobStatus) ([]Service, map[string][]byte, error) {
	if spec == nil {
		return nil, nil, errors.New("plan: nil spec")
	}
	files := map[string][]byte{}
	switch spec.Mode {
	case device.ModeProbe:
		return []Service{}, files, nil
	case device.ModeUSB, device.ModeSimulated:
	default:
		return nil, nil, fmt.Errorf("plan: unknown spec mode %q", spec.Mode)
	}
	ports := s.ports()

	var ippUSB Service
	var ippKeys []device.USBKey
	pappl := map[string][]string{} // family -> printer ids
	var sims []device.PrinterSpec
	var planErrs []error
	for _, ps := range spec.Printers {
		fam, ok := cat.Printer(ps.Family)
		switch {
		case !ok:
			return nil, nil, fmt.Errorf("plan: unknown printer family %q", ps.Family)
		case ps.Family == "ipp-usb":
			ippUSB.Printers = append(ippUSB.Printers, ps.ID)
			ippKeys = addKey(ippKeys, ps.USB)
		case ps.Family == "sim":
			if err := simError(ps, ports); err != nil {
				planErrs = append(planErrs, &PlanError{Printer: ps.ID, Err: err})
				continue
			}
			sims = append(sims, ps)
		case fam.App != "":
			pappl[ps.Family] = append(pappl[ps.Family], ps.ID)
		default:
			return nil, nil, fmt.Errorf("plan: printer family %q has no daemon", ps.Family)
		}
	}
	var airsane Service
	var airKeys []device.USBKey
	for _, ss := range spec.Scanners {
		switch ss.Family {
		case "ipp-usb":
			ippUSB.Scanners = append(ippUSB.Scanners, ss.ID)
			ippKeys = addKey(ippKeys, ss.USB)
		case "airsane":
			airsane.Scanners = append(airsane.Scanners, ss.ID)
			airKeys = addKey(airKeys, ss.USB)
		case "sim":
			airsane.Scanners = append(airsane.Scanners, ss.ID)
		default:
			return nil, nil, fmt.Errorf("plan: unknown scanner family %q", ss.Family)
		}
	}

	var out []Service
	if len(ippUSB.Printers)+len(ippUSB.Scanners) > 0 {
		conf, quirks := filepath.Join(s.RunDir, "ipp-usb", "ipp-usb.conf"), filepath.Join(s.RunDir, "ipp-usb", "quirks", "pagewire.conf")
		files[conf] = []byte(ippUSBConf(ports))
		files[quirks] = []byte(ippUSBQuirks(ippKeys))
		ippUSB.Name, ippUSB.Kind, ippUSB.Env, ippUSB.files = "ipp-usb", KindIPPUSB, map[string]string{}, []string{conf, quirks}
		out = append(out, ippUSB)
	}
	i := 0
	for _, fam := range cat.Printers {
		if fam.App == "" {
			continue
		}
		port := ports.IPP + i
		i++
		ids := pappl[fam.ID]
		if len(ids) == 0 {
			continue
		}
		out = append(out, Service{
			Name: "printer-app-" + fam.ID, Kind: KindPrinterApp,
			Env:      map[string]string{"FAMILY": fam.ID, "APP": fam.App, "PORT": strconv.Itoa(port)},
			Printers: ids, family: fam.ID, blobs: familyBlobs(cat, fam, spec.Blobs),
		})
	}
	for i, ps := range sims {
		out = append(out, Service{
			Name: "sim-printer-" + strconv.Itoa(i), Kind: KindSimPrinter,
			Env:      map[string]string{"PORT": strconv.Itoa(ps.Port), "NAME": ps.Name, "LOCATION": ps.Location},
			Printers: []string{ps.ID},
		})
	}
	if len(airsane.Scanners) > 0 {
		cfg := saneConfig(cat, spec)
		for _, name := range slices.Sorted(maps.Keys(cfg)) {
			p := filepath.Join(s.RunDir, name)
			files[p] = []byte(cfg[name])
			airsane.files = append(airsane.files, p)
		}
		airsane.Name, airsane.Kind, airsane.usb = "airsane", KindAirSane, airKeys
		airsane.Env = map[string]string{"PORT": strconv.Itoa(ports.ESCL)}
		// The HP plug-in serves scanners too (hpaio), so every blob of the spec restarts AirSane.
		for _, b := range spec.Blobs {
			airsane.blobs = append(airsane.blobs, b.ID)
		}
		out = append(out, airsane)
	}
	for i := range out {
		out[i].Printers, out[i].Scanners = nonNil(out[i].Printers), nonNil(out[i].Scanners)
		out[i].Hash = out[i].hash(files, nodes, blobs)
	}
	if out == nil {
		out = []Service{}
	}
	return out, files, errors.Join(planErrs...)
}

// simError says why simulated printer ps cannot run, or nil.
func simError(ps device.PrinterSpec, p device.Ports) error {
	switch {
	case strings.HasPrefix(ps.Name, "-"):
		// ippeveprinter takes the name as its last argument; one starting with - is read as an option.
		return fmt.Errorf("name %q must not start with -", ps.Name)
	case strings.ContainsAny(ps.Name, "\n\x00"), strings.ContainsAny(ps.Location, "\n\x00"):
		return errors.New("name and location must not contain a newline or NUL")
	case overlap(ps.Port, ps.Port, p.IPP, p.IPP+papplPorts-1), overlap(ps.Port, ps.Port, p.IPPUSBMin, p.IPPUSBMax), ps.Port == p.ESCL:
		return fmt.Errorf("port %d collides with a device container port", ps.Port)
	}
	return nil
}

// familyBlobs are the spec's blobs whose EULA the family or one of its
// drivers names: installing one restarts the family's printer application.
func familyBlobs(cat *catalog.Catalog, fam catalog.Printer, refs []device.BlobRef) []string {
	eulas := slices.Concat(fam.RequiredEULAs, fam.OptionalEULAs)
	for _, de := range cat.DriverEULAs {
		if de.Family == fam.ID {
			eulas = slices.Concat(eulas, de.RequiredEULAs, de.OptionalEULAs)
		}
	}
	var out []string
	for _, r := range refs {
		if b, ok := cat.Blob(r.ID); ok && slices.Contains(eulas, b.EULA) {
			out = append(out, r.ID)
		}
	}
	return out
}

// hash covers C3's inputs: env, the config files, the usbfs nodes of the
// bound USB devices, and the installed (id, version) pairs of its blobs.
func (sv Service) hash(files map[string][]byte, nodes map[device.USBKey]string, blobs []device.BlobStatus) string {
	in := struct {
		Kind  string            `json:"kind"`
		Env   map[string]string `json:"env"`
		Files map[string]string `json:"files"`
		Nodes []string          `json:"nodes"`
		Blobs [][2]string       `json:"blobs"`
	}{Kind: sv.Kind, Env: sv.Env, Files: map[string]string{}, Nodes: []string{}, Blobs: installed(sv.blobs, blobs)}
	for _, f := range sv.files {
		in.Files[f] = string(files[f])
	}
	for _, k := range sv.usb {
		in.Nodes = append(in.Nodes, nodes[k])
	}
	slices.Sort(in.Nodes)
	b, err := json.Marshal(in) // map keys are sorted
	if err != nil {
		panic("services: marshal hash input: " + err.Error()) // strings only
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// installed is the sorted (id, version) pairs of statuses among ids that are installed.
func installed(ids []string, statuses []device.BlobStatus) [][2]string {
	out := [][2]string{}
	for _, st := range statuses {
		if st.State == device.BlobInstalled && slices.Contains(ids, st.ID) {
			out = append(out, [2]string{st.ID, st.Version})
		}
	}
	slices.SortFunc(out, func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	return out
}

func addKey(keys []device.USBKey, k device.USBKey) []device.USBKey {
	if k == (device.USBKey{}) || slices.Contains(keys, k) {
		return keys
	}
	return append(keys, k)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ippUSBConf passes only print and scan; the printer's web console (class
// config) and fax stay closed to every client.
func ippUSBConf(p device.Ports) string {
	return `[network]
  http-min-port = ` + strconv.Itoa(p.IPPUSBMin) + `
  http-max-port = ` + strconv.Itoa(p.IPPUSBMax) + `
  dns-sd = enable
  interface = all
  ipv6 = enable

[auth uid]
  print, scan = *

[logging]
  device-log = error
  main-log = info
  console-log = info
  console-color = disable
`
}

// ippUSBQuirks blacklists every device but the ones bound to an ipp-usb
// printer or scanner, so ipp-usb never claims a device another daemon serves.
func ippUSBQuirks(keys []device.USBKey) string {
	var b strings.Builder
	b.WriteString("[*]\n  blacklist = true\n")
	ids := []string{}
	for _, k := range keys {
		ids = append(ids, k.VendorID+":"+k.ProductID)
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		b.WriteString("\n[" + id + "]\n  blacklist = false\n")
	}
	return b.String()
}

// saneConfig is AirSane's config files, keyed by their path under the run dir.
func saneConfig(cat *catalog.Catalog, spec *device.Spec) map[string]string {
	// dll.conf: the sorted union of the airsane scanners' backends (the
	// default ones for a scanner without any), plus "test" for the simulated
	// scanner.
	var backends []string
	for _, ss := range spec.Scanners {
		switch {
		case ss.Family == "sim":
			backends = append(backends, "test")
		case ss.Family != "airsane":
		case len(ss.SaneBackends) == 0:
			backends = append(backends, cat.DefaultSaneBackends...)
		default:
			backends = append(backends, ss.SaneBackends...)
		}
	}
	slices.Sort(backends)
	backends = slices.Compact(backends)
	return map[string]string{
		"sane.d/dll.conf":      strings.Join(backends, "\n") + "\n",
		"airsane/options.conf": "# AirSane per-device options; none are needed.\n",
		// Loop guard: AirSane must not re-export network scanners.
		"airsane/ignore.conf": "escl:.*\nairscan:.*\n",
		// An empty list allows every client: the panel scans from another
		// host or network, which AirSane's "local" rule does not cover.
		"airsane/access.conf": "# Empty: access from anywhere (see SECURITY.md).\n",
	}
}
