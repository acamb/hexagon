package httpapi

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/andrea/hexagon/internal/dockerx"
	"github.com/andrea/hexagon/internal/provider"
	"github.com/andrea/hexagon/internal/session"
	"github.com/andrea/hexagon/internal/store"
)

// maxSessionRequestBody bounds a create request. It carries a few short
// strings, nothing more.
const maxSessionRequestBody = 8 << 10

type sessionResponse struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Provider is the account the session is attached to, empty when it is
	// attached to none. RepoFullName and Branch are empty together, for a
	// session that started on an empty workspace rather than on a clone.
	Provider     string `json:"provider"`
	RepoFullName string `json:"repoFullName"`
	Branch       string `json:"branch"`
	// CloneDepth is how much history the clone was made with, zero being all of
	// it. Reported but never updated: the clone happened once.
	CloneDepth int    `json:"cloneDepth"`
	ImageID    string `json:"imageId"`
	ImageRef   string `json:"imageRef"`
	// RepoDir is the directory mounted at /workspace, clone or not.
	RepoDir    string `json:"repoDir"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	AutoClaude bool   `json:"autoClaude"`
	// PropagateToken is reported but never updated: the container carries the
	// environment it was created with.
	PropagateToken bool `json:"propagateToken"`
	// VSCode is reported but never updated: the mount and the port binding are
	// the container, and there is no way to add them to one that exists.
	VSCode bool `json:"vscode"`
	// Ports pairs each container port the session publishes with the host port
	// Docker gave it. Unlike VSCode above these can be changed, but only while
	// the session is stopped and only by rebuilding its container — see
	// handleUpdateSessionPorts.
	Ports []sessionPort `json:"ports"`
	// PortAddress is the host interface those ports are bound to, "127.0.0.1"
	// for a session that named none. It is reported separately as well as on
	// each port because the UI has to warn about it whether or not anything is
	// running yet.
	PortAddress string `json:"portAddress"`
	// PortHost is the host a browser reaches those ports on, which is not
	// always PortAddress: see linkHost. Empty leaves the browser to use the
	// host it reached Hexagon on.
	PortHost string `json:"portHost"`
	// Compose is whether this session is a project rather than a single
	// container, which is a property of the image it came from.
	Compose bool `json:"compose"`
	// ClaudeAccountID names which Claude account this session's container
	// authenticates with, empty when it resolves dynamically — the user's
	// default account, or the server's own configuration. Editable while the
	// session is stopped, in the shape of PortAddress above: see
	// handleUpdateSessionClaudeAccount.
	ClaudeAccountID string    `json:"claudeAccountId"`
	CreatedAt       time.Time `json:"createdAt"`
}

// sessionPort is one published port. Host is absent while the session is not
// running, because that is the truth: there is no binding to report until the
// container is up, and Docker picks a new one every time it starts.
type sessionPort struct {
	Container int `json:"container"`
	Host      int `json:"host,omitempty"`
}

// newSessionResponse describes a session. portHost is the port host setting in
// force, which decides where the links to its published ports point.
func newSessionResponse(s *store.Session, hostPorts map[int]int, portHost string) sessionResponse {
	ports := make([]sessionPort, 0, len(s.Ports))
	for _, container := range s.Ports {
		ports = append(ports, sessionPort{Container: container, Host: hostPorts[container]})
	}
	// The stored empty string is loopback; the wire says so rather than making
	// every client repeat the rule.
	address := s.PortAddress
	if address == "" {
		address = "127.0.0.1"
	}
	return sessionResponse{
		ID:              s.ID,
		Title:           s.Title,
		Provider:        s.Provider,
		RepoFullName:    s.RepoFullName,
		Branch:          s.Branch,
		CloneDepth:      s.CloneDepth,
		ImageID:         s.ImageID,
		ImageRef:        s.ImageRef,
		RepoDir:         s.RepoDir,
		Status:          s.Status,
		Error:           s.Error,
		AutoClaude:      s.AutoClaude,
		PropagateToken:  s.PropagateToken,
		VSCode:          s.VSCode,
		Ports:           ports,
		PortAddress:     address,
		PortHost:        linkHost(address, portHost),
		Compose:         s.Compose,
		ClaudeAccountID: s.ClaudeAccountID,
		CreatedAt:       s.CreatedAt,
	}
}

// handleListSessions returns the caller's sessions, reconciled against Docker.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.store.ListSessions(r.Context(), s.user(r).ID)
	if err != nil {
		s.log.Error("list sessions", "err", err)
		writeError(w, http.StatusInternalServerError, "cannot list sessions")
		return
	}
	s.sessions.RefreshAll(r.Context(), sessions)

	out := make([]sessionResponse, 0, len(sessions))
	for _, session := range sessions {
		out = append(out, newSessionResponse(session, s.sessions.PublishedPorts(r.Context(), session), s.currentPortHost()))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetSession describes one session. The terminal view reads it to decide
// whether to open a socket at all.
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}
	s.writeSession(w, r, http.StatusOK, s.sessions.Refresh(r.Context(), found))
}

// writeSession answers with one session, looking its published ports up as it
// goes. They are never stored: Docker picks a new host port every time a
// container starts.
func (s *Server) writeSession(w http.ResponseWriter, r *http.Request, status int, found *store.Session) {
	writeJSON(w, status, newSessionResponse(found, s.sessions.PublishedPorts(r.Context(), found), s.currentPortHost()))
}

// linkHost is where a browser reaches the ports a session publishes on address.
//
// A port bound to one address is reached on that address. One bound to every
// interface names nowhere a browser can go — 0.0.0.0 is not a destination — so
// it is reached on the configured port host, and with none configured on
// nothing at all: the page then falls back to the host it reached Hexagon on.
// That fallback is right only when Hexagon and its sessions answer on the same
// name, and a proxy on another machine is exactly the deployment where they do
// not, which is what the setting is for.
func linkHost(address, configured string) string {
	if ip := net.ParseIP(address); ip != nil && ip.IsUnspecified() {
		return configured
	}
	return address
}

// setPortHost puts a port host in force. It is held apart from cfg, and applied
// by a save without a restart, because nothing is built from it: it is read
// each time a session is described, and the session page polls.
func (s *Server) setPortHost(host string) {
	s.portHost.Store(&host)
}

// currentPortHost reports the port host in force.
func (s *Server) currentPortHost() string {
	return *s.portHost.Load()
}

// sessionDefaultsResponse is what the session forms propose before anything has
// been chosen in them.
type sessionDefaultsResponse struct {
	// PortAddress is the address the ports dialogs offer to publish on: see
	// proposedPortAddress.
	PortAddress string `json:"portAddress"`
}

// handleGetSessionDefaults answers the new-session dialog and the ports dialog
// with what they should propose. It is asked rather than written into the page
// because it follows the port host setting, which a save changes at once.
func (s *Server) handleGetSessionDefaults(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, sessionDefaultsResponse{
		PortAddress: proposedPortAddress(s.currentPortHost()),
	})
}

// proposedPortAddress is the address published ports are offered on.
//
// A port host that is an address is the interface browsers already reach this
// machine on, so binding that one alone serves them just as well as every
// interface does, and keeps the ports off the others — a second network, a VPN.
// A name cannot be bound, and is not resolved here for the reason checkPorts
// refuses one, so a port host that is a name proposes what no port host does:
// every interface, because a session's ports are wanted from another machine.
func proposedPortAddress(portHost string) string {
	if net.ParseIP(portHost) != nil {
		return portHost
	}
	return "0.0.0.0"
}

type createSessionRequest struct {
	// Provider is which connected account the repository comes from. An empty
	// one matches on name alone, across every account.
	//
	// Without a repository it means something else, because there is no
	// repository to have come from anywhere: it names the account whose
	// credentials the session gets, and empty means none.
	Provider string `json:"provider"`
	// RepoFullName is optional. A request without it creates a session on an
	// empty workspace rather than on a clone.
	RepoFullName string `json:"repoFullName"`
	Branch       string `json:"branch"`
	// CloneDepth truncates the clone's history to that many commits. Absent and
	// zero both mean the whole history, so this is a plain int where the flags
	// below are pointers: their default differs from their zero value and this
	// one does not. Ignored without a repository, which is not cloned at all.
	CloneDepth int    `json:"cloneDepth"`
	ImageID    string `json:"imageId"`
	Title      string `json:"title"`
	// AutoClaude is a pointer so that a client which has never heard of it gets
	// the default — Claude Code started for them — rather than a bare shell.
	AutoClaude *bool `json:"autoClaude"`
	// PropagateToken hands the account's credentials to the container. A
	// pointer for the same reason, and defaulting to on: Hexagon is for running
	// an agent that commits and pushes, and the switch is for the session where
	// that is not wanted. It is only settable here — see handleUpdateSession.
	PropagateToken *bool `json:"propagateToken"`
	// VSCode asks for the container to publish code-server and have the
	// release bind mounted. Unlike the two flags above it defaults to off: it
	// costs a mount and a published port, and a session that never opens the
	// editor should carry neither. Only settable here — the mount and the port
	// binding are the container, and there is no way to add them afterwards.
	VSCode *bool `json:"vscode"`
	// Ports are container ports to publish, with the host side left to Docker.
	// A container keeps the bindings it was created with, so changing them
	// later means building another one: PUT /api/sessions/{id}/ports does that,
	// and only while the session is stopped.
	Ports []int `json:"ports"`
	// PortAddress is the host interface they bind. Absent means loopback, which
	// exposes nothing beyond this machine — the browser proposes 0.0.0.0 with a
	// warning attached, but a client that says nothing gets the closed answer.
	PortAddress string `json:"portAddress"`
	// ClaudeAccountID names which Claude account the container authenticates
	// with. Empty resolves to the user's default account, or, absent one, to
	// the server's own configuration. Only settable here — see
	// handleUpdateSessionClaudeAccount for changing it once the session exists.
	ClaudeAccountID string `json:"claudeAccountId"`
}

// handleCreateSession starts provisioning a session and returns straight away;
// the work happens in the background and shows up as the session's status.
func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if err := decodeJSON(w, r, maxSessionRequestBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.ImageID) == "" {
		writeError(w, http.StatusBadRequest, "an image is required")
		return
	}
	if req.CloneDepth < 0 {
		writeError(w, http.StatusBadRequest, "a clone depth cannot be negative")
		return
	}

	// Before anything is provisioned: a session is a container, a clone on disk
	// and a workspace directory, and refusing after any of that exists would
	// leave the mess behind.
	switch live, err := s.store.CountSessions(r.Context(), s.user(r).ID); {
	case err != nil:
		s.log.Error("count sessions", "err", err)
		writeError(w, http.StatusInternalServerError, "cannot create session")
		return
	case live >= s.cfg.MaxSessionsPerUser:
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
			"at most %d sessions at a time: delete one first", s.cfg.MaxSessionsPerUser))
		return
	}

	if err := s.docker.Ping(r.Context()); err != nil {
		s.log.Error("docker unreachable", "err", err)
		writeError(w, http.StatusServiceUnavailable, "docker is unreachable")
		return
	}

	create := session.CreateRequest{
		Title:           req.Title,
		ImageID:         req.ImageID,
		AutoClaude:      req.AutoClaude == nil || *req.AutoClaude,
		PropagateToken:  req.PropagateToken == nil || *req.PropagateToken,
		VSCode:          req.VSCode != nil && *req.VSCode,
		Ports:           req.Ports,
		PortAddress:     strings.TrimSpace(req.PortAddress),
		ClaudeAccountID: strings.TrimSpace(req.ClaudeAccountID),
	}
	if fullName := strings.TrimSpace(req.RepoFullName); fullName != "" {
		// The clone URL is never taken from the request: it is looked up in the
		// caller's own accounts, so a session can only ever clone something
		// they actually have.
		repo, ok := s.resolveRepo(w, r, provider.Kind(req.Provider), fullName)
		if !ok {
			return
		}
		branch := strings.TrimSpace(req.Branch)
		if branch == "" {
			branch = repo.DefaultBranch
		}
		create.Provider, create.RepoFullName = repo.Provider, repo.FullName
		create.RepoCloneURL, create.Branch = repo.CloneURL, branch
		// Only here: a session without a repository never reaches a clone, and
		// a depth stored against one would describe nothing.
		create.CloneDepth = req.CloneDepth
	} else {
		kind := provider.Kind(strings.TrimSpace(req.Provider))
		switch {
		case kind == "" || !create.PropagateToken:
			// Nothing to propagate. The account is left off the session rather
			// than recorded as an attachment it does not have.
			create.Provider, create.PropagateToken = "", false
		case !s.requireConnectedAccount(w, r, kind):
			return
		default:
			create.Provider = kind
		}
	}

	created, err := s.sessions.Create(r.Context(), s.user(r), create)
	switch {
	case errors.Is(err, session.ErrImageNotFound):
		writeError(w, http.StatusBadRequest, "no such image")
		return
	case errors.Is(err, session.ErrImageNotReady):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.Is(err, session.ErrVSCodeUnavailable):
		writeError(w, http.StatusServiceUnavailable, "the VS Code integration is not available on this server")
		return
	case errors.Is(err, session.ErrComposeUnavailable):
		writeError(w, http.StatusServiceUnavailable, "this server has no docker compose to run a project with")
		return
	case errors.Is(err, session.ErrInvalidPorts):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, session.ErrClaudeAccountNotFound):
		writeError(w, http.StatusBadRequest, "no such claude account")
		return
	case err != nil:
		s.log.Error("create session", "repo", create.RepoFullName, "err", err)
		writeError(w, http.StatusInternalServerError, "cannot create session")
		return
	}

	s.log.Info("session created", "session", created.ID,
		"repo", created.RepoFullName, "branch", created.Branch, "provider", created.Provider)
	s.writeSession(w, r, http.StatusAccepted, created)
}

// requireConnectedAccount reports whether the caller has that account, and
// answers the request itself when they do not. A session created without a
// repository names its provider directly, so this is the only thing standing
// between a request and a session that would fail to provision with a message
// about unsealing a credential that was never there.
func (s *Server) requireConnectedAccount(w http.ResponseWriter, r *http.Request, kind provider.Kind) bool {
	if _, err := s.providers.Get(kind); err != nil {
		writeError(w, http.StatusBadRequest, "no such provider")
		return false
	}
	_, err := s.store.ProviderAccount(r.Context(), s.user(r).ID, string(kind))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusBadRequest, fmt.Sprintf("your %s account is not connected", kind))
		return false
	case err != nil:
		s.log.Error("read provider account", "provider", kind, "err", err)
		writeError(w, http.StatusInternalServerError, "cannot read your accounts")
		return false
	}
	return true
}

// resolveRepo finds a repository in the caller's own listing, which is what
// makes the clone URL trustworthy: it comes from the provider, not the browser.
func (s *Server) resolveRepo(w http.ResponseWriter, r *http.Request, kind provider.Kind, fullName string) (provider.Repo, bool) {
	user := s.user(r)

	repo, err := s.repos.Find(r.Context(), user.ID, kind, fullName)
	switch {
	case errors.Is(err, provider.ErrRepoNotFound):
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%q is not a repository in your connected accounts", fullName))
		return provider.Repo{}, false
	case errors.Is(err, provider.ErrUnauthorized):
		// 401 is what the SPA turns into a redirect to the login, which is the
		// right move when the rejected account is the GitHub one it signed in
		// with.
		writeError(w, http.StatusUnauthorized, "your access to that account expired, connect it again")
		return provider.Repo{}, false
	case err != nil:
		s.log.Error("resolve repository", "login", user.GitHubLogin, "repo", fullName, "err", err)
		writeError(w, http.StatusBadGateway, "cannot reach the provider")
		return provider.Repo{}, false
	}
	return repo, true
}

type updateSessionRequest struct {
	AutoClaude *bool `json:"autoClaude"`
}

// handleUpdateSession changes a session's settings. Only autoClaude so far, and
// it takes effect the next time the container starts: the tmux session that is
// already running was created with, or without, Claude Code as its command.
//
// propagateToken is deliberately not here. It is part of the container's
// environment, which Docker cannot change once the container exists, so the
// only honest way to flip it would be to build another container — a lifecycle
// operation, not a settings change. That is exactly why the published ports,
// which have the same problem, have a route of their own instead of a field
// here: see handleUpdateSessionPorts.
func (s *Server) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}

	var req updateSessionRequest
	if err := decodeJSON(w, r, maxSessionRequestBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if req.AutoClaude == nil {
		writeError(w, http.StatusBadRequest, "nothing to update")
		return
	}

	if err := s.store.SetSessionAutoClaude(r.Context(), found.UserID, found.ID, *req.AutoClaude); err != nil {
		s.log.Error("update session", "session", found.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "cannot update the session")
		return
	}
	found.AutoClaude = *req.AutoClaude
	s.writeSession(w, r, http.StatusOK, s.sessions.Refresh(r.Context(), found))
}

type sessionPortsRequest struct {
	// Ports replaces the whole list rather than adding to it: the field is what
	// the session publishes, and an empty list is the meaningful answer "no
	// longer anything".
	Ports []int `json:"ports"`
	// PortAddress is the host interface they bind. Absent means loopback, the
	// same closed answer a create request without one gets.
	PortAddress string `json:"portAddress"`
}

// handleUpdateSessionPorts changes what a stopped session publishes.
//
// It is a POST-shaped operation under its own path rather than a field on
// PATCH: a container keeps the port bindings it was created with, so honouring
// this means building another container, which is a lifecycle operation and can
// fail for the reasons the other lifecycle routes fail for.
func (s *Server) handleUpdateSessionPorts(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}

	var req sessionPortsRequest
	if err := decodeJSON(w, r, maxSessionRequestBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	// Reconciled first: the row saying stopped is what Hexagon last did, and a
	// container somebody started from the outside must not have its ports
	// rebuilt underneath it.
	found = s.sessions.Refresh(r.Context(), found)
	err := s.sessions.SetPorts(r.Context(), found, req.Ports, strings.TrimSpace(req.PortAddress))
	switch {
	case errors.Is(err, session.ErrInvalidPorts):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, session.ErrSessionNotStopped):
		writeError(w, http.StatusConflict, "published ports can only be changed while the session is stopped")
		return
	case errors.Is(err, session.ErrComposeUnavailable):
		writeError(w, http.StatusServiceUnavailable, "this server has no docker compose to rebuild the project with")
		return
	case err != nil:
		s.reportLifecycleError(w, "change the ports of", found, err)
		return
	}

	s.log.Info("session ports changed", "session", found.ID,
		"ports", found.Ports, "address", found.PortAddress)
	s.writeSession(w, r, http.StatusOK, found)
}

// handleGetSessionExposedPorts reports what the session's own image exposes,
// for the ports dialog to offer. It is a route of its own rather than the image
// route above because the session may have been made from content its image's
// tag no longer names: see session.Manager.ExposedPorts.
func (s *Server) handleGetSessionExposedPorts(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}

	ports, err := s.sessions.ExposedPorts(r.Context(), found)
	switch {
	case errors.Is(err, dockerx.ErrImageNotFound):
		writeError(w, http.StatusConflict, "the session's image is no longer on this machine")
		return
	case err != nil:
		s.log.Error("read exposed ports", "session", found.ID, "err", err)
		writeError(w, http.StatusBadGateway, "cannot inspect the session's image")
		return
	}
	writeJSON(w, http.StatusOK, exposedPortsResponse{Ports: ports})
}

type updateSessionClaudeAccountRequest struct {
	ClaudeAccountID string `json:"claudeAccountId"`
}

// handleUpdateSessionClaudeAccount changes which Claude account a stopped
// session's container authenticates with.
//
// It is a POST-shaped operation under its own path rather than a field on
// PATCH, for the same reason handleUpdateSessionPorts is: a container keeps
// the credential it was created with, so honouring this means building another
// container, which is a lifecycle operation and can fail for the reasons the
// other lifecycle routes fail for.
func (s *Server) handleUpdateSessionClaudeAccount(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}

	var req updateSessionClaudeAccountRequest
	if err := decodeJSON(w, r, maxSessionRequestBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	accountID := strings.TrimSpace(req.ClaudeAccountID)
	if accountID != "" {
		switch _, err := s.store.ClaudeAccountByID(r.Context(), found.UserID, accountID); {
		case errors.Is(err, store.ErrNotFound):
			writeError(w, http.StatusBadRequest, "no such claude account")
			return
		case err != nil:
			s.log.Error("load claude account", "id", accountID, "err", err)
			writeError(w, http.StatusInternalServerError, "cannot update the session")
			return
		}
	}

	// Reconciled first: the row saying stopped is what Hexagon last did, and a
	// container somebody started from the outside must not have its credential
	// rebuilt underneath it.
	found = s.sessions.Refresh(r.Context(), found)
	err := s.sessions.SetClaudeAccount(r.Context(), found, accountID)
	switch {
	case errors.Is(err, session.ErrSessionNotStopped):
		writeError(w, http.StatusConflict, "the claude account can only be changed while the session is stopped")
		return
	case errors.Is(err, session.ErrComposeUnavailable):
		writeError(w, http.StatusServiceUnavailable, "this server has no docker compose to rebuild the project with")
		return
	case err != nil:
		s.reportLifecycleError(w, "change the claude account of", found, err)
		return
	}

	s.log.Info("session claude account changed", "session", found.ID, "account", found.ClaudeAccountID)
	s.writeSession(w, r, http.StatusOK, found)
}

// handleStartSession brings a stopped session back up.
func (s *Server) handleStartSession(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}
	if err := s.sessions.Start(r.Context(), found); err != nil {
		s.reportLifecycleError(w, "start", found, err)
		return
	}
	s.writeSession(w, r, http.StatusOK, s.sessions.Refresh(r.Context(), found))
}

// handleStopSession shuts a session's container down, keeping the workspace.
func (s *Server) handleStopSession(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}
	if err := s.sessions.Stop(r.Context(), found); err != nil {
		s.reportLifecycleError(w, "stop", found, err)
		return
	}
	s.writeSession(w, r, http.StatusOK, s.sessions.Refresh(r.Context(), found))
}

// handleDeleteSession removes a session. ?purge=true also deletes the workspace
// on disk, and with it any work that was never pushed.
func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}
	purge := r.URL.Query().Get("purge") == "true"
	if err := s.sessions.Delete(r.Context(), found, purge); err != nil {
		s.reportLifecycleError(w, "delete", found, err)
		return
	}
	s.log.Info("session deleted", "session", found.ID, "purged", purge)
	w.WriteHeader(http.StatusNoContent)
}

// workspaceInfoResponse answers the probe the export button runs before it
// navigates anywhere. Files and bytes are omitted with exists false: there is
// nothing to report for a directory that is not there.
type workspaceInfoResponse struct {
	Exists bool  `json:"exists"`
	Files  int   `json:"files,omitempty"`
	Bytes  int64 `json:"bytes,omitempty"`
}

// handleWorkspaceInfo answers whether a session's /workspace exists on the
// host and how big it is, so the browser can warn the user before it ever
// tries the download — see plans/M3/03-export-workspace.md.
func (s *Server) handleWorkspaceInfo(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}
	if found.Status == store.SessionStatusCreating || found.Status == store.SessionStatusCloning {
		writeError(w, http.StatusConflict, "the workspace is still being prepared")
		return
	}

	info, err := s.sessions.WorkspaceInfo(found)
	if err != nil {
		s.log.Error("read workspace info", "session", found.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "cannot read the workspace")
		return
	}
	writeJSON(w, http.StatusOK, workspaceInfoResponse{Exists: info.Exists, Files: info.Files, Bytes: info.Bytes})
}

// handleExportWorkspace streams a gzip-compressed tar of a session's
// /workspace. The archive is built from the host directory bind mounted into
// the container, never from the container itself, so this works for a
// stopped, failed or gone session exactly as it does for a running one — see
// plans/M3/03-export-workspace.md for why.
//
// Nothing is staged on this server: WriteWorkspaceArchive writes straight
// into the response, which is why a failure part way through cannot become a
// different status code. It can only be logged; the truncated, un-trailered
// gzip stream is what tells the browser the download did not finish.
func (s *Server) handleExportWorkspace(w http.ResponseWriter, r *http.Request) {
	found, ok := s.sessionOr404(w, r)
	if !ok {
		return
	}

	info, err := s.sessions.WorkspaceInfo(found)
	if err != nil {
		s.log.Error("read workspace info", "session", found.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "cannot read the workspace")
		return
	}
	if !info.Exists {
		writeError(w, http.StatusNotFound, "this session has no workspace directory")
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="workspace.tar.gz"`)
	w.WriteHeader(http.StatusOK)
	if err := s.sessions.WriteWorkspaceArchive(r.Context(), found, w); err != nil {
		s.log.Error("export workspace", "session", found.ID, "err", err)
	}
}

func (s *Server) reportLifecycleError(w http.ResponseWriter, action string, found *store.Session, err error) {
	if errors.Is(err, session.ErrNoContainer) {
		writeError(w, http.StatusConflict, "this session has no container yet")
		return
	}
	s.log.Error("session lifecycle", "action", action, "session", found.ID, "err", err)
	writeError(w, http.StatusInternalServerError, "cannot "+action+" the session")
}
