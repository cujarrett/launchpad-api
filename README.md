# launchpad-api

Go backend for [Launchpad](https://github.com/cujarrett/launchpad). Two paths, strictly separated:

- **Write** - a form submission commits platform XR YAML to GitHub. ArgoCD syncs it. Crossplane provisions it. This binary never touches the Kubernetes API on the write path.
- **Read** - a Kubernetes dynamic client watches all platform XR kinds and fans status events out over SSE to every connected browser tab.

GitHub is the source of truth. The cluster is the execution engine.

## How it works

**Write path**

```mermaid
%%{init: {'flowchart': {'nodeSpacing': 40, 'rankSpacing': 55}}}%%
flowchart LR
    w1["POST /workspaces/:name/resources"]
    w2["Render XR YAML\nfrom template"]
    w3["Commit to GitHub\nhomelab-workspaces"]
    w4["ArgoCD sync\nCrossplane apply"]
    w1 --> w2 --> w3 --> w4
```

**Read path**

```mermaid
%%{init: {'flowchart': {'nodeSpacing': 40, 'rankSpacing': 55}}}%%
flowchart LR
    r1["Kubernetes watch\nall platform XR kinds"]
    r2["SSE fan-out\n/status/watch"]
    r3["Browser tabs"]
    r1 --> r2 --> r3
```

Stdlib only - no web framework.

## Guest sandbox

Unauthenticated users get a sandbox - a 10-minute real workload against the real cluster. The API:

1. Checks that fewer than 12 sandboxes are running, which bounds AWS resource creation
2. Takes a two-word name (`cosmic-anvil`), which becomes the address: `cosmic-anvil.mattjarrett.dev` and `cosmic-anvil-api.mattjarrett.dev`
3. Commits `namespace.yaml` + XR YAML for each selected resource to GitHub
4. Returns `{ name, expiresAt }` - the browser polls status over SSE

Temporal deletes each sandbox when it expires. Creating a sandbox starts a cleanup workflow that sleeps until the expiry, then removes the sandbox's files from GitHub. ArgoCD propagates the deletion. A sweep on a one-minute Temporal schedule catches any sandbox without a cleanup workflow, and leftovers from an interrupted delete. Temporal runs on the platform's own `WorkflowSpace` offering.

Guest resources share one SPIRE trust anchor and the same cluster but get isolated namespaces, scoped IAM roles, and independent service bindings.

## Auth

Contributor endpoints require a valid JWT from Azure Entra ID, validated against the JWKS endpoint. Guest endpoints are unauthenticated but capped: 12 active sandboxes, one demo each.

Each sandbox has limits too. The numbers are constants in `guest.go`. Traefik rate-limits requests per visitor before they reach the API.

| Limit | Value |
|---|---|
| Copies of a sandbox's API | 3 |
| Changes to a running sandbox | 10 commits |
| Phase records per sandbox | 20 commits |

A sandbox name is one word from each of two lists in `guest.go`. The Launchpad UI holds the same lists, so a new word goes in both.

`ENTRA_AUTH_DISABLED=true` bypasses JWT validation for local dev - refused inside a cluster. The API then listens on `localhost` only, and refuses writes from other web pages.

## Local dev

```bash
# Required
export GITHUB_TOKEN=<github-pat>         # contents:write on cujarrett/homelab-workspaces
export ENTRA_TENANT_ID=<tenant-guid>
export ENTRA_API_CLIENT_ID=<client-id>

# Skip auth locally
export ENTRA_AUTH_DISABLED=true

just run
curl http://localhost:8080/healthz
```

## Commands

| Command | What it does |
|---|---|
| `just ci` | `lint → test → build` |
| `just lint` | `go mod tidy -diff` + `golangci-lint` |
| `just test` | `go test -race ./...` |
| `just build` | `go build -o launchpad-api .` |
| `just run` | `go run .` |

## Environment variables

| Variable | Required | Description |
|---|---|---|
| `GITHUB_TOKEN` | in local dev | GitHub PAT with `contents: write` on `cujarrett/homelab-workspaces`. In the cluster the PAT arrives as a file instead. |
| `GITHUB_TOKEN_FILE` | no | Path to the mounted PAT (default `/secrets/launchpad-github-token/GITHUB_TOKEN`). Read on every GitHub call, so a rotation lands without a restart. |
| `ENTRA_TENANT_ID` | yes | Azure Entra ID tenant GUID |
| `ENTRA_API_CLIENT_ID` | yes | Client ID of the API app registration |
| `PORT` | no | HTTP listen port (default `8080`) |
| `ENTRA_AUTH_DISABLED` | no | `true` to skip JWT validation - refused inside a cluster |
| `GUEST_IMAGE` | no | Container image for guest API deployments |
| `GUEST_SPA_IMAGE` | no | Container image for guest SPA deployments |
| `LOKI_URL` | no | Loki base URL for the sandbox map pins (default `http://loki.monitoring.svc.cluster.local:3100`). For local dev, port-forward Loki and set `http://localhost:3100`. |
| `PROMETHEUS_URL` | no | Prometheus base URL for the data store baseline (default `http://monitoring-kube-prometheus-prometheus.monitoring.svc.cluster.local:9090`). For local dev, port-forward Prometheus and set `http://localhost:9090`. |

To rotate the cluster's PAT, run this. It opens GitHub, prompts for the new value, checks it, then restarts the API.

```bash
~/Developer/homelab/scripts/github-token-rotate/github-token-rotate.sh
```

## Deployment

ARM64 image built by CI, pushed to GHCR and deployed to the homelab cluster by ArgoCD.
