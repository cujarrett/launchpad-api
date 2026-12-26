# How It Works - launchpad-api

The Angular SPA (`launchpad`) submits a form. This binary turns that submission into a YAML file committed to GitHub. ArgoCD detects the commit, Crossplane reconciles the XR, pods start. The write path ends when the cluster has something to reconcile.

The read path goes the other direction. A Kubernetes dynamic client watches every platform XR kind. Status events fan out over SSE to every connected browser. The SPA's status badges update in real time.

See [launchpad/HOW_IT_WORKS.md](../launchpad/HOW_IT_WORKS.md) for the Angular side.

---

## Request Flow

```
Browser  →  POST /api/workspaces/{ws}/resources
              ↓
         auth.go          validate token, extract Contributor role
              ↓
         validate.go      required fields, storage size
              ↓
         render.go        Go template → YAML string, every value quoted
              ↓
         github.go        fetch SHA → PUT to GitHub Contents API
              ↓
         homelab-workspaces repo  →  ArgoCD  →  Crossplane  →  Cluster
              ↓
         watcher.go       K8s watch event  →  broadcaster.go  →  SSE
              ↓
         Browser          status badge: QUEUED → PENDING → READY
```

---

## launchpad-api

A single Go binary with no web framework - stdlib `net/http` throughout. All application state lives on the `app` struct. Config is read once at startup with `mustEnv` / `envOrDefault`. No package-level globals except static templates and constant tables.

### `main.go` - Bootstrap and routing

Wires everything together. Creates the `app` struct holding a `*githubClient`, a `*broadcaster`, and a `dynamic.Interface` Kubernetes client. The K8s client is optional - if the kubeconfig is unavailable at startup, schema and watch features degrade gracefully.

Registers two mux layers. The inner `api` mux is wrapped by `auth.requireAuth` - every request through it goes through JWT validation. The outer `mux` registers `/healthz` and the guest endpoints (`/api/guest/*`) before applying the auth wrapper to the rest.

Starts the K8s watcher, the Temporal cleanup worker, and the HTTP server. Shutdown is coordinated with `signal.NotifyContext` - the server gets `Shutdown(ctx)` with a 5-second grace period.

**Key symbols**: `app struct { gh, bcast, dynClient }`, `mustEnv(key)`, `envOrDefault(key, default)`, `writeJSON(w, v)`

### `auth.go` - JWT middleware

Validates Azure Entra ID tokens on every non-guest request. At startup, fetches the JWKS from `login.microsoftonline.com/{tenantID}/discovery/v2.0/keys` using `MicahParks/keyfunc` - this runs once and then refreshes in the background.

Read requests (GET) pass through without a token. If a token is present on a GET, it is still validated so that the client's role context gets attached - that's how the UI knows whether to show write controls.

The SSE endpoint (`/api/status/watch`) is a special case. `EventSource` in browsers cannot set an `Authorization` header, so a signed-in client first trades its token for a ticket (`POST /api/status/watch/ticket`) and passes `?ticket=`. A ticket works once and expires after 30 seconds, so one left in a log is worthless. See `sse_ticket.go`.

`requireContributor(w, r)` is called at the top of every write handler. It reads roles from request context (attached by the middleware) and returns `false` + writes 403 if the `Contributor` app role is missing.

`ENTRA_AUTH_DISABLED=true` skips all validation - but the middleware explicitly refuses to start if `PORT=443` is set, making the dev shortcut impossible to accidentally deploy.

**Key symbols**: `authMiddleware`, `newAuthMiddleware(ctx)`, `requireAuth(next)`, `requireContributor(w, r)`, `rolesKey contextKey`

### `github.go` - GitHub Contents API client

Wraps the GitHub Contents API into four operations: list a directory, read a file, upsert a file, delete a file. All calls include a `Bearer` token, `Accept: application/vnd.github+json`, and a fixed `X-GitHub-Api-Version` header.

