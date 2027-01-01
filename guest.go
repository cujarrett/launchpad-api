package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	guestPrefix   = "guest-"
	guestTTL      = 10 * time.Minute
	guestMaxCount = 12
	// A normal run records phases 0-4 and done, plus a reset per retry.
	guestMaxPhaseWrites = 20
	// Three copy counts and four store switches. Ten covers trying each and putting most back.
	guestMaxPatchWrites = 10
	guestMaxReplicas    = 3
)

// A sandbox name is one word from each list, the same lists the Launchpad UI picks from.
// The name shows on the public home page, in commit messages and in Kubernetes object names.
// A fixed list means a visitor never chooses that text.
var (
	guestWords1 = []string{
		"atomic", "banana", "blazing", "chrome", "cosmic", "disco", "electric", "frozen",
		"fuzzy", "golden", "haunted", "jazzy", "laser", "magic", "midnight", "neon",
		"phantom", "quantum", "rubber", "shadow", "silver", "turbo", "velvet",
	}
	guestWords2 = []string{
		"anvil", "burrito", "cactus", "cannon", "factory", "hamster", "jelly", "llama",
		"napkin", "penguin", "pickle", "pirate", "pretzel", "rocket", "spatula", "taco",
		"toaster", "tornado", "volcano", "waffle", "wizard",
	}
)

// isGuestName guards every guest path value. Only names the word lists can make pass.
// That rules out "..", slashes and query strings, which GitHub would otherwise resolve.
// It also means a made-up name is refused before any GitHub or Temporal call.
func isGuestName(name string) bool {
	rest, ok := strings.CutPrefix(name, guestPrefix)
	if !ok {
		return false
	}
	w1, w2, ok := strings.Cut(rest, "-")
	return ok && slices.Contains(guestWords1, w1) && slices.Contains(guestWords2, w2)
}

// requireLiveGuest reports whether name is a running sandbox, or writes the error response.
// It reads the list in memory, so an unknown name costs no GitHub call.
func (a *app) requireLiveGuest(ctx context.Context, w http.ResponseWriter, name string) bool {
	if !isGuestName(name) {
		http.Error(w, "not a guest workspace", http.StatusForbidden)
		return false
	}
	items, err := a.loadWorkspaces(ctx)
	if err != nil {
		slog.Error("find guest workspace: load workspaces", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return false
	}
	i := slices.IndexFunc(items, func(ws workspace) bool { return ws.Name == name })
	if i < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return false
	}
	if time.Now().After(items[i].expiresAt()) {
		http.Error(w, "guest workspace has expired", http.StatusGone)
		return false
	}
	return true
}

// loadGuests is the sandboxes in the workspace list, oldest first.
func (a *app) loadGuests(ctx context.Context) ([]workspace, error) {
	items, err := a.loadWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	guests := slices.DeleteFunc(slices.Clone(items), func(ws workspace) bool { return !ws.isGuest() })
	slices.SortStableFunc(guests, func(a, b workspace) int { return strings.Compare(a.CreatedAt, b.CreatedAt) })
	return guests, nil
}

type guestWorkspaceJSON struct {
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt"`
	ExpiresAt string `json:"expiresAt"`
	// BuildSeconds is the time from the Build click to live. Left out until the build finishes.
	BuildSeconds int `json:"buildSeconds,omitempty"`
}

// buildTime is the time from the Build click (phase 0) to done.
// The server stamps both times, so a browser cannot choose them.
func buildTime(clickedAt, doneAt string) (time.Duration, bool) {
	start, err1 := time.Parse(time.RFC3339, clickedAt)
	end, err2 := time.Parse(time.RFC3339, doneAt)
	if err1 != nil || err2 != nil || !end.After(start) {
		return 0, false
	}
	return end.Sub(start), true
}

