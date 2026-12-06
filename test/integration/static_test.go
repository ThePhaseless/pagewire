//go:build integration && static

package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ThePhaseless/pagewire/internal/apitypes"
)

// panelURL is the panel's UI as test/integration/compose.static.yaml publishes it.
const panelURL = "http://127.0.0.1:18080"

// TestStaticLayout drives one phase of a deploy/compose layout that static.sh
// started (README.md, "Static layouts"): PAGEWIRE_IT_PHASE is first,
// after-panel-restart or after-device-restart. Every wait re-reads the status
// on each event of one panel SSE stream. The test starts no process; static.sh
// restarts the containers between phases.
func TestStaticLayout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	phase := os.Getenv("PAGEWIRE_IT_PHASE")
	switch phase {
	case "first", "after-panel-restart", "after-device-restart":
	default:
		t.Fatalf("PAGEWIRE_IT_PHASE = %q, want first, after-panel-restart or after-device-restart", phase)
	}
	events := panelEvents(ctx, t)

	if phase == "first" {
		code, body := panelDo(ctx, t, http.MethodPut, "/api/v1/config",
			map[string]string{"If-None-Match": "*", "Content-Type": "application/json"},
			strings.NewReader(`{"apiVersion":"pagewire/v2","name":"pagewire-it-static",`+
				`"printers":[{"id":"sim","name":"pagewire-it-static","mode":"simulated"}],`+
				`"scanners":[{"id":"sim-scan","name":"pagewire-it-static scanner","mode":"simulated"}]}`))
		if code != http.StatusCreated {
			t.Fatalf("PUT config: %d %s (a config already exists? run compose down -v first)", code, body)
		}
	}
	st := awaitIdle(ctx, t, events, 5*time.Minute)
	p, sc := st.Printers[0], st.Scanners[0]

	if phase == "first" {
		// What LAN clients are told: the advertise address in the ports layout,
		// the host's default-route address in the host layout; static.sh passes both.
		addr := os.Getenv("PAGEWIRE_ADVERTISE_ADDRESS")
		if addr == "" {
			t.Fatal("PAGEWIRE_ADVERTISE_ADDRESS is empty; static.sh sets it")
		}
		onAddr := func(uris []string) bool {
			return slices.ContainsFunc(uris, func(s string) bool {
				u, err := url.Parse(s)
				return err == nil && u.Hostname() == addr
			})
		}
		if !onAddr(p.Connect.IPPURIs) {
			t.Errorf("printer connect URIs %v, want one on %s", p.Connect.IPPURIs, addr)
		}
		if !onAddr(sc.Connect.ESCLURLs) {
			t.Errorf("scanner connect URLs %v, want one on %s", sc.Connect.ESCLURLs, addr)
		}
	}

	panelPrint(ctx, t, events, p.ID)
	if phase == "first" {
		panelScan(ctx, t, events, sc)
	}
}

// panelEvents subscribes once to the panel's SSE stream and pokes the
// returned channel at the end of every event and heartbeat. It closes when
// the stream ends.
func panelEvents(ctx context.Context, t *testing.T) <-chan struct{} {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, panelURL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec,bodyclose // G704: the test's own panel; the reader goroutine closes the body
	if err != nil {
		t.Fatalf("subscribe to the panel's events: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("subscribe to the panel's events: %s", resp.Status)
	}
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		defer func() { _ = resp.Body.Close() }()
		s := bufio.NewScanner(resp.Body)
		for s.Scan() {
			if s.Text() == "" {
				poke(ch)
			}
		}
	}()
	return ch
}

// awaitIdle waits for workload it running and the one printer and scanner
// available and idle, and returns that status.
func awaitIdle(ctx context.Context, t *testing.T, events <-chan struct{}, d time.Duration) apitypes.Status {
	t.Helper()
	var st apitypes.Status
	await(ctx, t, d, "workload it running with the printer and scanner idle", events, func() (bool, string) {
		code, body := panelDo(ctx, t, http.MethodGet, "/api/v1/status", nil, nil)
		if code != http.StatusOK {
			return false, fmt.Sprintf("status %d %s", code, body)
		}
		st = apitypes.Status{}
		if err := json.Unmarshal(body, &st); err != nil {
			return false, err.Error()
		}
		running := slices.ContainsFunc(st.Workloads, func(w apitypes.StatusWorkload) bool {
			return w.Node == workloadName && w.Phase == "running"
		})
		if len(st.Printers) != 1 || len(st.Scanners) != 1 {
			return false, fmt.Sprintf("phase %s %q, workloads %+v, %d printers, %d scanners", st.Phase, st.Message, st.Workloads, len(st.Printers), len(st.Scanners))
		}
		p, sc := st.Printers[0], st.Scanners[0]
		return running && p.Available && p.State == "idle" && sc.Available && sc.State == "idle",
			fmt.Sprintf("phase %s %q, workloads %+v, printer %v %s %s, scanner %v %s %s", st.Phase, st.Message, st.Workloads,
				p.Available, p.State, p.URI, sc.Available, sc.State, sc.URL)
	})
	return st
}

