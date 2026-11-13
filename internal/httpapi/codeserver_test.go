package httpapi

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

// waitForVSCodeUpdate polls the release status until no update is in progress.
func (e *testEnv) waitForVSCodeUpdate() vscodeReleaseResponse {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var status vscodeReleaseResponse
	for time.Now().Before(deadline) {
		e.decode(e.do(http.MethodGet, "/api/settings/vscode", nil), &status)
		if status.Updating == "" {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("the code-server update is still running: %+v", status)
	return status
}

func TestCodeServerReleaseRoutesNeedASession(t *testing.T) {
	env := newTestEnv(t, "alice")

	for _, call := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/settings/vscode", ""},
		{http.MethodGet, "/api/settings/vscode/latest", ""},
		{http.MethodPost, "/api/settings/vscode/update", `{"version": "4.136.0"}`},
	} {
		resp := env.sendJSON(call.method, call.path, call.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s = %d, want 401 without a session", call.method, call.path, resp.StatusCode)
		}
	}
	if got := env.vscodeRelease.Status().Updating; got != "" {
		t.Errorf("updating = %q, want no update started by an anonymous request", got)
	}
}

func TestCheckingForACodeServerReleaseReportsANewerOne(t *testing.T) {
	env := newTestEnv(t, "alice")
	env.signIn()
	env.vscodeRelease.latest = "4.136.0"

	var status vscodeReleaseResponse
	resp := env.do(http.MethodGet, "/api/settings/vscode/latest", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("check = %d, want 200", resp.StatusCode)
	}
	env.decode(resp, &status)
	if status.Version != "4.135.0" || status.Latest != "4.136.0" || !status.UpdateAvailable {
		t.Errorf("check = %+v, want 4.135.0 installed and 4.136.0 available", status)
	}
}

func TestCheckingForACodeServerReleaseOnTheLatestOneOffersNothing(t *testing.T) {
	env := newTestEnv(t, "alice")
	env.signIn()

	var status vscodeReleaseResponse
	env.decode(env.do(http.MethodGet, "/api/settings/vscode/latest", nil), &status)
	if status.UpdateAvailable {
		t.Errorf("check = %+v, want no update offered on the latest release", status)
	}
}

func TestCheckingForACodeServerReleaseReportsGitHubFailing(t *testing.T) {
	env := newTestEnv(t, "alice")
	env.signIn()
	env.vscodeRelease.latestErr = errors.New("403 Forbidden")

	resp := env.do(http.MethodGet, "/api/settings/vscode/latest", nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("check = %d, want 502 when GitHub does not answer", resp.StatusCode)
	}
}

func TestUpdatingCodeServerRunsInTheBackgroundAndRefusesASecondUpdate(t *testing.T) {
	env := newTestEnv(t, "alice")
	env.signIn()
	release := make(chan struct{})
	env.vscodeRelease.release = release

	resp := env.postJSON("/api/settings/vscode/update", `{"version": "4.136.0"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("update = %d, want 202", resp.StatusCode)
	}
	var status vscodeReleaseResponse
	env.decode(resp, &status)
	if status.Updating != "4.136.0" {
		t.Errorf("updating = %q, want 4.136.0 reported at once", status.Updating)
	}

	if resp := env.postJSON("/api/settings/vscode/update", `{"version": "4.137.0"}`); resp.StatusCode != http.StatusConflict {
		t.Errorf("second update = %d, want 409 while the first is running", resp.StatusCode)
	}

	close(release)
	status = env.waitForVSCodeUpdate()
	if status.Version != "4.136.0" || status.Error != "" {
		t.Errorf("status after the update = %+v, want 4.136.0 installed", status)
	}
}

func TestAFailedCodeServerUpdateIsReportedInTheStatus(t *testing.T) {
	env := newTestEnv(t, "alice")
	env.signIn()
	env.vscodeRelease.updateErr = errors.New("download: 404 Not Found")

	if resp := env.postJSON("/api/settings/vscode/update", `{"version": "4.136.0"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("update = %d, want 202", resp.StatusCode)
	}
	status := env.waitForVSCodeUpdate()
	if status.Version != "4.135.0" || status.Error == "" {
		t.Errorf("status = %+v, want 4.135.0 still installed and the failure reported", status)
	}
}

func TestUpdatingCodeServerRefusesSomethingThatIsNotAVersion(t *testing.T) {
	env := newTestEnv(t, "alice")
	env.signIn()

	resp := env.postJSON("/api/settings/vscode/update", `{"version": "../latest"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("update = %d, want 400", resp.StatusCode)
	}
}
