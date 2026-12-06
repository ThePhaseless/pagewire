package device

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

// Agent protocol constants.
const (
	// AgentReportPath is where the agent POSTs its AgentReport (internal listener only).
	AgentReportPath = "/internal/v1/agent/report"
	// TokenScheme is the Authorization scheme: "Authorization: Bearer <token>".
	TokenScheme = "Bearer"

	DBusAddress = "unix:path=/run/dbus/system_bus_socket"

	ServiceIPP   = "_ipp._tcp"
	ServiceUScan = "_uscan._tcp"

	// AgentWait is the agent long-poll hold; must stay below the internal
	// listener's 30 s WriteTimeout.
	AgentWait = 20 * time.Second
)

// Drain and activity constants.
const (
	DrainContainer = "container"      // Drain.Scope: the whole device container
	ActivityJob    = "job"            // an IPP job not yet completed
	ActivityUpload = "upload"         // a panel print upload in flight (Submit not returned)
	ActivityScan   = "scan"           // a panel scan, a SANE session open on an AirSane scanner, or an eSCL scanner reporting Processing
	DrainDeadline  = 30 * time.Minute // the one failsafe of a drain
)

// Ports are the device container's listen ports; zero fields mean the catalog defaults.
type Ports struct {
	IPP       int `json:"ipp"` // first printer-application port (catalog PAPPL order)
	IPPUSBMin int `json:"ippUsbMin"`
	IPPUSBMax int `json:"ippUsbMax"`
	ESCL      int `json:"escl"` // AirSane
}

// Activity is one piece of work a restart waits for.
type Activity struct {
	Kind    string `json:"kind"`    // ActivityJob | ActivityUpload | ActivityScan
	ID      string `json:"id"`      // printer or scanner config id; "" when only Service is known
	Service string `json:"service"` // DNS-SD instance name, for work found by polling an ipp-usb or AirSane instance; else ""
	Job     int    `json:"job"`     // IPP job id for ActivityJob, else 0
}

// Drain is a restart the device container holds back until its scope is idle.
type Drain struct {
	Scope      string     `json:"scope"`  // DrainContainer, or a service name (printer-app-ps, airsane, ipp-usb, sim-printer-0)
	Reason     string     `json:"reason"` // e.g. "USB device 04f9:0042 needs a container restart"
	Since      time.Time  `json:"since"`
	Deadline   time.Time  `json:"deadline"`   // Since + DrainDeadline
	Held       []string   `json:"held"`       // printer ids whose new jobs PAPPL holds until the restart
	Refused    []string   `json:"refused"`    // printer ids the panel refuses new uploads for (not PAPPL)
	Scanners   []string   `json:"scanners"`   // scanner ids the panel refuses new scans for
	Waiting    []Activity `json:"waiting"`    // sorted by kind, id, service, job
	Unfollowed []string   `json:"unfollowed"` // human text for work in scope whose state cannot be read
}

// BrowseTypes are the DNS-SD service types the controller always asks for.
var BrowseTypes = []string{ServiceIPP, ServiceUScan}

// QueueResult states.
const (
	QueueOK      = "ok"
	QueuePending = "pending"
	QueueError   = "error"
)

// BlobRef names a blob the device container needs.
type BlobRef struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	// Optional is true when the blob's EULA is in the decision's OptionalEULAs;
	// a failed optional blob blocks no service.
	Optional bool `json:"optional"`
}

// EULAText states.
const (
	EULAPending   = "pending"
	EULAAvailable = "available"
	EULAFailed    = "failed"
)

// EULARef names one EULA version. TextSHA256 is the lowercase hex sha256 of
// the accepted licence text, or "" where no acceptance is meant (staging).
type EULARef struct {
	ID         string `json:"id"`
	Version    string `json:"version"`
	TextSHA256 string `json:"textSha256"`
}

// EULAText is the agent's staging result for one EULA: the licence text read
// from the verified vendor archive. Text and TextSHA256 are set only when
// State is EULAAvailable.
type EULAText struct {
	ID         string `json:"id"`
	Version    string `json:"version"`
	TextSHA256 string `json:"textSha256"`
	Text       string `json:"text"`
	State      string `json:"state"` // EULAPending | EULAAvailable | EULAFailed
	Message    string `json:"message"`
}