The write operations are worth understanding. GitHub's API requires the current file's SHA to update or delete a file - without it, the PUT returns 409 conflict. `currentSHA(ctx, url)` does a GET first and extracts `sha` from the response if the file exists.

**Key symbols**: `githubClient`, `listDir`, `fileContent`, `upsertFile`, `deleteFile`, `currentSHA`, `setHeaders`

### `workspaces.go` - Listing and reading

Handles `GET /api/workspaces` and `GET /api/workspaces/{name}/resources`. Lists the root of the `homelab-workspaces` repo and returns top-level workspace directories, excluding hidden directories and any internal-only entries filtered by current server logic.

For each workspace starting with `guest-`, it fetches `{workspace}/guest.yaml` (concurrently across workspaces, not one at a time) to extract the `createdAt` timestamp, adds `guestTTL`, and populates `expiresAt` in the response. The Angular UI uses this to show the countdown badge.

`GET /api/workspaces` is cached in-memory for 3s (`app.wsCache`) since the SPA polls it frequently and a fresh call re-fans-out a GitHub request per guest workspace. The cache is invalidated immediately on guest workspace create/delete so those actions are never stale.

`handleListResources` walks `{workspace}/` in GitHub, then fetches every YAML file's contents concurrently and unmarshals each into an `xrManifest` struct to extract kind, name, namespace, and spec parameters. Also cached per-workspace (`app.resourceCache`, short TTL) for the same reason.

**Key symbols**: `workspaceJSON`, `resourceJSON`, `xrManifest`, `excludedWorkspaces()`, `fetchGuestExpiry()`, `invalidateWorkspacesCache()`

### `write.go` - Upsert, delete, and atomic multi-file commits

These methods on `githubClient` use the Contents API, one file per call.

- **`editFile`:** reads the file, applies a change and writes it back with the SHA it read. If someone else saved first, it reads again and reapplies.
- **`createFile` and `upsertFile`:** both use `editFile`. `createFile` leaves an existing file alone, and the caller answers 409. `upsertFile` replaces it.
- **`deleteFile`:** looks up the current SHA with `currentSHA`, then deletes.

`upsertFilesAtomic` writes several files in a single commit via the Git Trees/Refs API instead: GET the branch ref → GET that commit's base tree → POST a new tree (files inline via `content`, no separate blob calls needed) → POST the new commit → PATCH the ref to point at it. Five sequential calls regardless of file count, but it's what lets guest resource batches (e.g. Api + Sql + NoSql in one "Create" click) land as one commit instead of N, so a partial failure can't leave the workspace half-provisioned. The five-call chain is a genuine sequential dependency in git's object model - each step needs the SHA the previous one produced - so it can't be parallelized further.

The actual write handlers are in `workspaces.go`, `edit.go` and `guest.go` - this file is purely the mechanics of base64 payloads, SHA handling, tree/commit assembly, and commit messages.

### `edit.go` - Saving a change

Handles `PATCH /api/workspaces/{name}/resources/{resource}`. The body holds only the settings that changed. `null` removes a setting.

- **Allowed settings:** `editableParams` lists them per kind. Anything else gets a 422. The image belongs to CI, so it is not on the list.
- **Merging:** `editXR` changes the settings in the parsed file and writes it back. Comments and every other setting survive. The first save can tidy the file's spacing.
- **Storage:** `checkStorage` refuses a smaller size, because a volume can't shrink.
- **Commit message:** it names the settings, such as `chore(my-vinyl): change replicas on my-vinyl-api`.

**Key symbols**: `editableParams`, `handleEditResource`, `editXR`, `mergeNode`, `checkStorage`, `forgetResources`

### `render.go` - YAML generation

Holds one Go `text/template` per resource kind. Nine kinds: `Spa`, `Api`, `Sql`, `NoSql`, `ObjectStorage`, `Topic`, `Subscription`, `Wordpress`, `WorkflowSpace`. Templates are compiled at init time with `template.Must`.

