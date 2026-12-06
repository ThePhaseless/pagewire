package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ThePhaseless/pagewire/internal/config"
	"github.com/ThePhaseless/pagewire/internal/device"
)

// hplipFingerprint is the GPG_Verification default key in hplip 3.24.4's
// base/validation.py.
const hplipFingerprint = "4aba2f66dbd5a95894910e0673d770cda59047b9"

func TestIntegrity(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.APIVersion != "pagewire.catalog/v1" {
		t.Errorf("apiVersion %q", c.APIVersion)
	}
	ids := func(name string, list []string) {
		seen := map[string]bool{}
		for _, id := range list {
			if id == "" || seen[id] {
				t.Errorf("%s: empty or duplicate id %q", name, id)
			}
			seen[id] = true
		}
	}
	var printers, pappl, scanners, eulas, blobs []string
	for _, p := range c.Printers {
		printers = append(printers, p.ID)
		if p.App != "" {
			pappl = append(pappl, p.ID)
		}
		if p.App != "" && len(p.DeviceSchemes) == 0 {
			t.Errorf("PAPPL printer %s has no deviceSchemes", p.ID)
		}
		if p.App != "" && p.Image == "" {
			t.Errorf("PAPPL printer %s has no image", p.ID)
		}
	}
	for _, s := range c.Scanners {
		scanners = append(scanners, s.ID)
	}
	for _, e := range c.EULAs {
		eulas = append(eulas, e.ID)
		if e.Version == "" || e.Vendor == "" || e.Title == "" || e.Summary == "" {
			t.Errorf("EULA %s has empty metadata: %+v", e.ID, e)
		}
		// The text is shown from the verified vendor archive, never from the repo.
		if e.Text.Blob == "" || e.Text.Path == "" {
			t.Errorf("EULA %s has no text {blob, path}", e.ID)
		}
		if b, ok := c.Blob(e.Text.Blob); !ok || b.EULA != e.ID {
			t.Errorf("EULA %s: text.blob %q is not a blob under this EULA", e.ID, e.Text.Blob)
		}
	}
	for _, b := range c.Blobs {
		blobs = append(blobs, b.ID)
		if !slices.Contains(eulas, b.EULA) {
			t.Errorf("blob %s: unknown EULA %q", b.ID, b.EULA)
		}
		// blobs.Fetch checks the accepted text in the archive it installs.
		if e, ok := c.EULA(b.EULA); ok && e.Text.Blob != b.ID {
			t.Errorf("blob %s: its EULA's text is in blob %q; Fetch reads it from the installed blob", b.ID, e.Text.Blob)
		}
		if !b.Enabled && b.DisabledMessage == "" {
			t.Errorf("disabled blob %s has no disabledMessage", b.ID)
		}
		if b.Enabled && b.Verify.PGPKey == "" && b.Verify.SHA256 == "" {
			t.Errorf("enabled blob %s has no verification", b.ID)
		}
		if b.Verify.SHA256 != "" && !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(b.Verify.SHA256) {
			t.Errorf("blob %s: sha256 %q is not 64 lowercase hex", b.ID, b.Verify.SHA256)
		}
		// A signature alone is not enough: HP signs with DSA-1024 over SHA-1.
		if b.Enabled && b.Verify.PGPSignatureURL != "" && b.Verify.SHA256 == "" {
			t.Errorf("enabled blob %s has a signature but no pinned sha256", b.ID)
		}
		if b.Enabled && b.Verify.PGPKey != "" {
			keys, err := c.BlobKey(b.ID)
			if err != nil || len(keys) == 0 {
				t.Errorf("blob %s key: %v", b.ID, err)
			}
		}
	}
	ids("printers", printers)
	ids("scanners", scanners)
	ids("eulas", eulas)
	ids("blobs", blobs)
	for _, p := range c.Printers {
		for _, e := range slices.Concat(p.RequiredEULAs, p.OptionalEULAs) {
			if !slices.Contains(eulas, e) {
				t.Errorf("printer %s: unknown EULA %q", p.ID, e)
			}
		}
	}
	if got, want := slices.Sorted(slices.Values(c.DriverPriority)), slices.Sorted(slices.Values(pappl)); !slices.Equal(got, want) {
		t.Errorf("driverPriority %v must hold each PAPPL family %v exactly once", c.DriverPriority, pappl)
	}
	if got, want := c.Drivers.families(), slices.Sorted(slices.Values(pappl)); !slices.Equal(got, want) {
		t.Errorf("driver index families %v, want the PAPPL families %v, each with rows", got, want)
	}
	for _, cs := range c.CommandSets {
		if len(cs.Commands) == 0 {
			t.Errorf("commandSet %s/%s has no commands", cs.MFG, cs.MDL)
		}
		if _, ok := c.Drivers.Match(cs.MFG, cs.MDL, c.DriverPriority, ""); !ok {
			t.Errorf("commandSet %s/%s: no index row has that model", cs.MFG, cs.MDL)
		}
	}
	for _, de := range c.DriverEULAs {
		if !slices.Contains(pappl, de.Family) {
			t.Errorf("driverEulas %s: unknown PAPPL family", de.Family)
		}
		for _, e := range slices.Concat(de.RequiredEULAs, de.OptionalEULAs) {
			if !slices.Contains(eulas, e) {
				t.Errorf("driverEulas %s/%s: unknown EULA %q", de.Family, de.NameContains, e)
			}
		}
		if de.NameContains == "" || !slices.ContainsFunc(c.Drivers.rows, func(d Driver) bool {
			return d.Family == de.Family && strings.Contains(d.Name, de.NameContains)
		}) {
			t.Errorf("driverEulas %s/%q matches no index row", de.Family, de.NameContains)
		}
	}
	for id, backends := range c.Sane {
		for _, banned := range []string{"net", "escl", "airscan", "test", "dll"} {
			if slices.Contains(backends, banned) {
				t.Errorf("SANE index %s holds %s", id, banned)
			}
		}
	}
	for _, banned := range []string{"net", "escl", "airscan"} {
		if slices.Contains(c.DefaultSaneBackends, banned) {
			t.Errorf("defaultSaneBackends contains %s", banned)
		}
	}
}

