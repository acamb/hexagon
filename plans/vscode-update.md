# Updating code-server from the settings page

## What was asked

A button on the settings page that checks whether a newer code-server release
exists and, when one does, a second button that installs it.

## Current behaviour

`codeserver.Source.Ensure` downloads `vscode.version` into `vscode.dir` the first
time a session asks for VS Code, and never touches an install again: it does not
even read its version. Upgrading meant setting a new version, deleting the
directory by hand and restarting, because the configured version is read once at
startup. The settings page shows only the configured version, which says nothing
about what is actually installed.

## Design

Three routes under `/api/settings/vscode`, all behind `requireAuth`:

| Route | Does |
| --- | --- |
| `GET /api/settings/vscode` | The installed release and any update in progress. Never calls GitHub: it is what the page polls. |
| `GET /api/settings/vscode/latest` | Asks GitHub for the latest release and reports `updateAvailable`. |
| `POST /api/settings/vscode/update` `{"version"}` | Starts the update and answers `202`. `400` for something that is not `N.N.N`, `409` while one is already running. |

**The installed version** is read from the release's own `package.json`, which
every code-server release ships at its root. Running `code-server --version`
would start a Node process for each status request. A hand-placed release
without that file is reported as installed, version unknown, and any release
counts as newer than it.

**The latest version** comes from
`api.github.com/repos/coder/code-server/releases/latest`, unauthenticated. That
is always api.github.com, never `github.apiUrl`: code-server is published on
github.com whatever the server signs in against. The limit of 60 calls an hour per
address is far more than a button needs, and running out of it surfaces as a
`502` carrying GitHub's `403`.

**The update** takes the version from the request, the one the check showed,
rather than asking GitHub again, so it installs what the page displayed. The
version goes into a download URL, so it must match `^N.N.N$` and is refused
otherwise, not escaped. `Begin` claims the update on the request goroutine
so the answer can already say "updating" and a second request is refused. `Update`
runs in a goroutine with its own 20 minute context.

The release is downloaded into `<dir>.update`, not into the `<dir>.partial` that
`Ensure` uses, because the two can run at once on a machine with nothing installed.
Then, under the same mutex `Ensure` takes, two renames swap it in:
`<dir>` → `<dir>.previous`, `<dir>.update` → `<dir>`. The download does not hold
that mutex, so a session starting during a long download is not kept waiting.
`Ensure`'s fast path checks for the binary without the lock and re-checks under
it, so the instant between the two renames only makes it wait for the swap.

**Running sessions.** A session has the release directory bind mounted
read-only. A rename leaves a running container on the old files, and Docker
resolves the path again when the container next starts, so a restarted session
gets the new release with no other change. The old release is kept as
`<dir>.previous` instead of being deleted: code-server loads files lazily, so
deleting them would break editors that are already open. The next update deletes
it, so a session left running across two updates loses its editor until it is
restarted. That is the price of not keeping every release forever.

### Rejected

- **Writing the new version into `vscode.version`.** The page would then report
  a restart as required for a setting that is already in force, or the running
  configuration would have to be mutated under the handlers that read it, and
  an environment variable would shadow the write anyway. The setting keeps its
  meaning, "what to fetch into an empty directory", and its hint now says so.
- **Versioned directories behind a symlink.** It would keep every release
  apart, but `vscode.dir` can be a directory placed by hand, and turning it
  into a symlink would change what that setting means.
- **Checking automatically when the page opens.** Every visit to the settings
  page would then call GitHub, and the check fails on machines with no route
  to it. The button makes the call something the user chose to make.

## Impact

- Schema: none.
- Configuration: none. `vscode.version` keeps its meaning.
- API: the three routes above. `httpapi.Deps.VSCode` is optional: without it
  the routes answer `503`.
- UI: the VS Code card gains the installed version, *Check for updates*, and
  *Update to X* (or *Install*) when there is something newer. While the
  download runs it shows a spinner, and it reports the result in a notice.

## Verification

- `internal/codeserver`: an update replaces the release and keeps the previous
  one, a second update discards the oldest, a failed download leaves the
  current release and reports the error, an invalid version and a concurrent
  update are refused, the tag is read from the latest release, versions
  compare numerically.
- `internal/httpapi`: the routes need a session; the check reports a newer
  release, an up-to-date one, and a GitHub failure; the update answers `202`,
  refuses a second one with `409`, ends with the new version installed, reports
  a failure in the status, and refuses something that is not a version.