`RenderResource(req writeRequest)` looks up the template by `req.Kind`, executes it with the request as data, and returns the YAML string. The request's `Params` map is accessible inside the template by key.

`RenderNamespace(name)` produces the bare namespace manifest used when creating a workspace.

`quote` prints every value as JSON, which is valid YAML on one line. No value can start a new setting or document.

A new platform kind goes in these places.

- **`watchedResources` in `watcher.go`:** live status and the form schema.
- **A template here and a case in `validate.go`:** creating it from the form.
- **`editableParams` in `edit.go`:** changing it from the form.

**Key symbols**: `RenderResource(req writeRequest) (string, error)`, `RenderNamespace(name string) string`, `templates map[string]*template.Template`

### `validate.go` - Input sanitization

Defines the `writeRequest` struct (the POST body shape) and validates it before anything gets rendered or written.

Each kind has its required fields.

| Kind | Required |
|---|---|
| `Spa` | `image`, `host` |
| `Api` | `image` |
| `Sql` | `storageSize`, 1Gi to 100Gi. A `public-cloud` one needs at least 20Gi |
| `Topic` | `streamName`, `subjects` |
| `Subscription` | `topicRef` |
| `Wordpress` | `host` |
| `NoSql`, `ObjectStorage` | none |

**Key symbols**: `writeRequest { Workspace, Kind, Name string; Params map[string]any }`, `validate(req)`

### `schema.go` - Live XRD introspection

Serves `GET /api/schema/{kind}` by fetching the live XRD from the cluster and extracting the OpenAPI schema for that kind's `parameters` block.

The path drilled through the XRD object is: `spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.parameters`. This is the Crossplane XRD structure - the parameters object contains the form schema the SPA needs.

`markEditable` adds `editable: true` to each setting the edit form may change, from the same list `edit.go` enforces.

`handleGetResourceValues` returns a resource's current `spec.parameters` from the cluster.

Both endpoints need a cluster, so they return 503 when running locally without one.

**Key symbols**: `markEditable`, `xrdGVR`, `handleGetSchema`, `extractParametersSchema(xrd)`, `handleGetResourceValues`

### `guest.go` - The sandbox

Guest workspaces are created without authentication, and ten can run at once. The name is the address: `guest-quantum-pickle` serves `quantum-pickle.mattjarrett.dev` and `quantum-pickle-api.mattjarrett.dev`. A wildcard DNS record sends both to the tunnel, which hands them to Traefik's sandbox listener. That listener takes routes only from namespaces labelled `platform.local.lab/sandbox`, which `RenderNamespace` sets.

The browser picks a name by combining one word from each of two lists. The API accepts only a pair from its own copy of those lists (`guestWords1`, `guestWords2`), so a visitor never chooses the text. The result looks like `guest-quantum-pickle`. If a name is already taken, the client gets a 409 and retries with a different pair. Name/capacity validation happens against `loadGuestWorkspaces` before any Git write, so a conflict is rejected fast rather than after paying for a commit.

