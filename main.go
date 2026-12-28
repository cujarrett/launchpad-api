package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"go.temporal.io/sdk/client"
	"k8s.io/client-go/dynamic"
)

type app struct {
	gh        *githubClient
	bcast     *broadcaster
	dynClient dynamic.Interface // nil if K8s unavailable
	auth      *authMiddleware

	wsCacheMu sync.Mutex
	wsCache   []workspaceJSON
	wsCacheAt time.Time

	guestListCacheMu sync.Mutex
	guestListCache   []guestWorkspaceJSON
	guestListCacheAt time.Time

	resourceCacheMu sync.Mutex
	resourceCache   map[string]resourceCacheEntry

	staleGuestMu     sync.Mutex
	staleGuestMisses map[string]int

	guestMetaMu      sync.Mutex
	guestMetaLk      map[string]*sync.Mutex
	guestPhaseWrites map[string]int
	guestPatchWrites map[string]int

	// guestCreateMu serializes guest creation so two requests can't both pass
	// the cap check. Safe because launchpad-api runs one replica.
	guestCreateMu sync.Mutex

	// guestListLoadMu lets one request refresh the guest list while the rest wait for it.
	guestListLoadMu sync.Mutex

	guestPhaseSem chan struct{}

	// Seconds from a guest's Build click to the whole demo ready, keyed by workspace.
	// Keys are real sandboxes, so the map stays as small as the guest name list.
	readyMu    sync.Mutex
	readyTimes map[string]guestReady

	// Seconds from each sandbox's expiry to its files being deleted, as a running total and a count.
	cleanupMu      sync.Mutex
	cleanupSeconds float64
	cleanupCount   int

	// Last good guest gauges, served while GitHub is unreachable.
	metricsMu   sync.Mutex
	metricsLast []byte

	sandboxPins   *sandboxPins
	storeBaseline *storeBaseline

	// temporal runs guest cleanup. Nil when TEMPORAL_ADDRESS is unset, as in local dev.
	temporal client.Client
}

// lockGuestMeta returns a per-workspace mutex so concurrent phase updates to
// the same guest.yaml serialize instead of racing a read-modify-write.
func (a *app) lockGuestMeta(name string) *sync.Mutex {
	a.guestMetaMu.Lock()
	defer a.guestMetaMu.Unlock()
	if a.guestMetaLk == nil {
		a.guestMetaLk = map[string]*sync.Mutex{}
	}
	lk, ok := a.guestMetaLk[name]
	if !ok {
		lk = &sync.Mutex{}
		a.guestMetaLk[name] = lk
	}
	return lk
}

// forgetGuestMeta drops a deleted workspace's lock entry so guestMetaLk
// doesn't grow unbounded over the server's lifetime.
func (a *app) forgetGuestMeta(name string) {
	a.guestMetaMu.Lock()
	defer a.guestMetaMu.Unlock()
	delete(a.guestMetaLk, name)
	delete(a.guestPhaseWrites, name)
	delete(a.guestPatchWrites, name)
}

// takeGuestPhaseWrite reports whether workspace name still has phase commits
// left. Each is a GitHub commit, so an unbounded loop of reset/done calls would
// use up the token's content-creation limit and stall guest create and cleanup.
func (a *app) takeGuestPhaseWrite(name string) bool {
	a.guestMetaMu.Lock()
	defer a.guestMetaMu.Unlock()
	if a.guestPhaseWrites == nil {
		a.guestPhaseWrites = map[string]int{}
	}
	if a.guestPhaseWrites[name] >= guestMaxPhaseWrites {
		return false
	}
	a.guestPhaseWrites[name]++
	return true
}

// takeGuestPatchWrite reports whether workspace name still has changes left.
// Each one is a GitHub commit and a redeploy of the sandbox's Api.
func (a *app) takeGuestPatchWrite(name string) bool {
	a.guestMetaMu.Lock()
	defer a.guestMetaMu.Unlock()
	if a.guestPatchWrites == nil {
		a.guestPatchWrites = map[string]int{}
	}
	if a.guestPatchWrites[name] >= guestMaxPatchWrites {
		return false
	}
	a.guestPatchWrites[name]++
	return true
}

// invalidateWorkspacesCache forces the next /api/workspaces request, and the
// next loadGuestWorkspaces call, to fetch fresh data instead of serving a
// cached listing.
func (a *app) invalidateWorkspacesCache() {
	a.wsCacheMu.Lock()
	a.wsCacheAt = time.Time{}
	a.wsCacheMu.Unlock()

	a.guestListCacheMu.Lock()
	a.guestListCacheAt = time.Time{}
	a.guestListCacheMu.Unlock()
}