// QueueSpec is one PAPPL queue the agent reconciles whenever its desired
// state, its printer application or its USB device changes.
type QueueSpec struct {
	ID       string `json:"id"` // config printer entry id
	Name     string `json:"name"`
	Location string `json:"location"`
	Driver   string `json:"driver"` // PAPPL driver name, or "auto" (needs a device ID from Find-Devices)
	// DriverPinned means the user chose Driver (driverName). An unpinned name
	// comes from the driver index, which can list a driver the running app
	// lacks, so the agent then falls back to the app's own choice.
	DriverPinned bool `json:"driverPinned"`
	// DeviceURI is an optional full PAPPL device URI as the app lists it, e.g.
	// "cups:ipp://127.0.0.1:18631/ipp/print"; when set the agent skips
	// Find-Devices (used by the integration test).
	DeviceURI string `json:"deviceUri"`
	// Schemes are the preferred CUPS/PAPPL device schemes in order, without the
	// "cups:" prefix, e.g. ["hp","usb"].
	Schemes []string `json:"schemes"`
	// SystemURI is the printer application's system URI,
	// PAPPLSystemURI(family port). The agent may translate it through
	// agent.Core.SystemURL (the sim does) before connecting.
	SystemURI string `json:"systemUri"`
	// Device is the USB device the queue must use. Its DeviceID must be set
	// (the IEEE-1284 string): the agent sends it when it creates or recreates
	// a queue.
	Device   USBDevice     `json:"device"`
	Defaults PrintSettings `json:"defaults"` // the entry's defaults; the agent sets only what the queue supports
}

// QueueResult is the agent's last reconcile outcome for one QueueSpec.
type QueueResult struct {
	ID         string   `json:"id"`    // QueueSpec.ID
	State      string   `json:"state"` // QueueOK | QueuePending | QueueError
	Message    string   `json:"message"`
	PrinterURI string   `json:"printerUri"` // loopback printer URI the agent used
	DeviceURI  string   `json:"deviceUri"`  // chosen device URI
	Warnings   []string `json:"warnings"`   // with QueueOK, e.g. the defaults could not be set
	// Refused are the defaults the queue refused in Set-Printer-Attributes,
	// by option kind; Using is the queue's own default. Not resent until the
	// wanted value or the queue changes.
	Refused []Dropped `json:"refused,omitempty"`
	// Unreachable is set when the printer application refused the connection
	// (still starting).
	Unreachable bool `json:"unreachable"`
}

// DNSSDService is one browsed and resolved DNS-SD instance.
type DNSSDService struct {
	Type string            `json:"type"` // ServiceIPP | ServiceUScan
	Name string            `json:"name"`
	Host string            `json:"host"`
	Port int               `json:"port"`
	TXT  map[string]string `json:"txt"`
}

