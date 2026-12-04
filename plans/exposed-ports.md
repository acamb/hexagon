# Offering the image's exposed ports in the new-session dialog

## What was asked

> vorrei che la modal di creazione di una sessione proponesse le porte su cui
> fare il forward in base agli EXPOSE dichiarati nell'immagine docker, piu' il
> campo "manuale" come e' ora (le porte proposte dall'expose saranno una lista
> con una checkbox per ognuna)

The new-session dialog lists the ports the chosen image declares with `EXPOSE`,
one checkbox each, and keeps the free-text field it has today for anything else.

A follow-up asked for the same in the dialog that changes a stopped session's
ports:

> fallo anche nella modal delle porte della sessione

## Current behaviour

Published ports are one text field, `3000, 5173`, parsed in the dialog and sent
as `ports` on `POST /api/sessions`. Nothing in Hexagon reads what an image
exposes: `dockerx.InspectImage` returns the image id and nothing else, and the
image rows do not store a port list.

The ports are published on the agent container only — `containerSpec` for a
plain image, the generated agent service for a compose image — and always as
TCP (`dockerx.CreateContainer` builds `"<port>/tcp"`). That container runs the
image Hexagon built or pulled, so the image's own `EXPOSE` list is the right
source for every source type, compose included: the user's other services never
get published ports from this dialog.

## Design

### Read from the daemon, when the dialog asks

`GET /api/images/{id}/exposed-ports` answers `{"ports": [3000, 5173]}`: the TCP ports in
the image config's `ExposedPorts`, ascending. It inspects the image each time it
is called, through a new `dockerx.API.ImageExposedPorts`.

Rejected: **storing the list on the image row at build time.** It would need a
migration and a backfill for every image built before it, and the backfill is
the same inspect — so the inspect would exist either way. It would also go stale
when a registry tag is re-pulled, which the daemon's answer cannot. An inspect
is a local socket call measured in milliseconds, made once per image the user
picks in the dialog.

Rejected: **adding the list to `GET /api/images`.** That listing is what the
Images page reads, and it would inspect every image on every load to serve a
field one dialog uses for one image.

A separate `ImageExposedPorts` rather than widening `InspectImage` to return a
struct: `InspectImage`'s two callers want the id to pin a session and to confirm
an import, and their contract does not need to move for this.

UDP ports are left out. Hexagon publishes TCP only, so offering `53/udp` would
publish `53/tcp` — a port the image never asked for. `EXPOSE` ranges need no
handling: the builder expands them into single ports before they reach the
config.

Errors: `409` for an image that is not ready, or one the daemon no longer holds
(it says to rebuild it); `502` for any other daemon failure. Both leave the
dialog usable — see below.

### A session asks about its own content

The ports dialog has its own route, `GET /api/sessions/{id}/exposed-ports`, in
the same shape. It does not reuse the image route, because the two can answer
differently: a session pins the content it was created with (`image_digest`),
and the container that dialog rebuilds is made from that, while the image's tag
may since have been rebuilt with a different `EXPOSE`. `session.Manager.ExposedPorts`
inspects `sessionImage(session)` — the very reference the rebuild uses — so the
choice of which image a session means stays in one place.

`exposed-ports` rather than `ports` on both routes: `PUT /api/sessions/{id}/ports`
already sets what a session publishes, and a `GET` on that path would read as
returning it.

### Unticked by default

The checkboxes start unticked. The address defaults to `0.0.0.0`, so ticking
them for the user would open every exposed port to the network on every session
from that image, without the user having chosen anything: the opposite of what
AGENTS.md means by failing closed. Today a session publishes nothing unless the
user types something; it stays that way, and the list only saves the typing.

### One list sent to the server

What the API receives is unchanged: `ports` is the ticked ports followed by the
typed ones, with duplicates dropped. The server refuses a port listed twice
(`checkPorts`), so a port that is both ticked and typed must not reach it twice.
No server-side change follows: the limit of ten ports, the VS Code collision and
the address check all apply to the merged list as they apply to the typed one
now.

### The dialog

When the selected image changes, the dialog fetches its ports, clears the ticks
— the old image's ports mean nothing for the new one — and ignores an answer
that arrives after the user has picked yet another image. With exposed ports,
the list appears above the text field, which is relabelled *Other ports*. With
none it is the same dialog as today. A failed read shows a one-line hint under
the field, not a `Notice`: the free-text field still works, and the hint states
what the view lacks rather than what a user's action answered.

The ports dialog opens on what the session already publishes, as it does
today. When the exposed list arrives, the published ports it offers move from
the text field to their ticked checkboxes, and the field keeps only the rest —
unless the user has already edited the field, in which case nothing moves: a
port they deleted must not come back ticked.

The list itself is one component, `ExposedPortsList`, shared by both dialogs.

## Impact

| Area | Change |
|---|---|
| Schema | none |
| Docker | `dockerx.API.ImageExposedPorts`, translating a missing image into `ErrImageNotFound` |
| Session | `Manager.ExposedPorts`, reading `sessionImage(session)` |
| API | `GET /api/images/{id}/exposed-ports` and `GET /api/sessions/{id}/exposed-ports` → `{"ports": [...]}` |
| Config | none |
| UI | `ExposedPortsList`, a checkbox list merged with the free-text field, in the new-session dialog and the ports dialog |

## Verification

`internal/dockerx`, against a fake daemon over `httptest` as the prune test does:
an image config exposing `3000/tcp`, `80/tcp` and `53/udp` gives `[80, 3000]`,
and a 404 from the daemon is `ErrImageNotFound`.

`internal/httpapi`, over the real router: a ready image answers its ports; an
image of another user is a `404`; one that is still building is a `409`; one the
daemon no longer holds is a `409`; and the route needs a session. For the
session route: with the image's tag now exposing `9000` and the session's pinned
content `3000`, the answer is `[3000]`; a lost image is a `409`; an unknown
session a `404`; and the route needs a session.

The dialog by hand: an image with `EXPOSE 3000 5173` shows two unticked boxes;
ticking one and typing the same port plus another creates a session publishing
two ports, not three; switching to an image without `EXPOSE` shows the plain
field again. The ports dialog of a stopped session publishing `3000, 8080` from
that image opens with `3000` ticked and `8080` in the field.
