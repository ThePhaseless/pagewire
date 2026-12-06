package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ThePhaseless/pagewire/internal/device"
)

// testToken is a valid agent token (MinAgentToken characters).
const testToken = "0123456789abcdef0123456789abcdef"

func agentEnv(t *testing.T, token string) (*testEnv, *[]device.AgentReport) {
	t.Helper()
	var got []device.AgentReport
	e := newEnv(t, func(d *Deps) {
		d.Agent = Agent{
			Token: token,
			Report: func(_ context.Context, r device.AgentReport) (device.DesiredState, error) {
				got = append(got, r)
				return device.DesiredState{Hash: "h"}, nil
			},
		}
	})
	return e, &got
}

func report(e *testEnv, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(e.t.Context(), "POST", device.AgentReportPath, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	e.internal.ServeHTTP(rec, req)
	return rec
}

func TestAgentReportAuth(t *testing.T) {
	body := `{"podUid":"p1","workload":"n1"}`
	short := testToken[:MinAgentToken-1]
	for name, tc := range map[string]struct {
		token string
		auth  string
	}{
		"no token":     {"", "Bearer "},
		"short token":  {short, "Bearer " + short},
		"wrong token":  {testToken, "Bearer wrong"},
		"no header":    {testToken, ""},
		"wrong scheme": {testToken, "Basic " + testToken},
	} {
		t.Run(name, func(t *testing.T) {
			e, got := agentEnv(t, tc.token)
			wantProblem(t, report(e, tc.auth, body), 401, "unauthorized")
			if len(*got) != 0 {
				t.Fatal("report reached the controller")
			}
		})
	}
}

func TestAgentReport(t *testing.T) {
	e, got := agentEnv(t, testToken)
	rec := report(e, "Bearer "+testToken, `{"podUid":"p1","workload":"n1","attached":[{"vendorId":"03f0","productId":"2754","bus":1,"address":4}]}`)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// DesiredState goes through encodeJSON: Browse is [] even when nil.
	if !strings.Contains(rec.Body.String(), `"browse":[]`) || !strings.Contains(rec.Body.String(), `"hash":"h"`) {
		t.Fatalf("body %s", rec.Body)
	}
	if len(*got) != 1 || (*got)[0].PodUID != "p1" || (*got)[0].Workload != "n1" || len((*got)[0].Attached) != 1 {
		t.Fatalf("reports %+v", *got)
	}
	// httptest's RemoteAddr is 192.0.2.1:1234: an empty ReachAddress takes its host.
	if (*got)[0].ReachAddress != "192.0.2.1" {
		t.Fatalf("reach address %q, want 192.0.2.1", (*got)[0].ReachAddress)
	}
	report(e, "Bearer "+testToken, `{"workload":"n1","reachAddress":"198.51.100.4"}`)
	if len(*got) != 2 || (*got)[1].ReachAddress != "198.51.100.4" {
		t.Fatalf("a reported reach address was replaced: %+v", *got)
	}
	wantProblem(t, report(e, "Bearer "+testToken, `{"podUid":`), 400, "bad-request")
}

func TestAgentEndpointNotPublic(t *testing.T) {
	e, _ := agentEnv(t, testToken)
	rec := e.do("POST", device.AgentReportPath, strings.NewReader(`{}`), "Authorization", "Bearer "+testToken)
	if rec.Code == 200 {
		t.Fatal("agent endpoint served on the public handler")
	}
}
