package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/andrea/hexagon/internal/codeserver"
)

// maxVSCodeUpdateRequestBody bounds the update request, which names one
// version number.
const maxVSCodeUpdateRequestBody = 1 << 10

// vscodeLatestTimeout bounds the question to GitHub. It is one small JSON
// answer, and the page is waiting on it with a spinner.
const vscodeLatestTimeout = 15 * time.Second

// vscodeUpdateTimeout bounds an update in the background. A release is around
// a hundred megabytes; this leaves room for a slow line without letting a
// stalled download hold the update open, and refuse the next one, forever.
const vscodeUpdateTimeout = 20 * time.Minute

// vscodeReleaseResponse is the code-server release on this machine.
type vscodeReleaseResponse struct {
	Installed bool `json:"installed"`
	// Version is empty for a hand-placed release that does not say which it is.
	Version string `json:"version"`
	// Updating is the version being downloaded, empty when nothing is.
	Updating string `json:"updating"`
	// Error is why the last update failed, until the next one starts.
	Error string `json:"error"`
	// Latest and UpdateAvailable are filled only by the check, which is the
	// one request that asks GitHub.
	Latest          string `json:"latest,omitempty"`
	UpdateAvailable bool   `json:"updateAvailable"`
}

func newVSCodeReleaseResponse(status codeserver.Status) vscodeReleaseResponse {
	return vscodeReleaseResponse{
		Installed: status.Installed,
		Version:   status.Version,
		Updating:  status.Updating,
		Error:     status.Error,
	}
}

type vscodeUpdateRequest struct {
	Version string `json:"version"`
}

// requireVSCodeRelease answers 503 when the server was built without a release
// to manage, which only a test does.
func (s *Server) requireVSCodeRelease(w http.ResponseWriter) bool {
	if s.vscode == nil {
		writeError(w, http.StatusServiceUnavailable, "this server does not manage a code-server release")
		return false
	}
	return true
}

// handleVSCodeReleaseStatus reports the installed release and any update in
// progress. It is what the page polls while an update runs, so it never asks
// GitHub anything.
func (s *Server) handleVSCodeReleaseStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireVSCodeRelease(w) {
		return
	}
	writeJSON(w, http.StatusOK, newVSCodeReleaseResponse(s.vscode.Status()))
}

// handleCheckVSCodeRelease asks GitHub for the latest release and compares it
// with the installed one.
func (s *Server) handleCheckVSCodeRelease(w http.ResponseWriter, r *http.Request) {
	if !s.requireVSCodeRelease(w) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), vscodeLatestTimeout)
	defer cancel()
	latest, err := s.vscode.Latest(ctx)
	if err != nil {
		s.log.Warn("check for a code-server release", "err", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	resp := newVSCodeReleaseResponse(s.vscode.Status())
	resp.Latest = latest
	// Nothing installed counts too: the button then installs the latest
	// rather than the configured version the first session would have fetched.
	resp.UpdateAvailable = codeserver.Newer(latest, resp.Version)
	writeJSON(w, http.StatusOK, resp)
}

// handleUpdateVSCodeRelease starts replacing the installed release with the
// version asked for, and answers 202 at once: a download of this size outlives
// any request, so the page polls the status instead.
//
// The version comes from the caller, normally the latest the check reported,
// rather than being looked up again here. That makes the update install what
// the page showed, not whatever GitHub happens to call latest a minute later.
func (s *Server) handleUpdateVSCodeRelease(w http.ResponseWriter, r *http.Request) {
	if !s.requireVSCodeRelease(w) {
		return
	}
	var req vscodeUpdateRequest
	if err := decodeJSON(w, r, maxVSCodeUpdateRequestBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	switch err := s.vscode.Begin(req.Version); {
	case errors.Is(err, codeserver.ErrInvalidVersion):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, codeserver.ErrUpdateInProgress):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		s.log.Error("begin a code-server update", "err", err)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.log.Info("code-server update started", "version", req.Version)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), vscodeUpdateTimeout)
		defer cancel()
		if err := s.vscode.Update(ctx); err != nil {
			s.log.Error("update code-server", "version", req.Version, "err", err)
			return
		}
		s.log.Info("code-server updated", "version", req.Version)
	}()

	writeJSON(w, http.StatusAccepted, newVSCodeReleaseResponse(s.vscode.Status()))
}