func main() {
	port := envOrDefault("PORT", "8080")

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))

	// The platform mounts the launchpad-github-token ManagedSecret at /secrets/<name>/<key>.
	ghTokenFile := envOrDefault("GITHUB_TOKEN_FILE", "/secrets/launchpad-github-token/GITHUB_TOKEN")
	gh := newGithubClient(
		envOrDefault("GITHUB_TOKEN", ""),
		ghTokenFile,
		envOrDefault("GITHUB_OWNER", "cujarrett"),
		envOrDefault("GITHUB_REPO", "homelab-workspaces"),
	)
	if gh.authToken() == "" {
		slog.Error("no GitHub token: set GITHUB_TOKEN or mount one at GITHUB_TOKEN_FILE", "file", ghTokenFile)
		os.Exit(1)
	}

	b := newBroadcaster()

	var dynClient dynamic.Interface
	if cfg, cfgErr := loadKubeconfig(); cfgErr != nil {
		slog.Warn("kubeconfig unavailable, K8s features disabled", "err", cfgErr)
	} else if c, cErr := dynamic.NewForConfig(cfg); cErr != nil {
		slog.Warn("dynamic client unavailable", "err", cErr)
	} else {
		dynClient = c
	}

	a := &app{
		gh:            gh,
		bcast:         b,
		dynClient:     dynClient,
		resourceCache: map[string]resourceCacheEntry{},
		guestPhaseSem: make(chan struct{}, 4),
		sandboxPins:   newSandboxPins(envOrDefault("LOKI_URL", "http://loki.monitoring.svc.cluster.local:3100")),
		storeBaseline: newStoreBaseline(envOrDefault("PROMETHEUS_URL", "http://monitoring-kube-prometheus-prometheus.monitoring.svc.cluster.local:9090")),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	auth, err := newAuthMiddleware(ctx)
	if err != nil {
		slog.Error("auth init failed", "err", err)
		os.Exit(1)
	}
	a.auth = auth

	go startWatcher(ctx, b, dynClient)
	go startPodWatcher(ctx, b, dynClient)
	tc, err := a.startCleanupWorker(ctx)
	if err != nil {
		slog.Error("temporal cleanup init failed", "err", err)
		os.Exit(1)
	}
	a.temporal = tc
	go auth.tickets.startSweeper(ctx)
	go keepFresh(ctx, "sandbox pins", a.sandboxPins.refresh)
	go keepFresh(ctx, "store baseline", a.storeBaseline.refresh)

	api := http.NewServeMux()
	api.HandleFunc("GET /api/workspaces", a.handleListWorkspaces)
	api.HandleFunc("GET /api/workspaces/{name}/resources", a.handleListResources)
	api.HandleFunc("POST /api/workspaces", a.handleCreateWorkspace)
	api.HandleFunc("POST /api/workspaces/{name}/resources", a.handleCreateResource)
	api.HandleFunc("PATCH /api/workspaces/{name}/resources/{resource}", a.handleEditResource)
	api.HandleFunc("DELETE /api/workspaces/{name}", a.handleDeleteWorkspace)
	api.HandleFunc("DELETE /api/workspaces/{name}/resources/{resource}", a.handleDeleteResource)
	api.HandleFunc("GET /api/workspaces/{name}/resources/{resource}/values", a.handleGetResourceValues)
	api.HandleFunc("GET /api/schema/{kind}", a.handleGetSchema)
	api.HandleFunc("GET /api/status/watch", a.handleStatusWatch)
	api.HandleFunc("POST /api/status/watch/ticket", a.handleIssueSSETicket)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /metrics", a.handleMetrics)
	// Guest endpoints - no auth required; registered before the catch-all.
	mux.HandleFunc("GET /api/guest/workspaces", a.handleListGuestWorkspaces)
	mux.HandleFunc("GET /api/guest/locations", a.handleGuestLocations)
	mux.HandleFunc("GET /api/guest/baseline", a.handleGuestBaseline)
	mux.HandleFunc("POST /api/guest/workspaces", a.handleCreateGuestWorkspace)
	mux.HandleFunc("POST /api/guest/workspaces/{name}/resources/batch", a.handleCreateGuestResourceBatch)
	mux.HandleFunc("PATCH /api/guest/workspaces/{name}/resources/{resource}", a.handlePatchGuestResource)
	mux.HandleFunc("POST /api/guest/workspaces/{name}/phases", a.handleRecordGuestPhase)
	mux.HandleFunc("GET /api/guest/workspaces/{name}/cleanup", a.handleGuestCleanup)
	mux.Handle("/", auth.requireAuth(api))

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      requestLogger(mux),
		BaseContext:  func(_ net.Listener) context.Context { return ctx },
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 0, // SSE requires no write timeout
		IdleTimeout:  120 * time.Second,
	}

	slog.Info("launchpad-api starting", "port", port)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("launchpad-api shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown", "err", err)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		// Skip healthz to avoid log noise from readiness probes.
		if r.URL.Path == "/healthz" {
			return
		}

		ip := r.Header.Get("X-Forwarded-For")
		if ip == "" {
			ip = r.RemoteAddr
		}

		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration", time.Since(start).String(),
			"ip", ip,
		)
	})
}

