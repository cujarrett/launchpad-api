package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	guestPrefix   = "guest-"
	guestTTL      = 10 * time.Minute
	guestMaxCount = 5
	// A normal run records phases 0-4 and done, plus a reset per retry.
	guestMaxPhaseWrites = 20
	// The connections editor has two switches, so four states. Six covers trying each.
	guestMaxPatchWrites = 6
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

// requireLiveGuest finds a running sandbox, or writes the error response and reports false.
// It reads the cached guest list, so an unknown name costs no GitHub call.
func (a *app) requireLiveGuest(ctx context.Context, w http.ResponseWriter, name string) (guestWorkspaceJSON, bool) {
	if !isGuestName(name) {
		http.Error(w, "not a guest workspace", http.StatusForbidden)
		return guestWorkspaceJSON{}, false
	}
	workspaces, err := a.loadGuestWorkspaces(ctx)
	if err != nil {
		slog.Error("find guest workspace: load workspaces", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return guestWorkspaceJSON{}, false
	}
	for _, ws := range workspaces {
		if ws.Name != name {
			continue
		}
		expiry, err := time.Parse(time.RFC3339, ws.ExpiresAt)
		if err != nil || time.Now().After(expiry) {
			http.Error(w, "guest workspace has expired", http.StatusGone)
			return guestWorkspaceJSON{}, false
		}
		return ws, true
	}
	http.Error(w, "not found", http.StatusNotFound)
	return guestWorkspaceJSON{}, false
}

type guestWorkspaceJSON struct {
	Name      string `json:"name"`
	Slot      string `json:"slot"`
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
	// Sandbox pages on demo{n}.mattjarrett.dev read their own expiry from here for a countdown.
	// The list is already public and sends no credentials, so any origin may read it.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	workspaces, err := a.loadGuestWorkspaces(r.Context())
	if err != nil {
		slog.Error("list guest workspaces", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	writeJSON(w, workspaces)
}

// guestSlots are the fixed DNS slots - each maps to a pre-configured public hostname.
// Slots are assigned at workspace creation time and stored in guest.yaml.
var guestSlots = []string{
	"demo1",
	"demo2",
	"demo3",
	"demo4",
	"demo5",
}

// handleCreateGuestWorkspace creates a guest-<name> workspace (no auth required).
// The body names the workspace and, optionally, its demo: {"name":"cosmic-factory","kind":"Api"}.
// With a kind, the demo lands in the same commit, so the 10-minute clock starts with the build.
func (a *app) handleCreateGuestWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Parse optional name suggestion from body.
	var body struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1*1024)
	_ = json.NewDecoder(r.Body).Decode(&body) // ignore parse errors - name is optional
	if body.Kind != "" && body.Kind != "Api" && body.Kind != "WorkflowSpace" {
		http.Error(w, fmt.Sprintf("kind %q is not available in guest workspaces", body.Kind), http.StatusUnprocessableEntity)
		return
	}

	a.guestCreateMu.Lock()
	defer a.guestCreateMu.Unlock()

	existing, err := a.loadGuestWorkspaces(ctx)
	if err != nil {
		slog.Error("create guest workspace: check cap", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	if len(existing) >= guestMaxCount {
		http.Error(w, fmt.Sprintf("all %d demo slots are in use - try again in a few minutes", guestMaxCount), http.StatusTooManyRequests)
		return
	}

	// Pick a fun name and an available DNS slot.
	usedNames := make(map[string]bool, len(existing))
	usedSlots := make(map[string]bool, len(existing))
	for _, ws := range existing {
		usedNames[ws.Name] = true
		if ws.Slot != "" {
			usedSlots[ws.Slot] = true
		}
	}

	// The browser picks the name, so its page can open before this call returns.
	// Only a pair from the server's word lists is accepted.
	fullName := guestPrefix + strings.TrimSpace(body.Name)
	if !isGuestName(fullName) {
		http.Error(w, "invalid or missing workspace name", http.StatusBadRequest)
		return
	}
	if usedNames[fullName] {
		// Name is valid but already taken - tell the client so it can reroll.
		http.Error(w, "that name is already in use - try another name", http.StatusConflict)
		return
	}

	slot, err := pickGuestSlot(usedSlots)
	if err != nil {
		slog.Error("create guest workspace: pick slot", "err", err)
		http.Error(w, fmt.Sprintf("all %d demo slots are in use - try again in a few minutes", guestMaxCount), http.StatusTooManyRequests)
		return
	}

	now := time.Now().UTC()
	metaYAML := guestMetaYAML(now, slot, body.Kind != "")

	// namespace.yaml and guest.yaml must land together: a workspace with a
	// namespace but no guest.yaml is invisible to loadGuestWorkspaces' used-name
	// check, which lets a future create reuse this name while the leaked
	// namespace is still live in the cluster. Two independent upsertFile calls
	// used to write these concurrently, but concurrent single-file commits race
	// on the branch tip and one can 409 (see upsertFilesAtomic's doc comment).
	// Write both files in one atomic commit instead.
	nsPath := fmt.Sprintf("%s/namespace.yaml", fullName)
	metaPath := fmt.Sprintf("%s/guest.yaml", fullName)

	// The client asks for this workspace's resources while the commit below is still
	// in flight, and the directory 404s until it lands - a 502 to the browser. A new
	// workspace has no resources anyway, so seed the answer rather than 502 the wait.
	a.resourceCacheMu.Lock()
	a.resourceCache[fullName] = resourceCacheEntry{resources: []resourceJSON{}, at: time.Now()}
	a.resourceCacheMu.Unlock()

	files := []batchFile{
		{Path: nsPath, Content: RenderNamespace(fullName)},
		{Path: metaPath, Content: metaYAML},
	}
	commitMsg := "feat: create guest workspace " + fullName
	var demoResources []resourceJSON
	if body.Kind != "" {
		demoFiles, demoNames, err := renderGuestDemo(fullName, slot, fullGuestDemo(body.Kind), nil)
		if err != nil {
			slog.Error("create guest workspace: render demo", "workspace", fullName, "err", err)
			http.Error(w, "render error", http.StatusInternalServerError)
			return
		}
		files = append(files, demoFiles...)
		commitMsg += " (" + strings.Join(demoNames, ", ") + ")"
		for _, f := range demoFiles {
			if res := parseXR([]byte(f.Content)); res != nil {
				demoResources = append(demoResources, *res)
			}
		}
	}
	if err := a.gh.upsertFilesAtomic(ctx, files, commitMsg); err != nil {
		slog.Error("create guest workspace", "workspace", fullName, "err", err)
		http.Error(w, "failed to create workspace", http.StatusInternalServerError)
		return
	}
	if len(demoResources) > 0 {
		// GitHub can list a new directory without its files for a moment.
		// The page reads its cards from here straight after this returns.
		a.resourceCacheMu.Lock()
		a.resourceCache[fullName] = resourceCacheEntry{resources: demoResources, at: time.Now()}
		a.resourceCacheMu.Unlock()
	}

	created := guestWorkspaceJSON{
		Name:      fullName,
		Slot:      slot,
		CreatedAt: now.Format(time.RFC3339),
		ExpiresAt: now.Add(guestTTL).Format(time.RFC3339),
	}
	a.invalidateWorkspacesCache()
	// Seed the guest list with the new workspace rather than refetching. GitHub's
	// root listing can lag a fresh directory, which would free this slot for the
	// next create.
	a.guestListCacheMu.Lock()
	a.guestListCache = append(append([]guestWorkspaceJSON{}, existing...), created)
	a.guestListCacheAt = time.Now()
	a.guestListCacheMu.Unlock()

	// The cleanup timer starts now. If this fails, the next sweep starts it.
	if a.temporal != nil {
		if err := startCleanup(ctx, a.temporal, fullName, now.Add(guestTTL)); err != nil {
			slog.Error("create guest workspace: start cleanup", "workspace", fullName, "err", err)
		}
	}

	slog.Info("created guest workspace", "name", fullName, "slot", slot)
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, created)
}

// handleCreateGuestResourceBatch creates an Api or Spa plus any requested
// add-ons (SQL, NoSQL, object storage, a paired SPA/API) in a single atomic commit.
func (a *app) handleCreateGuestResourceBatch(w http.ResponseWriter, r *http.Request) {
	workspaceName := r.PathValue("name")

	r.Body = http.MaxBytesReader(w, r.Body, 4*1024)
	var req guestDemo
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Kind != "Api" && req.Kind != "Spa" && req.Kind != "WorkflowSpace" {
		http.Error(w, fmt.Sprintf("kind %q is not available in guest workspaces", req.Kind), http.StatusUnprocessableEntity)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	ws, ok := a.requireLiveGuest(ctx, w, workspaceName)
	if !ok {
		return
	}
	wsSlot := ws.Slot
	entries, err := a.gh.listDir(ctx, workspaceName)
	if err != nil {
		slog.Error("create guest resource batch: list files", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	// Each sandbox runs one demo. Without this, a repeat build adds a second copy of everything.
	for _, e := range entries {
		if !isInfraFile(e.Name) {
			http.Error(w, "this sandbox already has its demo - reload to see it", http.StatusConflict)
			return
		}
	}

	files, createdNames, err := renderGuestDemo(workspaceName, wsSlot, req, entries)
	if err != nil {
		slog.Error("create guest resource batch: render", "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	commitMsg := fmt.Sprintf("feat: create guest resources %s (%s)", workspaceName, strings.Join(createdNames, ", "))
	if err := a.gh.upsertFilesAtomic(ctx, files, commitMsg); err != nil {
		slog.Error("create guest resource batch", "workspace", workspaceName, "names", createdNames, "err", err)
		http.Error(w, "failed to create resources", http.StatusInternalServerError)
		return
	}
	// The sandbox held no resources until now, so these files are its whole list.
	resources := make([]resourceJSON, 0, len(files))
	for _, f := range files {
		if res := parseXR([]byte(f.Content)); res != nil {
			resources = append(resources, *res)
		}
	}
	a.resourceCacheMu.Lock()
	a.resourceCache[workspaceName] = resourceCacheEntry{resources: resources, at: time.Now()}
	a.resourceCacheMu.Unlock()

	slog.Info("created guest resources", "workspace", workspaceName, "names", createdNames)
	w.WriteHeader(http.StatusCreated)
}

// guestMetaYAML is a new sandbox's guest.yaml.
func guestMetaYAML(now time.Time, slot string, withDemo bool) string {
	meta := fmt.Sprintf("createdAt: %q\nslot: %q\n", now.Format(time.RFC3339), slot)
	if withDemo {
		// Phase 0 is the click. The browser's own phase 0 write can land before this commit does.
		meta += fmt.Sprintf("phaseTimes:\n    \"0\": %q\n", now.Format(time.RFC3339))
	}
	return meta
}

// guestDemo is the demo a guest asked for. Only kind comes from the guest picker.
// The add-on flags exist for the batch endpoint.
type guestDemo struct {
	Kind        string `json:"kind"`
	WithCache   bool   `json:"withCache"`
	WithSql     bool   `json:"withSql"`
	WithNoSql   bool   `json:"withNoSql"`
	WithStorage bool   `json:"withStorage"`
	WithSpa     bool   `json:"withSpa"`
	WithApi     bool   `json:"withApi"`
}

// fullGuestDemo is the whole demo a picker card promises.
func fullGuestDemo(kind string) guestDemo {
	if kind == "Api" {
		return guestDemo{Kind: kind, WithCache: true, WithSql: true, WithNoSql: true, WithStorage: true, WithSpa: true}
	}
	return guestDemo{Kind: kind}
}

// renderGuestDemo renders every file of one demo, ready for a single atomic commit.
// entries is what the workspace already holds, so names and refs account for it.
func renderGuestDemo(workspaceName, slot string, req guestDemo, entries []ghEntry) ([]batchFile, []string, error) {
	// The ordered plan of kinds to create, mirroring the guest-create UI.
	var plan []string
	switch req.Kind {
	case "Api":
		if req.WithStorage {
			plan = append(plan, "ObjectStorage")
		}
		if req.WithSql {
			plan = append(plan, "Sql")
		}
		if req.WithNoSql {
			plan = append(plan, "NoSql")
		}
		if req.WithSpa {
			plan = append(plan, "Spa")
		}
		plan = append(plan, "Api")
	case "Spa":
		if req.WithApi {
			plan = append(plan, "Api")
		}
		plan = append(plan, "Spa")
	case "WorkflowSpace":
		// The demo-workflow image runs as the Api, so the pair is the whole demo.
		// It takes no add-ons, whatever the request asked for.
		plan = []string{"WorkflowSpace", "Api"}
		req.WithCache, req.WithSql = false, false
	}

	// Every name is picked up front, with the full sibling file list (existing plus
	// about to be created), so the Api's refs are wired in a single pass.
	allFileNames := make([]string, 0, len(entries)+len(plan))
	for _, e := range entries {
		if e.Type == "file" {
			allFileNames = append(allFileNames, e.Name)
		}
	}
	names := make(map[string]string, len(plan)) // kind -> resourceName
	for _, kind := range plan {
		name, err := generateGuestResourceName(kind, workspaceName, entries)
		if err != nil {
			return nil, nil, fmt.Errorf("generate name: %w", err)
		}
		names[kind] = name
		allFileNames = append(allFileNames, name+".yaml")
	}

	files := make([]batchFile, 0, len(plan))
	createdNames := make([]string, 0, len(plan))
	for _, kind := range plan {
		var guestImage string
		switch {
		case kind == "Spa":
			guestImage = envOrDefault("GUEST_SPA_IMAGE", "ghcr.io/cujarrett/demo-spa:latest")
		case req.Kind == "WorkflowSpace":
			guestImage = envOrDefault("GUEST_WORKFLOW_IMAGE", "ghcr.io/cujarrett/demo-workflow:latest")
		default:
			guestImage = envOrDefault("GUEST_IMAGE", "ghcr.io/cujarrett/demo-api:latest")
		}
		resourceName := names[kind]
		params := buildGuestParams(workspaceName, slot, resourceName, kind, guestImage, allFileNames, req.WithCache, req.WithSql)
		if req.Kind == "WorkflowSpace" && kind == "Api" {
			// Two workers, so one can take over when the other is unplugged.
			params["replicas"] = 2
			params["workflowSpaceRef"] = names["WorkflowSpace"]
			// demo-workflow serves /healthz only.
			delete(params, "readinessCheckPath")
		}
		rendered, err := RenderResource(writeRequest{
			Workspace: workspaceName,
			Kind:      kind,
			Name:      resourceName,
			Params:    params,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("render %s: %w", kind, err)
		}
		files = append(files, batchFile{
			Path:    fmt.Sprintf("%s/%s.yaml", workspaceName, resourceName),
			Content: rendered,
		})
		createdNames = append(createdNames, resourceName)
	}
	return files, createdNames, nil
}

// buildGuestParams generates all YAML template params for a guest resource.
// All values are controlled by the server - guests supply only kind.
// existingFiles is the list of filenames already present in the workspace.
// withSql wires sqlRef (opt-in); nosqlRef and objectStorageRef are always
// auto-wired when sibling files exist. topicRef is not wired.
// slot is the fixed DNS slot (e.g. "demo4") - decoupled from the workspace name.
func buildGuestParams(workspace, slot, name, kind, image string, existingFiles []string, withCache, withSql bool) map[string]any {
	p := map[string]any{
		"namespace": workspace,
	}
	switch kind {
	case "Api":
		p["image"] = image
		p["port"] = 8080
		if withCache {
			p["cache"] = true
		}
		p["host"] = fmt.Sprintf("%s-api.mattjarrett.dev", slot)
		p["readinessCheckPath"] = "/readyz"
		for _, f := range existingFiles {
			base := strings.TrimSuffix(f, ".yaml")
			// Support "{slug}-{kind}" names (e.g. "phantom-burrito-sql") and legacy short
			// names ("sql").
			if base == "sql" || strings.HasSuffix(base, "-sql") {
				p["sqlRef"] = base
			}
			if base == "nosql" || strings.HasSuffix(base, "-nosql") {
				p["nosqlRef"] = base
			}
			if base == "store" || strings.HasSuffix(base, "-store") {
				p["objectStorageRefs"] = base
			}
			if base == "spa" || strings.HasSuffix(base, "-spa") {
				p["callerSpa"] = base
			}
		}
	case "Spa":
		p["image"] = image
		p["host"] = fmt.Sprintf("%s.mattjarrett.dev", slot)
		// The page calls its API at /api/ on its own address.
		for _, f := range existingFiles {
			base := strings.TrimSuffix(f, ".yaml")
			if base == "api" || strings.HasSuffix(base, "-api") {
				p["proxiedApi"] = base
			}
		}
		// demo-spa uses inline <style>/<script>, and reads its countdown from Launchpad.
		p["contentSecurityPolicy"] = "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self' https://*.mattjarrett.dev; frame-ancestors 'none'; base-uri 'self';"
	case "Sql":
		p["backend"] = "private-cloud"
		p["dataRetention"] = "delete"
		p["storageSize"] = "1Gi"
	case "NoSql":
		p["dataRetention"] = "delete"
	case "ObjectStorage":
		p["dataRetention"] = "delete"
	case "WorkflowSpace":
		p["description"] = "Launchpad sandbox " + workspace
	case "Topic":
		streamName := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		p["streamName"] = streamName
		p["subjects"] = []string{name + ".*"}
	}
	return p
}

// handlePatchGuestResource re-renders a guest Api with updated connection params.
// Body: { withSql: bool, withCache: bool }. Returns 204 on success.
func (a *app) handlePatchGuestResource(w http.ResponseWriter, r *http.Request) {
	workspaceName := r.PathValue("name")
	resourceName := r.PathValue("resource")

	if !validWorkspaceName.MatchString(resourceName) || (resourceName != "api" && !strings.HasSuffix(resourceName, "-api")) {
		http.Error(w, "only Api resources can be patched", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1*1024)
	var req struct {
		WithSql   bool `json:"withSql"`
		WithCache bool `json:"withCache"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	ws, ok := a.requireLiveGuest(ctx, w, workspaceName)
	if !ok {
		return
	}
	wsSlot := ws.Slot

	// Verify the resource file exists.
	resourcePath := fmt.Sprintf("%s/%s.yaml", workspaceName, resourceName)
	current, err := a.gh.fileContent(ctx, resourcePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	// List all files in the workspace for auto-wiring nosqlRef/objectStorageRef.
	entries, err := a.gh.listDir(ctx, workspaceName)
	if err != nil {
		slog.Error("patch guest resource: list files", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	fileNames := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type == "file" {
			fileNames = append(fileNames, e.Name)
		}
		// Re-rendering would swap the demo-workflow image for demo-api.
		if strings.HasSuffix(e.Name, "-workflow-space.yaml") {
			http.Error(w, "the WorkflowSpace demo's API takes no add-ons", http.StatusConflict)
			return
		}
	}

	guestImage := envOrDefault("GUEST_IMAGE", "ghcr.io/cujarrett/demo-api:latest")
	wr := writeRequest{
		Workspace: workspaceName,
		Kind:      "Api",
		Name:      resourceName,
		Params:    buildGuestParams(workspaceName, wsSlot, resourceName, "Api", guestImage, fileNames, req.WithCache, req.WithSql),
	}

	rendered, err := RenderResource(wr)
	if err != nil {
		slog.Error("patch guest resource: render", "err", err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}

	// Saving the connections the Api already has changes nothing, so it costs no commit.
	if rendered == string(current) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.takeGuestPatchWrite(workspaceName) {
		http.Error(w, "this sandbox has used all its connection changes", http.StatusTooManyRequests)
		return
	}

	commitMsg := fmt.Sprintf("feat: update guest resource refs %s/%s", workspaceName, resourceName)
	if err := a.gh.upsertFile(ctx, resourcePath, commitMsg, rendered); err != nil {
		slog.Error("patch guest resource: upsert", "workspace", workspaceName, "name", resourceName, "err", err)
		http.Error(w, "failed to update resource", http.StatusInternalServerError)
		return
	}

	// GitHub can serve the old file for a moment, so the cached list takes the new spec now.
	if res := parseXR([]byte(rendered)); res != nil {
		a.resourceCacheMu.Lock()
		if entry, ok := a.resourceCache[workspaceName]; ok {
			resources := slices.Clone(entry.resources)
			for i := range resources {
				if resources[i].Name == resourceName {
					resources[i] = *res
				}
			}
			a.resourceCache[workspaceName] = resourceCacheEntry{resources: resources, at: entry.at}
		}
		a.resourceCacheMu.Unlock()
	}

	slog.Info("patched guest resource", "workspace", workspaceName, "name", resourceName, "withSql", req.WithSql, "withCache", req.WithCache)
	w.WriteHeader(http.StatusNoContent)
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

	if _, ok := a.requireLiveGuest(r.Context(), w, workspaceName); !ok {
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

	var raw struct {
		CreatedAt  string            `yaml:"createdAt"`
		Slot       string            `yaml:"slot"`
		PhaseTimes map[string]string `yaml:"phaseTimes,omitempty"`
		DoneAt     string            `yaml:"doneAt,omitempty"`
	}
	if err := yaml.Unmarshal(content, &raw); err != nil {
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

// guestListCacheTTL bounds how stale the guest workspace list (with slots)
// can be. loadGuestWorkspaces is on the critical path for every workspace
// creation's capacity/slot check, and is also polled by /metrics and the
// cleanup loop - caching it keeps a burst of creations from each paying a
// fresh multi-second GitHub fetch. Held generously long since create/delete
// invalidate it immediately, so staleness is bounded by actual mutations.
const guestListCacheTTL = 20 * time.Second

// guestListLag is how long a new sandbox is trusted over a GitHub listing that omits it.
const guestListLag = time.Minute

// loadGuestWorkspaces lists all live guest-* workspaces with their expiry times,
// sorted oldest-first (for the "hogging the sandbox" cap message).
func (a *app) loadGuestWorkspaces(ctx context.Context) ([]guestWorkspaceJSON, error) {
	a.guestListCacheMu.Lock()
	if !a.guestListCacheAt.IsZero() && time.Since(a.guestListCacheAt) < guestListCacheTTL {
		cached := a.guestListCache
		a.guestListCacheMu.Unlock()
		return cached, nil
	}
	a.guestListCacheMu.Unlock()

	// One caller refreshes. The rest wait here, then read what it cached.
	a.guestListLoadMu.Lock()
	defer a.guestListLoadMu.Unlock()
	a.guestListCacheMu.Lock()
	previous := a.guestListCache
	if !a.guestListCacheAt.IsZero() && time.Since(a.guestListCacheAt) < guestListCacheTTL {
		a.guestListCacheMu.Unlock()
		return previous, nil
	}
	a.guestListCacheMu.Unlock()

	entries, err := a.gh.listDir(ctx, "")
	if err != nil {
		return nil, err
	}

	var dirs []ghEntry
	for _, e := range entries {
		if e.Type == "dir" && strings.HasPrefix(e.Name, guestPrefix) {
			dirs = append(dirs, e)
		}
	}

	// Fetching each workspace's guest.yaml is an independent GitHub API call -
	// fan them out concurrently instead of one at a time.
	entriesOut := make([]*guestWorkspaceJSON, len(dirs))
	var wg sync.WaitGroup
	for i, e := range dirs {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()

			metaContent, err := a.gh.fileContent(ctx, name+"/guest.yaml")
			if err != nil {
				slog.Warn("load guest meta", "workspace", name, "err", err)
				return
			}

			var meta struct {
				CreatedAt  string            `yaml:"createdAt"`
				Slot       string            `yaml:"slot"`
				PhaseTimes map[string]string `yaml:"phaseTimes"`
				DoneAt     string            `yaml:"doneAt"`
			}
			if err := yaml.Unmarshal(metaContent, &meta); err != nil {
				slog.Warn("parse guest meta", "workspace", name, "err", err)
				return
			}

			t, err := time.Parse(time.RFC3339, meta.CreatedAt)
			if err != nil {
				slog.Warn("invalid guest createdAt", "workspace", name, "err", err)
				return
			}

			took, _ := buildTime(meta.PhaseTimes["0"], cmp.Or(meta.DoneAt, a.guestReadyAt(name, meta.CreatedAt)))
			entriesOut[idx] = &guestWorkspaceJSON{
				Name:         name,
				Slot:         meta.Slot,
				CreatedAt:    meta.CreatedAt,
				ExpiresAt:    t.Add(guestTTL).Format(time.RFC3339),
				BuildSeconds: int(took.Seconds()),
			}
		}(i, e.Name)
	}
	wg.Wait()

	var result []guestWorkspaceJSON
	listed := map[string]bool{}
	for _, e := range entriesOut {
		if e != nil {
			result = append(result, *e)
			listed[e.Name] = true
		}
	}
	// GitHub's root listing can lag a new directory.
	// A sandbox made in the last minute stays listed, so its slot is not handed out twice.
	for _, ws := range previous {
		created, err := time.Parse(time.RFC3339, ws.CreatedAt)
		if err == nil && !listed[ws.Name] && time.Since(created) < guestListLag {
			result = append(result, ws)
		}
	}

	// Oldest first - used for the cap-exceeded message.
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})

	a.guestListCacheMu.Lock()
	a.guestListCache = result
	a.guestListCacheAt = time.Now()
	a.guestListCacheMu.Unlock()

	return result, nil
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
	defer a.invalidateWorkspacesCache()
	defer a.forgetGuestMeta(name)
	defer func() {
		a.resourceCacheMu.Lock()
		delete(a.resourceCache, name)
		a.resourceCacheMu.Unlock()
	}()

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
		return nil
	}
	if err := a.gh.upsertFilesAtomic(ctx, files, "chore: cleanup expired guest workspace "+name); err != nil {
		// Temporal retries the whole delete.
		slog.Error("guest cleanup: delete files", "workspace", name, "err", err)
		return fmt.Errorf("guest cleanup: %s not cleaned", name)
	}
	slog.Info("guest cleanup: workspace cleaned", "workspace", name)
	return nil
}

// generateGuestResourceName returns a name that is unique across the cluster.
// XRs (Api, Spa, Sql, etc.) are cluster-scoped in Crossplane, so names must not
// collide between workspaces. We use "{slug}-{kind-short}" (e.g. "phantom-burrito-api").
// IAM role names that exceed 64 chars are handled by the hash fallback in the Api
// composition (xp-{sha256}), so slug length is not a concern here.
// A 2-byte random hex suffix is appended only when a resource with that base name already exists.
func generateGuestResourceName(kind, workspaceName string, existing []ghEntry) (string, error) {
	slug := strings.TrimPrefix(workspaceName, guestPrefix)
	kindShortNames := map[string]string{
		"Api":           "api",
		"Spa":           "spa",
		"Sql":           "sql",
		"NoSql":         "nosql",
		"ObjectStorage": "store",
		"Topic":         "topic",
		"Subscription":  "sub",
		"Wordpress":     "wordpress",
		"WorkflowSpace": "workflow-space",
	}
	suffix, ok := kindShortNames[kind]
	if !ok {
		suffix = strings.ToLower(kind)
	}
	base := slug + "-" + suffix // e.g. "phantom-burrito-api"

	// Check if a file with this base name is already present.
	for _, e := range existing {
		if e.Name == base+".yaml" {
			// Collision - append a 2-byte random hex suffix.
			b := make([]byte, 2)
			if _, err := rand.Read(b); err != nil {
				return "", err
			}
			return fmt.Sprintf("%s-%s", base, hex.EncodeToString(b)), nil
		}
	}
	return base, nil
}

// pickGuestSlot returns a random available slot from guestSlots.
// Slots are independent of workspace names - they own the fixed DNS hostnames.
func pickGuestSlot(used map[string]bool) (string, error) {
	candidates := make([]string, 0, len(guestSlots))
	for _, s := range guestSlots {
		if !used[s] {
			candidates = append(candidates, s)
		}
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("all guest slots in use")
	}
	b := make([]byte, 1)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return candidates[int(b[0])%len(candidates)], nil
}

// handleMetrics serves a Prometheus text-format metrics endpoint.
// It exposes two gauges: active guest workspace count and total resource count.
func (a *app) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	// Written before any GitHub call, so the failure counter is scraped even when GitHub refuses the token.
	_, _ = fmt.Fprintf(w, "# HELP launchpad_github_auth_failures_total GitHub API responses with status 401.\n"+
		"# TYPE launchpad_github_auth_failures_total counter\n"+
		"launchpad_github_auth_failures_total %d\n", a.gh.authFailures.Load())
	a.writeGuestReady(w)

	workspaces, err := a.loadGuestWorkspaces(ctx)
	if err != nil {
		slog.Error("metrics: load guest workspaces", "err", err)
		a.metricsMu.Lock()
		last := a.metricsLast
		a.metricsMu.Unlock()
		_, _ = w.Write(last)
		return
	}

	// Count only non-expired workspaces.
	now := time.Now()
	var liveWorkspaces []guestWorkspaceJSON
	for _, ws := range workspaces {
		expiry, parseErr := time.Parse(time.RFC3339, ws.ExpiresAt)
		if parseErr != nil || now.After(expiry) {
			continue
		}
		liveWorkspaces = append(liveWorkspaces, ws)
	}

	counts := make([]int, len(liveWorkspaces))
	var wg sync.WaitGroup
	for i, ws := range liveWorkspaces {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			entries, listErr := a.gh.listDir(ctx, name)
			if listErr != nil {
				slog.Warn("metrics: list workspace", "workspace", name, "err", listErr)
				return
			}
			for _, e := range entries {
				if !isInfraFile(e.Name) {
					counts[idx]++
				}
			}
		}(i, ws.Name)
	}
	wg.Wait()

	totalResources := 0
	for _, c := range counts {
		totalResources += c
	}

	var body bytes.Buffer
	fmt.Fprintf(&body, "# HELP launchpad_guest_workspace_count Number of active guest workspaces.\n")
	fmt.Fprintf(&body, "# TYPE launchpad_guest_workspace_count gauge\n")
	fmt.Fprintf(&body, "launchpad_guest_workspace_count %d\n", len(liveWorkspaces))
	fmt.Fprintf(&body, "# HELP launchpad_guest_resource_count Total resources across all active guest workspaces.\n")
	fmt.Fprintf(&body, "# TYPE launchpad_guest_resource_count gauge\n")
	fmt.Fprintf(&body, "launchpad_guest_resource_count %d\n", totalResources)

	a.metricsMu.Lock()
	a.metricsLast = body.Bytes()
	a.metricsMu.Unlock()

	_, _ = w.Write(body.Bytes())
}