// AgentReport is the body of POST AgentReportPath with
// "Authorization: Bearer <token>".
//
// A report is stale, and the controller ignores it, when its PodUID and
// non-empty Instance equal the stored report's and its non-zero Seq is lower.
// A different Instance always replaces the stored report.
type AgentReport struct {
	PodUID string `json:"podUid"`
	// Instance is random hex per agent process; "" for old agents.
	Instance string `json:"instance"`
	// Seq counts this Instance's reports from 1; 0 for old agents.
	Seq uint64 `json:"seq"`
	// Wait asks the controller to hold the answer until the desired state's
	// Version differs from DesiredVersion, or AgentWait passes.
	Wait bool `json:"wait"`
	// DesiredVersion is the DesiredState.Version the agent holds.
	DesiredVersion string `json:"desiredVersion"`

	Workload    string    `json:"workload"`    // the agent's PAGEWIRE_DEVICE_NAME (Spec.Node)
	AppliedHash string    `json:"appliedHash"` // DesiredState.Hash the agent last received
	Inventory   Inventory `json:"inventory"`   // the static probe result
	// Attached is the sysfs device list read for this report (DeviceID
	// empty); nil when not reported (old agents, no inventory file).
	Attached []USBDevice `json:"attached"`
	// ProbeNodes are the usbfs nodes (USBDevice.Node form) the probe found
	// under /dev/bus/usb; nil when unknown, [] when there were none.
	ProbeNodes []string       `json:"probeNodes"`
	Services   []DNSSDService `json:"services"`
	Queues     []QueueResult  `json:"queues"` // one per DesiredState.Queues entry, in order
	Blobs      []BlobStatus   `json:"blobs"`  // the agent's blob store
	EULAs      []EULAText     `json:"eulas"`  // one per DesiredState.StageEULAs ref

	Phase            string   `json:"phase"` // PhasePending | PhaseRunning | PhaseFailed; "" from sim
	Message          string   `json:"message"`
	AdvertiseAddress string   `json:"advertiseAddress"` // IP literal, "" unknown
	ReachAddress     string   `json:"reachAddress"`     // "" = the panel fills it from the connection
	Ports            Ports    `json:"ports"`
	USBDenied        []string `json:"usbDenied"` // USBDevice.Node form
	Drains           []Drain  `json:"drains"`    // pending restarts, sorted by scope
}

// DesiredState is the 200 response to an AgentReport (401 bad token, 400 malformed).
// Agents detect a change by comparing the whole state; Version only names it
// for the hold (AgentReport.Wait).
type DesiredState struct {
	Hash string `json:"hash"` // the Spec.Hash of the report's workload ("" when it has no spec)
	// Version is DesiredStateVersion of this state; "" from old controllers.
	Version string `json:"version"`
	// Queues are built from the current config on every report: one per PAPPL
	// printer of the workload's spec. The agent reconciles them when they
	// change, so queue changes restart nothing.
	Queues []QueueSpec `json:"queues"`
	Browse []string    `json:"browse"` // service types to browse; the controller always sends BrowseTypes
	// StageEULAs are the EULAs whose text the agent stages and reports, sorted
	// by id so an unchanged list compares equal. TextSHA256 is always "".
	StageEULAs []EULARef `json:"stageEulas"`
	Spec       *Spec     `json:"spec"` // nil when the workload has none; DesiredStateVersion ignores it (Hash covers it)
	// Activity is the panel's uploads and scans on this workload's devices, sorted.
	Activity []Activity `json:"activity"`
	Recheck  uint64     `json:"recheck"` // bumped by Detect
}

// SansActivity returns a copy of ds with Activity nil, so an activity-only
// change compares equal.
func (ds DesiredState) SansActivity() DesiredState {
	ds.Activity = nil
	return ds
}

// ReportFunc is the controller's agent-report handler, which the sim backend
// calls in-process, only from its agent goroutine.
type ReportFunc func(ctx context.Context, r AgentReport) (DesiredState, error)

// DesiredStateVersion returns the hex sha256 of the JSON of ds with Version
// and Spec cleared (Hash covers Spec) and every nil slice, nested ones
// included, replaced by an empty one, so nil and [] version alike (as SpecHash
// does).
func DesiredStateVersion(ds DesiredState) string {
	ds.Version = ""
	ds.Spec = nil
	ds.Queues = slices.Clone(ds.Queues) // copy before normalising the nested lists
	if ds.Queues == nil {
		ds.Queues = []QueueSpec{}
	}
	for i := range ds.Queues {
		if ds.Queues[i].Schemes == nil {
			ds.Queues[i].Schemes = []string{}
		}
		if ds.Queues[i].Device.Interfaces == nil {
			ds.Queues[i].Device.Interfaces = []USBInterface{}
		}
	}
	if ds.Browse == nil {
		ds.Browse = []string{}
	}
	if ds.StageEULAs == nil {
		ds.StageEULAs = []EULARef{}
	}
	if ds.Activity == nil {
		ds.Activity = []Activity{}
	}
	b, err := json.Marshal(ds)
	if err != nil {
		panic("device: marshal desired state: " + err.Error()) // only strings, ints, bools and slices of them
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
