package services

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ThePhaseless/pagewire/internal/catalog"
	"github.com/ThePhaseless/pagewire/internal/device"
)

const goldenTextSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// USB keys of the office fixture's devices.
var (
	keyHP      = device.USBKey{VendorID: "03f0", ProductID: "2754", Serial: "FAKE0005"}
	keySamsung = device.USBKey{VendorID: "04e8", ProductID: "342e", Serial: "FAKE0008"}
	keyLiDE    = device.USBKey{VendorID: "04a9", ProductID: "1904", Serial: "FAKE0011"}
)

var goldenNodes = map[device.USBKey]string{
	keyHP: "/dev/bus/usb/001/005", keySamsung: "/dev/bus/usb/001/008", keyLiDE: "/dev/bus/usb/002/011",
}

func withHash(s *device.Spec) *device.Spec { s.Hash = device.SpecHash(s); return s }

// The five spec fixtures of main's internal/backend/k8s/render_test.go.
var goldenSpecs = map[string]*device.Spec{
	"probe": withHash(&device.Spec{Mode: device.ModeProbe}),
	"ippusb": withHash(&device.Spec{
		Mode:     device.ModeUSB,
		Printers: []device.PrinterSpec{{ID: "printer", Family: "ipp-usb", USB: keyHP}},
		Scanners: []device.ScannerSpec{{ID: "scanner", Family: "ipp-usb", USB: keyHP}},
	}),
	"hplip-airsane-blob": withHash(&device.Spec{
		Mode:          device.ModeUSB,
		Printers:      []device.PrinterSpec{{ID: "printer", Family: "hplip", USB: keyHP}},
		Scanners:      []device.ScannerSpec{{ID: "scanner", Family: "airsane", SaneBackends: []string{"hpaio"}, USB: keyHP}},
		Blobs:         []device.BlobRef{{ID: "hplip-plugin", Version: "3.24.4", Optional: true}},
		AcceptedEULAs: []device.EULARef{{ID: "hplip-plugin", Version: "3.24.4", TextSHA256: goldenTextSHA}},
	}),
	"simulated": withHash(&device.Spec{
		Mode: device.ModeSimulated,
		Printers: []device.PrinterSpec{{
			ID: "printer", Family: "sim", Name: "Living room printer", Location: "Living room", Port: 8631,
		}},
		Scanners: []device.ScannerSpec{{ID: "scanner", Family: "sim"}},
	}),
	"multi": withHash(&device.Spec{
		Mode: device.ModeUSB,
		Node: "node-b",
		Printers: []device.PrinterSpec{
			{ID: "hp", Family: "ipp-usb", USB: keyHP},
			{ID: "samsung", Family: "legacy", USB: keySamsung},
		},
		Scanners: []device.ScannerSpec{
			{ID: "hp-scanner", Family: "ipp-usb", USB: keyHP},
			{ID: "lide", Family: "airsane", SaneBackends: []string{"genesys"}, USB: keyLiDE},
			{ID: "samsung-scanner", Family: "airsane", SaneBackends: []string{"xerox_mfp"}, USB: keySamsung},
		},
	}),
}

var installedPlugin = []device.BlobStatus{{ID: "hplip-plugin", Version: "3.24.4", State: device.BlobInstalled}}

func defaults(t *testing.T) Settings {
	t.Helper()
	s, err := Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func checkGolden(t *testing.T, file string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", file)
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got) {
		t.Errorf("%s differs from the plan; rerun with UPDATE_GOLDEN=1 and review the diff\n%s", file, got)
	}
}

