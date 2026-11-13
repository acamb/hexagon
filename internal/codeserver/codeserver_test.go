package codeserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// releaseTarball builds a minimal code-server release: bin/code-server and the
// package.json that names its version, wrapped in the top-level directory the
// real release ships so --strip-components=1 has something to strip.
func releaseTarball(t *testing.T, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	root := "code-server-" + version + "-linux-amd64/"
	for _, file := range []struct {
		name string
		mode int64
		body string
	}{
		{"bin/code-server", 0o755, "#!/bin/sh\necho code-server\n"},
		{"package.json", 0o644, `{"name":"code-server","version":"` + version + `"}`},
	} {
		if err := tw.WriteHeader(&tar.Header{
			Name: root + file.name,
			Mode: file.mode,
			Size: int64(len(file.body)),
		}); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(file.body)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip writer: %v", err)
	}
	return buf.Bytes()
}

func TestEnsureDownloadsAndExtractsOnce(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar is not on PATH")
	}

	tarball := releaseTarball(t, "4.135.0")
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Write(tarball)
	}))
	defer server.Close()

	dir := filepath.Join(t.TempDir(), "code-server")
	src := New(Config{Dir: dir, Version: "4.135.0", BaseURL: server.URL})

	got, err := src.Ensure(context.Background())
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got != dir {
		t.Errorf("Ensure returned %q, want %q", got, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "bin", "code-server")); err != nil {
		t.Errorf("the release was not extracted: %v", err)
	}
	if requests != 1 {
		t.Fatalf("made %d requests, want 1", requests)
	}

	// An install that is already there is never touched again: no second
	// request, and calling Ensure again just reports the same directory.
	got, err = src.Ensure(context.Background())
	if err != nil {
		t.Fatalf("Ensure again: %v", err)
	}
	if got != dir {
		t.Errorf("Ensure again returned %q, want %q", got, dir)
	}
	if requests != 1 {
		t.Errorf("made %d requests on a second Ensure, want still 1", requests)
	}
}

func TestEnsureRejectsANonOKResponse(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar is not on PATH")
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	dir := filepath.Join(t.TempDir(), "code-server")
	src := New(Config{Dir: dir, Version: "4.135.0", BaseURL: server.URL})

	if _, err := src.Ensure(context.Background()); err == nil {
		t.Fatal("Ensure did not report the failed download")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("a failed download left a directory an Ensure would accept")
	}
}

// releaseServer serves a release tarball for every version asked for, the way
// GitHub's download URLs do.
func releaseServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /v<version>/code-server-<version>-linux-<arch>.tar.gz
		version := strings.TrimPrefix(strings.Split(r.URL.Path, "/")[1], "v")
		w.Write(releaseTarball(t, version))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestUpdateReplacesTheReleaseAndKeepsThePreviousOne(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar is not on PATH")
	}
	server := releaseServer(t)
	dir := filepath.Join(t.TempDir(), "code-server")
	src := New(Config{Dir: dir, Version: "4.135.0", BaseURL: server.URL})

	if _, err := src.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := src.Status(); !got.Installed || got.Version != "4.135.0" {
		t.Fatalf("status before the update = %+v, want 4.135.0 installed", got)
	}

	if err := src.Begin("4.136.0"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if got := src.Status().Updating; got != "4.136.0" {
		t.Errorf("updating = %q, want 4.136.0 while the update is claimed", got)
	}
	if err := src.Update(context.Background()); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got := src.Status()
	if !got.Installed || got.Version != "4.136.0" || got.Updating != "" || got.Error != "" {
		t.Errorf("status after the update = %+v, want 4.136.0 installed and nothing in progress", got)
	}
	// Running sessions have the old directory mounted, so it must survive.
	if v := installedVersion(dir + ".previous"); v != "4.135.0" {
		t.Errorf("previous release = %q, want 4.135.0 kept for the sessions still using it", v)
	}
	if _, err := os.Stat(dir + ".update"); !os.IsNotExist(err) {
		t.Errorf("the staging directory was left behind: %v", err)
	}

	// A second update discards the release two steps back, not the one the
	// last update replaced.
	if err := src.Begin("4.137.0"); err != nil {
		t.Fatalf("Begin again: %v", err)
	}
	if err := src.Update(context.Background()); err != nil {
		t.Fatalf("Update again: %v", err)
	}
	if v := installedVersion(dir + ".previous"); v != "4.136.0" {
		t.Errorf("previous release = %q, want 4.136.0", v)
	}
}

func TestBeginRefusesASecondUpdateAndAnInvalidVersion(t *testing.T) {
	src := New(Config{Dir: filepath.Join(t.TempDir(), "code-server")})

	if err := src.Begin("../../evil"); !errors.Is(err, ErrInvalidVersion) {
		t.Errorf("Begin with a path = %v, want ErrInvalidVersion", err)
	}
	if err := src.Begin("4.136.0"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := src.Begin("4.137.0"); !errors.Is(err, ErrUpdateInProgress) {
		t.Errorf("second Begin = %v, want ErrUpdateInProgress", err)
	}
}

func TestAFailedUpdateLeavesTheCurrentReleaseAndReportsWhy(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar is not on PATH")
	}
	var failing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Write(releaseTarball(t, "4.135.0"))
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "code-server")
	src := New(Config{Dir: dir, Version: "4.135.0", BaseURL: server.URL})
	if _, err := src.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	failing.Store(true)
	if err := src.Begin("4.136.0"); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := src.Update(context.Background()); err == nil {
		t.Fatal("Update did not report the failed download")
	}

	got := src.Status()
	if got.Version != "4.135.0" {
		t.Errorf("version = %q, want 4.135.0 still installed after a failed update", got.Version)
	}
	if got.Error == "" || got.Updating != "" {
		t.Errorf("status = %+v, want the failure reported and nothing in progress", got)
	}

	// The next attempt starts with a clean slate.
	if err := src.Begin("4.136.0"); err != nil {
		t.Fatalf("Begin after a failure: %v", err)
	}
	if got := src.Status().Error; got != "" {
		t.Errorf("error = %q, want it cleared by the next attempt", got)
	}
}

func TestLatestReadsTheTagOfTheLatestRelease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"tag_name":"v4.140.1","name":"v4.140.1"}`))
	}))
	defer server.Close()
	src := New(Config{Dir: t.TempDir(), LatestURL: server.URL})

	got, err := src.Latest(context.Background())
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got != "4.140.1" {
		t.Errorf("latest = %q, want 4.140.1 without the leading v", got)
	}
}

func TestNewerComparesReleaseNumbersNumerically(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"4.136.0", "4.135.0", true},
		{"4.135.0", "4.135.0", false},
		{"4.99.0", "4.100.0", false},
		{"5.0.0", "4.200.9", true},
		{"4.136.0", "", true},
		{"", "4.135.0", false},
	} {
		if got := Newer(tc.a, tc.b); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