// handleCreateResource validates the request, renders YAML, and writes to GitHub.
func (a *app) handleCreateResource(w http.ResponseWriter, r *http.Request) {
	if !requireContributor(w, r) {
		return
	}
	tenant := r.PathValue("name")
	if !validWorkspaceName.MatchString(tenant) {
		http.Error(w, "invalid workspace name", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req writeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	req.Workspace = tenant

	// Always the tenant. The workloads AppProject allows every workspace namespace,
	// so a caller-chosen value would deploy into another workspace.
	if req.Params == nil {
		req.Params = map[string]any{}
	}
	req.Params["namespace"] = tenant

	if err := validate(req); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	// Ensure namespace.yaml exists for this tenant.
	nsPath := fmt.Sprintf("%s/namespace.yaml", tenant)
	if err := a.gh.createFile(ctx, nsPath, fmt.Sprintf("chore: ensure namespace for %s", tenant), RenderNamespace(tenant)); err != nil && !errors.Is(err, errExists) {
		slog.Error("create namespace", "err", err)
		http.Error(w, "failed to write namespace", http.StatusInternalServerError)
		return
	}

	yaml, err := RenderResource(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}

	resourcePath := fmt.Sprintf("%s/%s.yaml", tenant, req.Name)
	commitMsg := fmt.Sprintf("feat(%s): add %s %s", tenant, req.Kind, req.Name)
	err = a.gh.createFile(ctx, resourcePath, commitMsg, yaml)
	if errors.Is(err, errExists) {
		http.Error(w, fmt.Sprintf("%s already exists in this workspace. Pick another name", req.Name), http.StatusConflict)
		return
	}
	if err != nil {
		slog.Error("create resource", "err", err)
		http.Error(w, "failed to write resource", http.StatusInternalServerError)
		return
	}
	a.forgetResources(tenant)

	slog.Info("committed", "path", resourcePath)
	w.WriteHeader(http.StatusAccepted)
}

// handleIssueSSETicket exchanges the caller's real Bearer token (already
// validated by requireAuth) for a short-lived, single-use ticket that the
// frontend can safely put in the /api/status/watch URL - EventSource has no
// way to send an Authorization header, so this avoids ever logging or
// exposing the real token in a URL.
func (a *app) handleIssueSSETicket(w http.ResponseWriter, r *http.Request) {
	roles, _ := r.Context().Value(rolesKey).([]string)
	ticket, err := a.auth.tickets.mint(roles)
	if err != nil {
		slog.Error("mint SSE ticket", "err", err)
		http.Error(w, "failed to issue ticket", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"ticket": ticket})
}

// handleStatusWatch streams K8s XR status events to the client as SSE.
func (a *app) handleStatusWatch(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	contributor := isContributor(r)
	ch := a.bcast.subscribe()
	defer a.bcast.unsubscribe(ch)

	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprintf(w, ": heartbeat\n\n")
			flusher.Flush()
		case s := <-ch:
			if !contributor {
				s = publicStatus(s)
			}
			data, err := json.Marshal(s)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// handleDeleteResource removes a resource YAML file from the GitHub repo.
func (a *app) handleDeleteResource(w http.ResponseWriter, r *http.Request) {
	if !requireContributor(w, r) {
		return
	}
	tenant := r.PathValue("name")
	resource := r.PathValue("resource")
	if !validWorkspaceName.MatchString(tenant) || !validWorkspaceName.MatchString(resource) || isInfraFile(resource+".yaml") {
		http.Error(w, "invalid workspace or resource name", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	path := fmt.Sprintf("%s/%s.yaml", tenant, resource)
	commitMsg := fmt.Sprintf("chore(%s): delete %s", tenant, resource)
	if err := a.gh.deleteFile(ctx, path, commitMsg); err != nil {
		slog.Error("delete resource", "err", err)
		http.Error(w, "failed to delete resource", http.StatusInternalServerError)
		return
	}

	a.forgetResources(tenant)
	slog.Info("deleted", "path", path)
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		slog.Error("required env var not set", "key", key)
		os.Exit(1)
	}
	return v
}