func TestGolden(t *testing.T) {
	for name, spec := range goldenSpecs {
		svcs, files, err := Plan(spec, defaults(t), catalog.Default(), goldenNodes, installedPlugin)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		text := map[string]string{}
		for p, b := range files {
			text[p] = string(b)
		}
		got, err := json.MarshalIndent(struct {
			Services []Service         `json:"services"`
			Files    map[string]string `json:"files"`
		}{svcs, text}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		checkGolden(t, "services-"+name+".golden.json", append(got, '\n'))
	}
	checkGolden(t, "ipp-usb.conf", []byte(ippUSBConf(defaults(t).Ports)))
}

func TestPlanLayout(t *testing.T) {
	s := defaults(t)
	s.Ports.IPP = 18001
	svcs, files, err := Plan(goldenSpecs["multi"], s, catalog.Default(), goldenNodes, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, sv := range svcs {
		names = append(names, sv.Name)
	}
	if strings.Join(names, ",") != "ipp-usb,printer-app-legacy,airsane" {
		t.Errorf("services %v", names)
	}
	// legacy is the fifth PAPPL family: PAGEWIRE_IPP_PORT + 4.
	if svcs[1].Env["PORT"] != "18005" || svcs[1].Env["APP"] != "legacy-printer-app" || svcs[1].Env["FAMILY"] != "legacy" {
		t.Errorf("legacy env %v", svcs[1].Env)
	}
	if got := strings.Join(svcs[0].Printers, ",") + "|" + strings.Join(svcs[0].Scanners, ","); got != "hp|hp-scanner" {
		t.Errorf("ipp-usb serves %s", got)
	}
	quirks := string(files["/run/pagewire/ipp-usb/quirks/pagewire.conf"])
	if quirks != "[*]\n  blacklist = true\n\n[03f0:2754]\n  blacklist = false\n" {
		t.Errorf("quirks %q", quirks)
	}
	if dll := string(files["/run/pagewire/sane.d/dll.conf"]); dll != "genesys\nxerox_mfp\n" {
		t.Errorf("dll.conf %q", dll)
	}
}

func TestPlanUnknownFamily(t *testing.T) {
	spec := &device.Spec{Mode: device.ModeUSB, Printers: []device.PrinterSpec{{ID: "p", Family: "nope"}}}
	if svcs, _, err := Plan(spec, defaults(t), catalog.Default(), nil, nil); err == nil || svcs != nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("got %v, %v", svcs, err)
	}
}

// A sim printer that cannot run fails alone; the others are planned.
func TestPlanSimPrinterErrors(t *testing.T) {
	for name, bad := range map[string]device.PrinterSpec{
		"newline name":     {ID: "bad", Family: "sim", Name: "a\nb", Port: 8632},
		"nul location":     {ID: "bad", Family: "sim", Name: "B", Location: "x\x00", Port: 8632},
		"newline location": {ID: "bad", Family: "sim", Name: "B", Location: "x\n", Port: 8632},
		"option name":      {ID: "bad", Family: "sim", Name: "-d", Port: 8632},
		"ipp port":         {ID: "bad", Family: "sim", Name: "B", Port: 8003},
		"ippusb port":      {ID: "bad", Family: "sim", Name: "B", Port: 60004},
		"escl port":        {ID: "bad", Family: "sim", Name: "B", Port: 8090},
	} {
		spec := &device.Spec{Mode: device.ModeSimulated, Printers: []device.PrinterSpec{
			bad, {ID: "good", Family: "sim", Name: "Good", Port: 8631},
		}}
		svcs, _, err := Plan(spec, defaults(t), catalog.Default(), nil, nil)
		var pe *PlanError
		if !errors.As(err, &pe) || pe.Printer != "bad" {
			t.Errorf("%s: err %v, want a PlanError for bad", name, err)
		}
		if len(svcs) != 1 || svcs[0].Name != "sim-printer-0" || svcs[0].Printers[0] != "good" {
			t.Errorf("%s: services %+v", name, svcs)
		}
	}
}

// Only installed (id, version) pairs enter a hash (C3).
func TestHashCoversInstalledBlobsOnly(t *testing.T) {
	spec := goldenSpecs["hplip-airsane-blob"]
	hash := func(st ...device.BlobStatus) map[string]string {
		svcs, _, err := Plan(spec, defaults(t), catalog.Default(), goldenNodes, st)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, sv := range svcs {
			out[sv.Name] = sv.Hash
		}
		return out
	}
	failed := hash(device.BlobStatus{ID: "hplip-plugin", Version: "3.24.4", State: device.BlobFailed, Message: "404"})
	for _, st := range []device.BlobStatus{
		{ID: "hplip-plugin", Version: "3.24.4", State: device.BlobFailed, Message: "connection refused"},
		{ID: "hplip-plugin", Version: "3.24.4", State: device.BlobMissing, Message: "EULA not accepted"},
	} {
		if got := hash(st); got["printer-app-hplip"] != failed["printer-app-hplip"] || got["airsane"] != failed["airsane"] {
			t.Errorf("%+v changed a hash", st)
		}
	}
	inst := hash(installedPlugin...)
	if inst["printer-app-hplip"] == failed["printer-app-hplip"] || inst["airsane"] == failed["airsane"] {
		t.Error("an installed blob left a hash unchanged")
	}
	// A blob the spec does not reference is no input.
	if got := hash(device.BlobStatus{ID: "other", Version: "1", State: device.BlobInstalled}); got["printer-app-hplip"] != failed["printer-app-hplip"] {
		t.Error("an unreferenced blob changed the hash")
	}
}

// The airsane hash follows its bound scanners' nodes (a replug).
func TestHashFollowsNodes(t *testing.T) {
	spec := goldenSpecs["multi"]
	moved := map[device.USBKey]string{keyHP: goldenNodes[keyHP], keySamsung: goldenNodes[keySamsung], keyLiDE: "/dev/bus/usb/002/012"}
	a, _, _ := Plan(spec, defaults(t), catalog.Default(), goldenNodes, nil)
	b, _, _ := Plan(spec, defaults(t), catalog.Default(), moved, nil)
	if a[2].Hash == b[2].Hash {
		t.Error("airsane hash ignores its nodes")
	}
	if a[0].Hash != b[0].Hash || a[1].Hash != b[1].Hash {
		t.Error("a node move changed another service")
	}
}