// handleListGuestWorkspaces returns all live guest workspaces with expiry info.
func (a *app) handleListGuestWorkspaces(w http.ResponseWriter, r *http.Request) {
	// Sandbox pages on <name>.mattjarrett.dev read their own expiry from here for a countdown.
	// The list is already public and sends no credentials, so any origin may read it.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	guests, err := a.loadGuests(r.Context())
	if err != nil {
		slog.Error("list guest workspaces", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	out := make([]guestWorkspaceJSON, len(guests))
	for i, ws := range guests {
		took, _ := buildTime(ws.PhaseTimes["0"], a.guestDoneAt(ws))
		out[i] = guestWorkspaceJSON{
			Name:         ws.Name,
			CreatedAt:    ws.CreatedAt,
			ExpiresAt:    ws.expiresAt().Format(time.RFC3339),
			BuildSeconds: int(took.Seconds()),
		}
	}
	writeJSON(w, out)
}

// handleCreateGuestWorkspace creates a guest-<name> workspace (no auth required).
// The body names the workspace and its demo: {"name":"cosmic-factory","kind":"Api"}.
// The demo lands in the same commit, so the 10-minute clock starts with the build.
func (a *app) handleCreateGuestWorkspace(w http.ResponseWriter, r *http.Request) {
	// A visitor who leaves mid-create must not stop it, or the cap would miss the sandbox.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	defer cancel()

	var body struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1*1024)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if body.Kind != "Api" && body.Kind != "WorkflowSpace" {
		http.Error(w, fmt.Sprintf("kind %q is not available in guest workspaces", body.Kind), http.StatusUnprocessableEntity)
		return
	}
	// The browser picks the name, so its page can open before this call returns.
	// Only a pair from the server's word lists is accepted.
	fullName := guestPrefix + strings.TrimSpace(body.Name)
	if !isGuestName(fullName) {
		http.Error(w, "invalid or missing workspace name", http.StatusBadRequest)
		return
	}

	a.guestCreateMu.Lock()
	defer a.guestCreateMu.Unlock()

	existing, err := a.loadGuests(ctx)
	if err != nil {
		slog.Error("create guest workspace: check cap", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	if len(existing) >= guestMaxCount {
		http.Error(w, fmt.Sprintf("all %d sandboxes are in use - try again in a few minutes", guestMaxCount), http.StatusTooManyRequests)
		return
	}
	if slices.ContainsFunc(existing, func(ws workspace) bool { return ws.Name == fullName }) {
		// Name is valid but already taken - tell the client so it can reroll.
		http.Error(w, "that name is already in use - try another name", http.StatusConflict)
		return
	}

	// Phase 0 is the click. The browser's own phase 0 write can land before this commit does.
	now := time.Now().UTC().Format(time.RFC3339)
	created := workspace{Name: fullName, CreatedAt: now, PhaseTimes: map[string]string{"0": now}}
	metaYAML, err := yaml.Marshal(created.guestMeta)
	if err != nil {
		slog.Error("create guest workspace: write metadata", "workspace", fullName, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	demoFiles, demoNames, err := a.demoImages.renderGuestDemo(fullName, body.Kind)
	if err != nil {
		slog.Error("create guest workspace: render demo", "workspace", fullName, "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	var demoResources []resourceJSON
	for _, f := range demoFiles {
		if res := parseXR([]byte(f.Content)); res != nil {
			demoResources = append(demoResources, *res)
		}
	}

	// The page asks for this workspace's resources while the commit below is still in
	// flight, when GitHub has no such directory. An empty list is the right answer until then.
	a.cacheResources(fullName, []resourceJSON{}, guestResourcesTTL)

	// Everything lands in one commit. A namespace without its guest.yaml would be missing
	// from the list, so its name could be handed out again while it still runs.
	files := append([]batchFile{
		{Path: fullName + "/namespace.yaml", Content: RenderNamespace(fullName)},
		{Path: fullName + "/guest.yaml", Content: string(metaYAML)},
	}, demoFiles...)
	commitMsg := fmt.Sprintf("feat: create guest workspace %s (%s)", fullName, strings.Join(demoNames, ", "))
	if err := a.gh.upsertFilesAtomic(ctx, files, commitMsg); err != nil {
		slog.Error("create guest workspace", "workspace", fullName, "err", err)
		http.Error(w, "failed to create workspace", http.StatusInternalServerError)
		return
	}
	// GitHub can list a new directory without its files for a moment, and the page reads
	// its cards straight after this returns. Only this API writes these files, so what it
	// just wrote stays right until the sandbox expires.
	a.cacheResources(fullName, demoResources, guestTTL)
	a.workspaces.record(fullName, &created)

	// The cleanup timer starts now. If this fails, the next sweep starts it.
	if a.temporal != nil {
		if err := startCleanup(ctx, a.temporal, fullName, created.expiresAt()); err != nil {
			slog.Error("create guest workspace: start cleanup", "workspace", fullName, "err", err)
		}
	}

	slog.Info("created guest workspace", "name", fullName)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, guestWorkspaceJSON{Name: fullName, CreatedAt: now, ExpiresAt: created.expiresAt().Format(time.RFC3339)})
}

// demoImages are the containers the two demos run.
type demoImages struct {
	api, spa, workflow string
}

// guestStores is what a sandbox's Api connects to.
type guestStores struct {
	Cache   bool `json:"withCache"`
	Sql     bool `json:"withSql"`
	NoSql   bool `json:"withNoSql"`
	Storage bool `json:"withStorage"`
}

// guestFileSuffix names each demo resource after its sandbox, such as cosmic-taco-api.
var guestFileSuffix = map[string]string{
	"Api":           "-api",
	"Spa":           "-spa",
	"Sql":           "-sql",
	"NoSql":         "-nosql",
	"ObjectStorage": "-store",
	"WorkflowSpace": "-workflow-space",
}

// renderGuestDemo renders every resource of one demo, and returns their names too.
func (img demoImages) renderGuestDemo(workspaceName, demo string) ([]batchFile, []string, error) {
	plan := []string{"ObjectStorage", "Sql", "NoSql", "Spa", "Api"}
	if demo == "WorkflowSpace" {
		// The demo-workflow image runs as the Api, so the pair is the whole demo.
		plan = []string{"WorkflowSpace", "Api"}
	}

	slug := strings.TrimPrefix(workspaceName, guestPrefix)
	files := make([]batchFile, 0, len(plan))
	names := make([]string, 0, len(plan))
	for _, kind := range plan {
		var params map[string]any
		switch {
		case kind == "Api" && demo == "WorkflowSpace":
			params = guestAPIParams(workspaceName, img.workflow)
			// Two workers, so one can take over when the other is unplugged.
			params["replicas"] = 2
			params["workflowSpaceRef"] = slug + guestFileSuffix["WorkflowSpace"]
		case kind == "Api":
			params = guestStoreParams(workspaceName, img.api, guestStores{Cache: true, Sql: true, NoSql: true, Storage: true})
		default:
			params = img.guestParams(workspaceName, kind)
		}
		name := slug + guestFileSuffix[kind]
		rendered, err := RenderResource(writeRequest{Workspace: workspaceName, Kind: kind, Name: name, Params: params})
		if err != nil {
			return nil, nil, fmt.Errorf("render %s: %w", kind, err)
		}
		files = append(files, batchFile{Path: fmt.Sprintf("%s/%s.yaml", workspaceName, name), Content: rendered})
		names = append(names, name)
	}
	return files, names, nil
}

// guestAPIParams are the settings every sandbox Api shares.
// The public host is the sandbox name, such as cosmic-taco-api.mattjarrett.dev.
// Kyverno in the homelab repo holds a sandbox to that host and the Spa's.
func guestAPIParams(workspaceName, image string) map[string]any {
	return map[string]any{
		"namespace": workspaceName,
		"image":     image,
		"port":      8080,
		"host":      strings.TrimPrefix(workspaceName, guestPrefix) + "-api.mattjarrett.dev",
	}
}

// guestStoreParams are the settings of the Api in the app demo, connected to the given stores.
func guestStoreParams(workspaceName, image string, stores guestStores) map[string]any {
	slug := strings.TrimPrefix(workspaceName, guestPrefix)
	p := guestAPIParams(workspaceName, image)
	p["readinessCheckPath"] = "/readyz"
	p["callerSpa"] = slug + guestFileSuffix["Spa"]
	if stores.Cache {
		p["cache"] = true
	}
	if stores.Sql {
		p["sqlRef"] = slug + guestFileSuffix["Sql"]
	}
	if stores.NoSql {
		p["nosqlRef"] = slug + guestFileSuffix["NoSql"]
	}
	if stores.Storage {
		p["objectStorageRefs"] = slug + guestFileSuffix["ObjectStorage"]
	}
	return p
}

// guestParams are the settings of every other demo resource. The guest chooses none of them.
func (img demoImages) guestParams(workspaceName, kind string) map[string]any {
	slug := strings.TrimPrefix(workspaceName, guestPrefix)
	p := map[string]any{"namespace": workspaceName}
	switch kind {
	case "Spa":
		p["image"] = img.spa
		p["host"] = slug + ".mattjarrett.dev"
		// The page calls its API at /api/ on its own address.
		p["proxiedApi"] = slug + guestFileSuffix["Api"]
		// demo-spa uses inline <style>/<script>, and reads its countdown from Launchpad.
		p["contentSecurityPolicy"] = "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self' https://*.mattjarrett.dev; frame-ancestors 'none'; base-uri 'self';"
	case "Sql":
		p["backend"] = "private-cloud"
		p["dataRetention"] = "delete"
		p["storageSize"] = "1Gi"
	case "NoSql", "ObjectStorage":
		p["dataRetention"] = "delete"
	case "WorkflowSpace":
		p["description"] = "Launchpad sandbox " + workspaceName
	}
	return p
}

// handlePatchGuestResource re-renders a guest Api with a new number of copies and new connections.
// Body: { replicas: 1-3, withCache, withSql, withNoSql, withStorage: bool }.
// Every call sends all five.
// A missing replicas means one copy. Returns 204 on success.
func (a *app) handlePatchGuestResource(w http.ResponseWriter, r *http.Request) {
	workspaceName := r.PathValue("name")
	resourceName := r.PathValue("resource")

	if !validWorkspaceName.MatchString(resourceName) || !strings.HasSuffix(resourceName, guestFileSuffix["Api"]) {
		http.Error(w, "only Api resources can be patched", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1*1024)
	var req struct {
		Replicas int `json:"replicas"`
		guestStores
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	replicas := cmp.Or(req.Replicas, 1)
	if replicas < 1 || replicas > guestMaxReplicas {
		http.Error(w, fmt.Sprintf("a sandbox API runs 1 to %d copies", guestMaxReplicas), http.StatusUnprocessableEntity)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	if !a.requireLiveGuest(ctx, w, workspaceName) {
		return
	}

	resourcePath := fmt.Sprintf("%s/%s.yaml", workspaceName, resourceName)
	current, err := a.gh.fileContent(ctx, resourcePath)
	if errors.Is(err, errNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		slog.Error("patch guest resource: read", "path", resourcePath, "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	// Re-rendering would swap the demo-workflow image for demo-api.
	if res := parseXR(current); res == nil || res.Spec["workflowSpaceRef"] != nil {
		http.Error(w, "the workflow demo's API can't be changed", http.StatusConflict)
		return
	}

	params := guestStoreParams(workspaceName, a.demoImages.api, req.guestStores)
	params["replicas"] = replicas
	rendered, err := RenderResource(writeRequest{Workspace: workspaceName, Kind: "Api", Name: resourceName, Params: params})
	if err != nil {
		slog.Error("patch guest resource: render", "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	// Saving the settings the Api already has changes nothing, so it costs no commit.
	if rendered == string(current) {
		a.updateCachedResource(workspaceName, rendered)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.takeGuestPatchWrite(workspaceName) {
		http.Error(w, "this sandbox has used all its changes", http.StatusTooManyRequests)
		return
	}

	commitMsg := fmt.Sprintf("feat: change guest API %s/%s", workspaceName, resourceName)
	if err := a.gh.upsertFile(ctx, resourcePath, commitMsg, rendered); err != nil {
		// The commit can land even when the answer is lost, so the next read asks GitHub.
		a.forgetResources(workspaceName)
		slog.Error("patch guest resource: upsert", "workspace", workspaceName, "name", resourceName, "err", err)
		http.Error(w, "failed to update resource", http.StatusInternalServerError)
		return
	}

	a.updateCachedResource(workspaceName, rendered)
	slog.Info("patched guest resource", "workspace", workspaceName, "name", resourceName, "replicas", replicas, "stores", req.guestStores)
	w.WriteHeader(http.StatusNoContent)
}

// updateCachedResource puts one file's new content in the cached list.
// GitHub can serve the old file for a moment after a commit.
func (a *app) updateCachedResource(workspaceName, content string) {
	updated := parseXR([]byte(content))
	if updated == nil {
		return
	}
	a.resourceCacheMu.Lock()
	defer a.resourceCacheMu.Unlock()
	entry, ok := a.resourceCache[workspaceName]
	if !ok {
		return
	}
	entry.resources = slices.Clone(entry.resources)
	for i, res := range entry.resources {
		if res.Name == updated.Name {
			entry.resources[i] = *updated
		}
	}
	a.resourceCache[workspaceName] = entry
}

// handleRecordGuestPhase records a phase timestamp in guest.yaml.
// Called by the SPA as each provisioning phase transitions, so timings persist
// across browsers and users. Body: { "phase": "1" }. No auth required.
func (a *app) handleRecordGuestPhase(w http.ResponseWriter, r *http.Request) {
	workspaceName := r.PathValue("name")

	r.Body = http.MaxBytesReader(w, r.Body, 256)
	var req struct {
		Phase string `json:"phase"`
		Done  bool   `json:"done"`
		Reset bool   `json:"reset"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	// Validate phase is a single digit 0-4 or empty (done path uses Done:true instead).
	// Prevents injection into YAML keys and the git commit message.
	validPhases := map[string]bool{"0": true, "1": true, "2": true, "3": true, "4": true, "": true}
	if !validPhases[req.Phase] {
		http.Error(w, "invalid phase", http.StatusBadRequest)
		return
	}

	if !a.requireLiveGuest(r.Context(), w, workspaceName) {
		return
	}

	// Phase times are best-effort telemetry (elapsed-time-per-stage display),
	// not something the UI needs to block on, so persist in the background.
	// A per-workspace lock keeps concurrent phase writes from racing.
	select {
	case a.guestPhaseSem <- struct{}{}:
	default:
		http.Error(w, "too many phase updates in flight", http.StatusTooManyRequests)
		return
	}
	go func() {
		defer func() { <-a.guestPhaseSem }()
		a.persistGuestPhase(context.Background(), workspaceName, req.Phase, req.Done, req.Reset)
	}()

	w.WriteHeader(http.StatusNoContent)
}

func (a *app) persistGuestPhase(ctx context.Context, workspaceName, phase string, done, reset bool) {
	lk := a.lockGuestMeta(workspaceName)
	lk.Lock()
	defer lk.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	metaPath := workspaceName + "/guest.yaml"
	content, err := a.gh.fileContent(ctx, metaPath)
	if err != nil {
		slog.Warn("record guest phase: workspace not found", "workspace", workspaceName, "err", err)
		// Callers pick the name, so drop its lock rather than keep one per guess.
		a.forgetGuestMeta(workspaceName)
		return
	}

	raw, err := parseGuestMeta(content)
	if err != nil {
		slog.Warn("record guest phase: parse metadata", "workspace", workspaceName, "err", err)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	// A commit that produced no resources didn't start the run the user is
	// watching. Phase times are write-once, so a failed attempt would otherwise
	// pin the clock to itself and the retry would inherit its start time.
	changed := false
	if reset {
		changed = len(raw.PhaseTimes) > 0 || raw.DoneAt != ""
		raw.PhaseTimes = nil
		raw.DoneAt = ""
	} else if done {
		if raw.DoneAt == "" {
			raw.DoneAt = cmp.Or(a.guestReadyAt(workspaceName, raw.CreatedAt), now)
			changed = true
		}
	} else if phase != "" {
		if raw.PhaseTimes == nil {
			raw.PhaseTimes = make(map[string]string)
		}
		if _, exists := raw.PhaseTimes[phase]; !exists {
			raw.PhaseTimes[phase] = now
			changed = true
		}
	}
	if !changed {
		return
	}
	if !a.takeGuestPhaseWrite(workspaceName) {
		slog.Warn("record guest phase: write limit reached", "workspace", workspaceName)
		return
	}

	updated, err := yaml.Marshal(raw)
	if err != nil {
		slog.Warn("record guest phase: serialize metadata", "workspace", workspaceName, "err", err)
		return
	}
	msg := "chore: record phase " + phase + " for " + workspaceName
	if reset {
		msg = "chore: reset phase times for " + workspaceName
	}
	if err := a.gh.upsertFile(ctx, metaPath, msg, string(updated)); err != nil {
		slog.Warn("record guest phase: upsert", "workspace", workspaceName, "phase", phase, "err", err)
		return
	}
	if done {
		a.recordGuestReady(ctx, workspaceName, raw.PhaseTimes["0"], raw.DoneAt)
	}
}

// guestReadyAt is when the cluster saw a sandbox finish, or empty while it builds.
// It needs no open page, so closing the tab never loses the build time.
func (a *app) guestReadyAt(workspaceName, createdAt string) string {
	if a.bcast == nil {
		return ""
	}
	// A name can be used again, so a time from before this sandbox is not its own.
	if t := a.bcast.readyAt(workspaceName); t > createdAt {
		return t
	}
	return ""
}

// guestDoneAt is when a sandbox's build finished, or empty while it runs.
func (a *app) guestDoneAt(ws workspace) string {
	return cmp.Or(ws.DoneAt, a.guestReadyAt(ws.Name, ws.CreatedAt))
}

type guestReady struct {
	demo    string
	seconds float64
}

// recordGuestReady keeps the build time of a finished sandbox for the metrics page.
func (a *app) recordGuestReady(ctx context.Context, workspaceName, clickedAt, doneAt string) {
	took, ok := buildTime(clickedAt, doneAt)
	if !ok {
		return
	}
	entries, err := a.gh.listDir(ctx, workspaceName)
	if err != nil {
		slog.Warn("record guest ready: list workspace", "workspace", workspaceName, "err", err)
		return
	}
	demo := "api"
	for _, e := range entries {
		if strings.HasSuffix(e.Name, "-workflow-space.yaml") {
			demo = "workflow"
		}
	}
	a.readyMu.Lock()
	defer a.readyMu.Unlock()
	if a.readyTimes == nil {
		a.readyTimes = map[string]guestReady{}
	}
	a.readyTimes[workspaceName] = guestReady{demo: demo, seconds: took.Seconds()}
}

// writeGuestReady writes one gauge per workspace that has finished a build.
func (a *app) writeGuestReady(w io.Writer) {
	a.readyMu.Lock()
	defer a.readyMu.Unlock()
	names := make([]string, 0, len(a.readyTimes))
	for name := range a.readyTimes {
		names = append(names, name)
	}
	sort.Strings(names)
	_, _ = fmt.Fprintf(w, "# HELP launchpad_guest_ready_seconds Seconds from a guest's Build click to the whole demo ready.\n"+
		"# TYPE launchpad_guest_ready_seconds gauge\n")
	for _, name := range names {
		r := a.readyTimes[name]
		_, _ = fmt.Fprintf(w, "launchpad_guest_ready_seconds{workspace=%q,demo=%q} %g\n", name, r.demo, r.seconds)
	}
}

// staleGuestSweepThreshold is how many sweeps (a minute apart) a workspace can
// have a missing or unreadable guest.yaml before it's removed as a leftover from an
// interrupted delete. A workspace genuinely mid-creation resolves within seconds.
const staleGuestSweepThreshold = 3

func (a *app) recordStaleGuestMiss(name string) int {
	a.staleGuestMu.Lock()
	defer a.staleGuestMu.Unlock()
	if a.staleGuestMisses == nil {
		a.staleGuestMisses = map[string]int{}
	}
	a.staleGuestMisses[name]++
	return a.staleGuestMisses[name]
}

func (a *app) clearStaleGuestMisses(name string) {
	a.staleGuestMu.Lock()
	defer a.staleGuestMu.Unlock()
	delete(a.staleGuestMisses, name)
}

// deleteGuestWorkspaceFiles deletes every file in the guest workspace directory in one commit.
// ArgoCD and Crossplane cascade from there. It runs as a Temporal activity, which
// retries it until it succeeds. A directory that is already gone is a success,
// so a second run, from a retry or another replica, commits nothing.
func (a *app) deleteGuestWorkspaceFiles(ctx context.Context, name string) error {
	defer a.forgetGuestMeta(name)
	defer a.forgetResources(name)

	entries, err := a.gh.listDir(ctx, name)
	if err != nil {
		slog.Error("guest cleanup: list dir", "workspace", name, "err", err)
		return err
	}
	// Every file goes in the same commit. ArgoCD never sees the sandbox without its
	// namespace.yaml, which it would re-create untracked and then leave behind.
	var files []batchFile
	for _, e := range entries {
		if e.Type == "file" {
			files = append(files, batchFile{Path: e.Path, Delete: true})
		}
	}
	if len(files) == 0 {
		a.workspaces.record(name, nil)
		return nil
	}
	if err := a.gh.upsertFilesAtomic(ctx, files, "chore: cleanup expired guest workspace "+name); err != nil {
		// Temporal retries the whole delete.
		slog.Error("guest cleanup: delete files", "workspace", name, "err", err)
		return fmt.Errorf("guest cleanup: %s not cleaned", name)
	}
	a.workspaces.record(name, nil)
	slog.Info("guest cleanup: workspace cleaned", "workspace", name)
	return nil
}

// handleMetrics serves the Prometheus metrics page, all from memory.
func (a *app) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	// Written before the list is needed, so it is scraped even when GitHub refuses the token.
	_, _ = fmt.Fprintf(w, "# HELP launchpad_github_auth_failures_total GitHub API responses with status 401.\n"+
		"# TYPE launchpad_github_auth_failures_total counter\n"+
		"launchpad_github_auth_failures_total %d\n", a.gh.authFailures.Load())
	a.writeGuestReady(w)
	a.writeGuestCleanup(w)

	guests, err := a.loadGuests(r.Context())
	if err != nil {
		slog.Error("metrics: load guest workspaces", "err", err)
		return
	}
	live, resources := 0, 0
	for _, ws := range guests {
		if time.Now().After(ws.expiresAt()) {
			continue
		}
		live++
		if a.bcast != nil {
			resources += a.bcast.resourceCount(ws.Name)
		}
	}
	_, _ = fmt.Fprintf(w, "# HELP launchpad_guest_workspace_count Number of active guest workspaces.\n"+
		"# TYPE launchpad_guest_workspace_count gauge\n"+
		"launchpad_guest_workspace_count %d\n"+
		"# HELP launchpad_guest_resource_count Total resources across all active guest workspaces.\n"+
		"# TYPE launchpad_guest_resource_count gauge\n"+
		"launchpad_guest_resource_count %d\n", live, resources)
}