`loadGuestWorkspaces` (the capacity check on creation, `/metrics`, and the cleanup loop's shared source of truth) fetches every guest workspace's `guest.yaml` concurrently and caches the result for 3s (`app.guestListCache`) - the same invalidate-on-create/delete pattern as the workspaces cache, since it's on the critical path for every single creation.

`handleRecordGuestPhase` (`POST /api/guest/workspaces/{name}/phases`) persists UI stage-transition timestamps into `guest.yaml` - best-effort telemetry for the elapsed-time-per-stage display, not something the caller blocks on. It validates the request synchronously then does the actual GitHub read-modify-write in a background goroutine (`persistGuestPhase`), guarded by a per-workspace mutex (`app.guestMetaLk`) so concurrent phase writes to the same file serialize instead of racing a lost update.

`guestReadyAt` is when a sandbox went live: the latest `readyAt` among its resources, read from the cluster. `doneAt` and `buildSeconds` use it, so the build time is right even when nobody had the page open.

Temporal runs guest cleanup (`cleanup.go`).

- **Per sandbox:** creating a sandbox starts `SandboxCleanupWorkflow`, ID `cleanup-<workspace>`. It sleeps until `guestTTL` passes, then runs `DeleteGuestWorkspace`, which Temporal retries until it succeeds. The delete is one commit that removes every file, and a sandbox that is already gone commits nothing. The timer is durable, so a restart neither loses nor delays it.
- **Sweep:** the `launchpad-guest-sweep` schedule runs `GuestSweepWorkflow` every minute. It starts a cleanup workflow for any sandbox without one. It removes a workspace whose `guest.yaml` stays missing for 3 sweeps (`staleGuestSweepThreshold`), as a leftover from an interrupted delete.
- **File deletes:** each retries up to 3 times a second apart, because GitHub's Contents API can briefly 404 the SHA lookup for a file it just listed.

A guest picks one of two demos.

- **`Api`:** an Api and a Spa with a cache, SQL, NoSQL and object storage.
- **`WorkflowSpace`:** a WorkflowSpace and an Api that runs a workflow in it.

Each guest workspace runs one demo. The guest picks it before the sandbox exists. `POST /api/guest/workspaces` with `{"name", "kind"}` writes the namespace, `guest.yaml` and every demo resource in one `upsertFilesAtomic` commit, so the 10-minute clock starts with the build. `guest.yaml` gets phase 0 stamped at the same time. `renderGuestDemo` renders the files. See `write.go`.

`POST /api/guest/workspaces/{name}/resources/batch` builds a demo into an existing empty sandbox. It serves pages loaded before the picker moved, and a second build gets a 409.

`buildGuestParams` auto-generates all resource parameters so guests don't fill out forms. For Spa, it uses `GUEST_SPA_IMAGE` (default `ghcr.io/cujarrett/demo-spa:latest`). For Api, it uses `GUEST_IMAGE` (default `ghcr.io/cujarrett/demo-api:latest`), or `GUEST_WORKFLOW_IMAGE` (default `ghcr.io/cujarrett/demo-workflow:latest`) in the workflow demo, and derives the public host from the workspace name. The Spa declares `apiProxies` to its Api, and the Api names the Spa in `provides`, so the page calls its API at `/api/` through the mesh.

**Key symbols**: `guestTTL = 10 * time.Minute`, `guestMaxCount = 10`, `fullGuestDemo`, `renderGuestDemo`, `guestWords1`, `guestWords2`, `SandboxCleanupWorkflow`, `GuestSweepWorkflow`, `buildGuestParams`, `loadGuestWorkspaces`, `persistGuestPhase`, `staleGuestSweepThreshold`

### `locations.go` - The sandbox map

`GET /api/guest/locations` serves the pins for the map on the Launchpad home page. The pins come from Loki, which already holds every sandbox launch.

- **Source:** Alloy labels each US sandbox launch in Traefik's access log as `log_type="sandbox"`. The line carries the location Cloudflare adds to the request.
- **Query:** one fixed LogQL query over the last 365 days. Nothing from a request reaches it.
- **Privacy:** pins are rounded to one decimal place (about 11 km) and carry no counts.
- **Refresh:** `keepFresh` in `series.go` asks Loki at startup and then every 5 minutes, so a request only reads memory. A failed refresh keeps the last good pins and retries after a minute.
- **Before the first refresh:** the endpoint answers 503 and the map stays hidden.

**Key symbols**: `sandboxPinsQuery`, `sandboxPins.refresh`, `roundedPin`, `handleGuestLocations`

### `baseline.go` - The usual speed of each data store

`GET /api/guest/baseline` serves the usual round trip to each data store in milliseconds, such as `{"Cache": 3}`. The app demo shows it beside the guest's own numbers.

- **Source:** demo-api serves `demo_store_round_trip_seconds` for each store it reaches, and Prometheus scrapes it.
- **Query:** one fixed PromQL query for the median sandbox over the last 7 days. Nothing from a request reaches it.
- **Refresh:** `keepFresh`, the same as the sandbox map.
- **Before the first refresh:** the endpoint answers 503 and the demo leaves the usual time out.

**Key symbols**: `storeBaselineQuery`, `storeBaseline.refresh`, `keepFresh`, `querySeries`, `handleGuestBaseline`

### `watcher.go` - The eyes on the cluster

Opens a Kubernetes watch stream for each platform XR kind in `watchedResources`. Each kind gets its own goroutine via `watchResource`. When the watch returns (network drop, API server restart), the goroutine restarts the watch after a short delay.

Every `ADDED`, `MODIFIED`, and `DELETED` event gets processed by `extractStatus`. This reads the XR's `status.conditions` - specifically `Synced` and `Ready` conditions - and maps them to the `ResourceStatus` payload sent to browsers.

The status also carries what the workspace list shows.

- **`host`:** the resource's address.
- **`readyAt`:** when Kubernetes saw the resource become ready.
- **`changedAt`:** when Argo CD last applied a change from Git. `lastApplied` reads it from the resource itself, so it costs no GitHub call.
- **`composed`:** the kinds of the parts the platform made.

`watchPods` streams pod status the same way, for the startup steps.

`ResourceStatus` is published to the broadcaster.

**Key symbols**: `ResourceStatus`, `watchedResources []xrResource`, `startWatcher`, `watchResource`, `extractStatus`, `lastApplied`, `watchPods`

### `broadcaster.go` - The message bus

An in-memory pub-sub. Each SSE client subscribes and gets a buffered channel with room for the whole cache plus 64 events. On `subscribe()`, the broadcaster replays its entire cache to the new client immediately - this is why the status panel can populate without waiting for the next cluster event.

`publish(s)` updates the cache (keyed by `workspace/kind/name`) then sends to every subscriber. If a client's channel is full (slow reader), the event is dropped rather than blocking. No client can stall the whole system.

`unsubscribe` closes the channel; the SSE handler detects channel close and cleans up.

**Key symbols**: `broadcaster { clients, cache }`, `subscribe() chan ResourceStatus`, `unsubscribe(ch)`, `publish(s ResourceStatus)`

### `Dockerfile` - Multi-stage build

Stage 1 builds the binary on `golang:1.27-alpine`. Stage 2 copies it onto `ghcr.io/cujarrett/base-distroless:static-debian13`, which has no shell and no package manager.

### `justfile` - Dev automation

Five recipes: `ci` chains `lint → test → build`. `lint` runs `go mod tidy -diff` then `golangci-lint run`. `test` runs `go test -race ./...`. `build` produces the binary with `-o launchpad-api`. `run` executes it locally.

---

## Sample apps

Guest sandboxes run sample images that live in their own repos.

- [demo-api](https://github.com/cujarrett/demo-api): the Api at `{sandbox}-api.mattjarrett.dev`, such as `cosmic-taco-api.mattjarrett.dev`. It probes every attached binding with a real round-trip.
- [demo-spa](https://github.com/cujarrett/demo-spa): the Spa at `{sandbox}.mattjarrett.dev`. It shows what the demo-api reported.

---

## What the API receives

The SPA POSTs a `writeRequest` JSON body:

```json
{ "workspace": "my-vinyl", "kind": "Api", "name": "my-vinyl-api", "params": { "image": "ghcr.io/...", "replicas": 2 } }
```

The API validates it, renders YAML, and commits it to `homelab-workspaces/{workspace}/{name}.yaml`. An edit sends only what changed, such as `{"replicas": 2}`. Everything after that is ArgoCD and Crossplane.

For the full browser-side flow - auth, form generation, signal graph, SSE reconnect logic - see [launchpad/HOW_IT_WORKS.md](../launchpad/HOW_IT_WORKS.md).
