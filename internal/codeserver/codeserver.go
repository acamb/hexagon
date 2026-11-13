// Package codeserver keeps one code-server release on the host, so a session
// can run VS Code in the browser without every image carrying a copy of it.
package codeserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

// DefaultVersion is the code-server release fetched when none is configured.
// Verified to exist and to ship code-server-4.135.0-linux-<arch>/bin/code-server
// and a bundled lib/node, so the container needs no Node of its own.
const DefaultVersion = "4.135.0"

// defaultBaseURL is where code-server publishes its releases.
const defaultBaseURL = "https://github.com/coder/code-server/releases/download"

// defaultLatestURL answers with the release GitHub marks as the latest one. It
// is api.github.com and never the configured GitHub API: code-server is
// published on github.com whatever the server signs in against.
const defaultLatestURL = "https://api.github.com/repos/coder/code-server/releases/latest"

// maxLatestResponse bounds the release description read from GitHub. The
// answer carries every asset of the release, a few dozen, which is well under
// this; anything larger is not the answer being asked for.
const maxLatestResponse = 4 << 20

// ErrUpdateInProgress reports an update asked for while another one is still
// downloading.
var ErrUpdateInProgress = errors.New("a code-server update is already in progress")

// ErrInvalidVersion reports a version that is not a plain release number. The
// version is spliced into a download URL, so anything else is refused rather
// than escaped.
var ErrInvalidVersion = errors.New("not a code-server release version")

// versionPattern is the shape of a code-server release number, as it appears
// in its tags without the leading v.
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// Config is where the release lives and which one to fetch if it is not there.
type Config struct {
	Dir     string // install root: <Dir>/bin/code-server is what runs
	Version string // release to download, without the leading v
	BaseURL string // release download root; empty means the project's own
	// LatestURL answers with the latest release; empty means GitHub's.
	LatestURL string
}

// Status is what the settings page shows about the release on this machine.
type Status struct {
	// Installed is whether Dir holds a usable release.
	Installed bool
	// Version is the installed release, read from its package.json. Empty when
	// nothing is installed, or for a hand-placed release that does not say.
	Version string
	// Updating is the version being downloaded, empty when nothing is.
	Updating string
	// Error is why the last update failed. It is cleared by the next one.
	Error string
}

// Source hands out the directory holding the release.
type Source struct {
	cfg Config
	// mu serialises the moments Dir changes: the first download and the swap at
	// the end of an update. An update's download does not hold it, so a session
	// starting during one is not kept waiting for minutes.
	mu sync.Mutex

	// state guards the two fields below it, which describe the update the
	// settings page polls for.
	state    sync.Mutex
	updating string
	lastErr  string
}

// New builds a Source over cfg.
func New(cfg Config) *Source {
	return &Source{cfg: cfg}
}

// binaryPath is where a usable install's code-server binary lives.
func (s *Source) binaryPath() string {
	return filepath.Join(s.cfg.Dir, "bin", "code-server")
}

// Ensure returns the directory holding a usable code-server, downloading the
// configured release the first time. It is safe to call concurrently.
//
// A directory that already holds an install is never deleted, overwritten or
// version-checked: that is what makes a hand-placed release work on a machine
// with no route to GitHub, and what makes upgrading an explicit act — Update,
// or deleting the directory — rather than something this method would ever do
// on its own.
func (s *Source) Ensure(ctx context.Context) (string, error) {
	if _, err := os.Stat(s.binaryPath()); err == nil {
		return s.cfg.Dir, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Another call may have finished the download while this one waited for
	// the lock, and an update may have been between its two renames.
	if _, err := os.Stat(s.binaryPath()); err == nil {
		return s.cfg.Dir, nil
	}

	version := s.cfg.Version
	if version == "" {
		version = DefaultVersion
	}
	partial := s.cfg.Dir + ".partial"
	if err := s.fetch(ctx, version, partial); err != nil {
		return "", err
	}
	if err := os.Rename(partial, s.cfg.Dir); err != nil {
		return "", fmt.Errorf("code-server: install to %s: %w", s.cfg.Dir, err)
	}
	return s.cfg.Dir, nil
}

// Status reports the installed release and the state of the last update.
func (s *Source) Status() Status {
	status := Status{}
	if _, err := os.Stat(s.binaryPath()); err == nil {
		status.Installed = true
		status.Version = installedVersion(s.cfg.Dir)
	}
	s.state.Lock()
	defer s.state.Unlock()
	status.Updating = s.updating
	status.Error = s.lastErr
	return status
}

// installedVersion reads the release number out of an install's package.json,
// which every code-server release ships at its root. Reading the file rather
// than running `code-server --version` keeps a status request from starting a
// Node process. Empty when the file is missing or says nothing usable.
func installedVersion(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &manifest) != nil || !versionPattern.MatchString(manifest.Version) {
		return ""
	}
	return manifest.Version
}

