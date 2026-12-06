package api

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/ThePhaseless/pagewire/internal/device"
)

const maxReportBody = 1 << 20

// agentReport is POST /internal/v1/agent/report: the agent's report in, the
// desired state out.
func (s *server) agentReport(w http.ResponseWriter, r *http.Request) {
	if !s.agentAuthorized(r) {
		writeProblem(w, http.StatusUnauthorized, "unauthorized", "missing or wrong agent token")
		return
	}
	var rep device.AgentReport
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxReportBody)).Decode(&rep); err != nil {
		writeProblem(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	if rep.ReachAddress == "" {
		// The address the device container reached the panel from.
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			rep.ReachAddress = host
		}
	}
	ds, err := s.d.Agent.Report(r.Context(), rep)
	if err != nil {
		slog.Error("agent report", "err", err)
		writeProblem(w, http.StatusInternalServerError, "internal-error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

// agentAuthorized compares the bearer token in constant time. No report
// handler, or an empty or short configured token, refuses every request.
func (s *server) agentAuthorized(r *http.Request) bool {
	want := s.d.Agent.Token
	if s.d.Agent.Report == nil || len(want) < MinAgentToken {
		return false
	}
	scheme, got, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || got == "" || !strings.EqualFold(scheme, device.TokenScheme) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