// Ports are distinct per family. airsane and sim share one because they are
// the same daemon and never run together; ipp-usb owns 60000 to 60009.
func TestUniquePorts(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	used := map[int]string{}
	claim := func(port int, owner string) {
		if port == 0 {
			return
		}
		if port >= 60000 && port <= 60009 {
			t.Errorf("%s: port %d is in ipp-usb's range", owner, port)
		}
		if prev, ok := used[port]; ok {
			t.Errorf("%s: port %d already used by %s", owner, port, prev)
		}
		used[port] = owner
	}
	for _, p := range c.Printers {
		claim(p.Port, "printer "+p.ID)
	}
	scannerPorts := map[int]bool{}
	for _, s := range c.Scanners {
		if s.Port != 0 && !scannerPorts[s.Port] {
			scannerPorts[s.Port] = true
			claim(s.Port, "scanner "+s.ID)
		}
	}
}

// The device container gives the PAPPL families PAGEWIRE_IPP_PORT plus their
// index in catalog order, so the catalog ports must be 8001..8005 in that order.
func TestPAPPLPortOrder(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, p := range c.Printers {
		if p.App != "" {
			got = append(got, p.Port)
		}
	}
	if want := []int{8001, 8002, 8003, 8004, 8005}; !slices.Equal(got, want) {
		t.Errorf("PAPPL ports %v, want %v", got, want)
	}
}

// The config file's enums and the catalog must not drift apart.
func TestConfigEnumsInCatalog(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		typ   reflect.Type
		field string
		have  func(string) bool
	}{
		{reflect.TypeFor[config.Printer](), "Driver", func(id string) bool { _, ok := c.Printer(id); return ok }},
		{reflect.TypeFor[config.Scanner](), "Backend", func(id string) bool {
			return slices.ContainsFunc(c.Scanners, func(s Scanner) bool { return s.ID == id })
		}},
	} {
		f, _ := tc.typ.FieldByName(tc.field)
		_, list, ok := strings.Cut(f.Tag.Get("validate"), "oneof=")
		if !ok {
			t.Fatalf("config.%s.%s has no oneof", tc.typ.Name(), tc.field)
		}
		for _, v := range strings.Fields(list) {
			if v != config.Auto && !tc.have(v) {
				t.Errorf("config.%s.%s value %q is not in the catalog", tc.typ.Name(), tc.field, v)
			}
		}
	}
}