// panelPrint prints the sample through the panel and waits, on its job
// events, for the job to complete.
func panelPrint(ctx context.Context, t *testing.T, events <-chan struct{}, printer string) {
	t.Helper()
	sample, err := os.ReadFile("../../internal/printing/testdata/sample.pdf")
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	opts, err := mw.CreateFormField("options")
	if err == nil {
		_, err = opts.Write([]byte("{}"))
	}
	if err != nil {
		t.Fatal(err)
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="sample.pdf"`)
	h.Set("Content-Type", "application/pdf")
	file, err := mw.CreatePart(h)
	if err == nil {
		_, err = file.Write(sample)
	}
	if err == nil {
		err = mw.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	code, rsp := panelDo(ctx, t, http.MethodPost, "/api/v1/printers/"+printer+"/print",
		map[string]string{"Content-Type": mw.FormDataContentType()}, &body)
	if code != http.StatusAccepted {
		t.Fatalf("print: %d %s", code, rsp)
	}
	var res apitypes.PrintResult
	if err := json.Unmarshal(rsp, &res); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/printers/" + printer + "/jobs/" + strconv.Itoa(res.Job.ID)
	await(ctx, t, 2*time.Minute, "job "+strconv.Itoa(res.Job.ID)+" completed", events, func() (bool, string) {
		code, b := panelDo(ctx, t, http.MethodGet, path, nil, nil)
		var j apitypes.Job
		if code != http.StatusOK || json.Unmarshal(b, &j) != nil {
			return false, fmt.Sprintf("%d %s", code, b)
		}
		if j.State == "canceled" || j.State == "aborted" {
			t.Fatalf("job %d ended %s: %v", j.ID, j.State, j.Reasons)
		}
		return j.State == "completed", j.State
	})
}

// panelScan scans one platen page through the panel, waits on its scan
// events for the scan to complete and checks the page is a JPEG.
func panelScan(ctx context.Context, t *testing.T, events <-chan struct{}, sc apitypes.StatusScanner) {
	t.Helper()
	caps := sc.Capabilities
	if len(caps.Resolutions) == 0 || len(caps.ColorModes) == 0 {
		t.Fatalf("scanner capabilities %+v", caps)
	}
	set, err := json.Marshal(apitypes.ScanSettings{
		Scanner: sc.ID, Source: "platen", Resolution: slices.Min(caps.Resolutions), ColorMode: caps.ColorModes[0], Format: "jpeg",
	})
	if err != nil {
		t.Fatal(err)
	}
	code, rsp := panelDo(ctx, t, http.MethodPost, "/api/v1/scans", map[string]string{"Content-Type": "application/json"}, bytes.NewReader(set))
	if code != http.StatusAccepted {
		t.Fatalf("scan: %d %s", code, rsp)
	}
	var scan apitypes.Scan
	if err := json.Unmarshal(rsp, &scan); err != nil {
		t.Fatal(err)
	}
	await(ctx, t, 2*time.Minute, "scan "+scan.ID+" completed", events, func() (bool, string) {
		code, b := panelDo(ctx, t, http.MethodGet, "/api/v1/scans/"+scan.ID, nil, nil)
		if code != http.StatusOK || json.Unmarshal(b, &scan) != nil {
			return false, fmt.Sprintf("%d %s", code, b)
		}
		if scan.State == "failed" || scan.State == "canceled" {
			t.Fatalf("scan %s ended %s: %v", scan.ID, scan.State, scan.Error)
		}
		return scan.State == "completed", scan.State
	})
	code, page := panelDo(ctx, t, http.MethodGet, "/api/v1/scans/"+scan.ID+"/pages/1", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("page 1: %d", code)
	}
	if _, err := jpeg.Decode(bytes.NewReader(page)); err != nil {
		t.Fatalf("page 1 is not a JPEG: %v", err)
	}
}

// panelDo sends one request to the panel and returns the status and body.
func panelDo(ctx context.Context, t *testing.T, method, path string, hdr map[string]string, body io.Reader) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, panelURL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req) //nolint:gosec // G704: the test's own panel
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		t.Fatalf("%s %s: read the body: %v", method, path, err)
	}
	return resp.StatusCode, b
}