// Latest asks GitHub for the latest code-server release, without the leading v.
func (s *Source) Latest(ctx context.Context) (string, error) {
	url := s.cfg.LatestURL
	if url == "" {
		url = defaultLatestURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("code-server: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("code-server: ask for the latest release: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Unauthenticated calls share a limit of 60 an hour per address, and
		// running out of it answers 403: the status is what tells the two apart.
		return "", fmt.Errorf("code-server: ask for the latest release: %s", resp.Status)
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxLatestResponse)).Decode(&release); err != nil {
		return "", fmt.Errorf("code-server: read the latest release: %w", err)
	}
	version := strings.TrimPrefix(release.TagName, "v")
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("code-server: the latest release is tagged %q, which is not a version", release.TagName)
	}
	return version, nil
}

// Newer reports whether version a is a later release than b. A b that is not a
// version — an install that does not say which it is — is older than anything.
func Newer(a, b string) bool {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	switch {
	case !okA:
		return false
	case !okB:
		return true
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	if !versionPattern.MatchString(v) {
		return out, false
	}
	for i, part := range strings.Split(v, ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// Begin claims the update for version, so the caller can answer before the
// download starts and a second request is refused rather than run alongside
// it. Every successful Begin must be followed by Update.
func (s *Source) Begin(version string) error {
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("%w: %q", ErrInvalidVersion, version)
	}
	s.state.Lock()
	defer s.state.Unlock()
	if s.updating != "" {
		return ErrUpdateInProgress
	}
	s.updating = version
	s.lastErr = ""
	return nil
}

// Update installs the version claimed by Begin in place of the current release.
//
// The new release is downloaded and extracted beside Dir, then swapped in with
// two renames, so Dir never holds half a release. The release it replaces is
// kept as <Dir>.previous rather than deleted: a running session has the old
// directory bind mounted, and code-server loads its files lazily, so deleting
// them would break every editor already open. A rename leaves those mounts on
// the old files; a session picks up the new release the next time its container
// starts. The one before that is deleted here, which is the price of not
// keeping every release forever: a session left running across two updates
// loses its editor until it is restarted.
func (s *Source) Update(ctx context.Context) error {
	s.state.Lock()
	version := s.updating
	s.state.Unlock()
	if version == "" {
		return errors.New("code-server: update called without Begin")
	}

	err := s.update(ctx, version)

	s.state.Lock()
	defer s.state.Unlock()
	s.updating = ""
	if err != nil {
		s.lastErr = err.Error()
	}
	return err
}

func (s *Source) update(ctx context.Context, version string) error {
	// Not the .partial Ensure uses: the two can run at once on a machine that
	// has nothing installed yet, and must not extract into each other.
	staged := s.cfg.Dir + ".update"
	if err := s.fetch(ctx, version, staged); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	previous := s.cfg.Dir + ".previous"
	if err := os.RemoveAll(previous); err != nil {
		os.RemoveAll(staged)
		return fmt.Errorf("code-server: clear %s: %w", previous, err)
	}
	if err := os.Rename(s.cfg.Dir, previous); err != nil && !errors.Is(err, os.ErrNotExist) {
		os.RemoveAll(staged)
		return fmt.Errorf("code-server: move the current release aside: %w", err)
	}
	if err := os.Rename(staged, s.cfg.Dir); err != nil {
		// Put the old release back, so a failed swap leaves what was there
		// rather than nothing.
		os.Rename(previous, s.cfg.Dir)
		os.RemoveAll(staged)
		return fmt.Errorf("code-server: install to %s: %w", s.cfg.Dir, err)
	}
	return nil
}

// releaseArch maps the Go architecture to the one code-server's release names
// use. Anything else is not published, so it is an error naming what was
// asked for rather than a guess.
func releaseArch() (string, error) {
	switch runtime.GOARCH {
	case "amd64", "arm64":
		return runtime.GOARCH, nil
	default:
		return "", fmt.Errorf("code-server: no release published for %s", runtime.GOARCH)
	}
}

// fetch downloads version and extracts it into dest, which it empties first.
// It returns only once dest holds a usable release; the caller renames it into
// place, so a download that is killed midway never leaves a half-extracted tree
// that Ensure would mistake for an install.
func (s *Source) fetch(ctx context.Context, version, dest string) error {
	if _, err := exec.LookPath("tar"); err != nil {
		return fmt.Errorf("code-server: tar is required to extract the release: %w", err)
	}
	arch, err := releaseArch()
	if err != nil {
		return err
	}
	baseURL := s.cfg.BaseURL
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	url := fmt.Sprintf("%s/v%s/code-server-%s-linux-%s.tar.gz", baseURL, version, version, arch)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("code-server: build request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("code-server: download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("code-server: download %s: %s", url, resp.Status)
	}

	if err := os.RemoveAll(dest); err != nil {
		return fmt.Errorf("code-server: clear %s: %w", dest, err)
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return fmt.Errorf("code-server: create %s: %w", dest, err)
	}

	cmd := exec.CommandContext(ctx, "tar", "-xz", "--strip-components=1", "-C", dest)
	cmd.Stdin = resp.Body
	if output, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(dest)
		return fmt.Errorf("code-server: extract release: %w: %s", err, output)
	}

	binary := filepath.Join(dest, "bin", "code-server")
	if _, err := os.Stat(binary); err != nil {
		os.RemoveAll(dest)
		return fmt.Errorf("code-server: extracted release has no %s: %w", binary, err)
	}
	return nil
}