func TestKnown(t *testing.T) {
	k := Known()
	if !slices.Contains(k.EULAs, config.EULARef{ID: "hplip-plugin", Version: "3.24.4"}) {
		t.Errorf("Known().EULAs = %v", k.EULAs)
	}
	for _, p := range []string{"ipp-usb", "ps", "hplip", "gutenprint", "ghostscript", "legacy", "sim"} {
		if !slices.Contains(k.Printers, p) {
			t.Errorf("Known().Printers lacks %s: %v", p, k.Printers)
		}
	}
}

func TestEULA(t *testing.T) {
	e, ok := EULA("hplip-plugin")
	if !ok || e.Vendor != "HP" || e.Version != "3.24.4" {
		t.Errorf("EULA(hplip-plugin) = %+v, %v", e, ok)
	}
	if _, ok := EULA("nope"); ok {
		t.Error("EULA(nope) found")
	}
}

func TestHPLIPKey(t *testing.T) {
	b, ok := Default().Blob("hplip-plugin")
	if !ok {
		t.Fatal("no hplip-plugin blob")
	}
	if !b.Enabled {
		t.Skip("hplip-plugin is disabled")
	}
	keys, err := BlobKey("hplip-plugin")
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("%d keys", len(keys))
	}
	if got := fmt.Sprintf("%x", keys[0].PrimaryKey.Fingerprint); got != hplipFingerprint {
		t.Errorf("fingerprint %s, want %s", got, hplipFingerprint)
	}
}

func TestBlobKeyRefusals(t *testing.T) {
	c := &Catalog{Blobs: []Blob{
		{ID: "off", Enabled: false, DisabledMessage: "x", Verify: Verify{PGPKey: "keys/does-not-exist.asc"}},
		{ID: "nokey", Enabled: true, Verify: Verify{SHA256: "00"}},
		{ID: "missing", Enabled: true, Verify: Verify{PGPKey: "keys/does-not-exist.asc"}},
	}}
	for id, want := range map[string]string{
		"off":     "disabled",
		"nokey":   "no pgpKey",
		"unknown": "unknown blob",
		"missing": "does-not-exist",
	} {
		_, err := c.BlobKey(id)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("BlobKey(%s) = %v, want error containing %q", id, err, want)
		}
	}
	// keys/README.md is not a key: the embed pattern must still compile without hplip.asc.
	if _, err := fs.Stat(files, "keys/README.md"); err != nil {
		t.Error(err)
	}
}

var fixtureNames = []string{
	"ippusb-mfp", "hp-legacy-mfp", "generic-postscript", "brother-pcl-laser",
	"epson-inkjet-mfp", "canon-pixma-mfp", "unknown-printer", "no-printer",
	"samsung-scx4300-mfp", "postscript-unlisted", "epson-stylus-photo",
	"office", "canon-lide-scanner",
}

func TestFixturesStrict(t *testing.T) {
	entries, err := fs.Glob(files, "fixtures/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(fixtureNames) {
		t.Errorf("fixtures %v, want %v", entries, fixtureNames)
	}
	for _, name := range fixtureNames {
		t.Run(name, func(t *testing.T) {
			raw, err := files.ReadFile("fixtures/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			var inv device.Inventory
			if err := dec.Decode(&inv); err != nil {
				t.Fatal(err)
			}
			if _, err := dec.Token(); err != io.EOF {
				t.Errorf("trailing data: %v", err)
			}
			if inv.ProbedAt.IsZero() || len(inv.Devices) == 0 {
				t.Errorf("probedAt %v, %d devices", inv.ProbedAt, len(inv.Devices))
			}
			if !reflect.DeepEqual(Fixture(name), inv) {
				t.Error("Fixture() differs from the strict decode")
			}
			for _, d := range inv.Devices {
				if printer, _ := Default().Roles(d); !printer {
					continue
				}
				id := device.ParseDeviceID(d.DeviceID)
				if d.Serial == "" || d.Product == "" || id["MFG"] == "" || id["MDL"] == "" {
					t.Errorf("printer %s:%s needs serial, product, MFG and MDL", d.VendorID, d.ProductID)
				}
			}
		})
	}
	if inv := Fixture("nope"); inv.Devices == nil || len(inv.Devices) != 0 {
		t.Errorf("Fixture(nope) = %+v", inv)
	}
}
