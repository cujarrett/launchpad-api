package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

var validWorkspaceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$|^[a-z0-9]$`)

// isInfraFile reports whether a workspace file is scaffolding rather than a
// platform resource the user created. Resource counts and listings subtract
// these, so a new scaffolding file has to be added here too.
func isInfraFile(name string) bool {
	switch name {
	case "namespace.yaml", "guest.yaml":
		return true
	}
	return false
}

type workspaceJSON struct {
	Name       string            `json:"name"`
	IsGuest    bool              `json:"isGuest"`
	ExpiresAt  *string           `json:"expiresAt,omitempty"`
	PhaseTimes map[string]string `json:"phaseTimes,omitempty"`
	DoneAt     *string           `json:"doneAt,omitempty"`
}

type guestMeta struct {
	expiry     *time.Time
	phaseTimes map[string]string
	doneAt     *string
}

type resourceJSON struct {
	Name      string         `json:"name"`
	Kind      string         `json:"kind"`
	Namespace string         `json:"namespace"`
	Spec      map[string]any `json:"spec"`
}

type xrManifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Parameters map[string]any `yaml:"parameters"`
	} `yaml:"spec"`
}

// workspacesCacheTTL bounds how stale the /api/workspaces listing can be. The
// UI polls this endpoint frequently, and hits it again on every navigation
// back to the home page; without a cache, each of those re-fans-out a GitHub
// API call per guest workspace, so latency grows with sandbox count and every
// occasional slow GitHub response is fully exposed to whoever's clicking
// around at that moment. Held generously long since create/delete invalidate
// it immediately, so staleness is bounded by actual mutations, not this TTL.
const workspacesCacheTTL = 20 * time.Second

func (a *app) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	a.wsCacheMu.Lock()
	if !a.wsCacheAt.IsZero() && time.Since(a.wsCacheAt) < workspacesCacheTTL {
		cached := a.wsCache
		a.wsCacheMu.Unlock()
		writeJSON(w, cached)
		return
	}
	a.wsCacheMu.Unlock()

	entries, err := a.gh.listDir(r.Context(), "")
	if err != nil {
		slog.Error("list workspaces", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}

	excluded := excludedWorkspaces()

	// Collect dirs first, then fetch guest expiry in parallel.
	var dirs []string
	for _, e := range entries {
		if e.Type == "dir" && !strings.HasPrefix(e.Name, ".") && !excluded[e.Name] {
			dirs = append(dirs, e.Name)
		}
	}

	workspaces := make([]workspaceJSON, len(dirs))
	var wg sync.WaitGroup
	for i, name := range dirs {
		workspaces[i] = workspaceJSON{Name: name}
		if strings.HasPrefix(name, guestPrefix) {
			workspaces[i].IsGuest = true
			wg.Add(1)
			go func(idx int, wsName string) {
				defer wg.Done()
				meta := a.fetchGuestMeta(r.Context(), wsName)
				if meta.expiry != nil {
					s := meta.expiry.Format(time.RFC3339)
					workspaces[idx].ExpiresAt = &s
				}
				workspaces[idx].PhaseTimes = meta.phaseTimes
				workspaces[idx].DoneAt = meta.doneAt
			}(i, name)
		}
	}
	wg.Wait()

	// A sandbox with no expiry means its metadata read failed, such as a cancelled request.
	// Caching that would hide its countdown from everyone until the cache expires.
	complete := true
	for _, ws := range workspaces {
		if ws.IsGuest && ws.ExpiresAt == nil {
			complete = false
		}
	}
	if complete {
		a.wsCacheMu.Lock()
		a.wsCache = workspaces
		a.wsCacheAt = time.Now()
		a.wsCacheMu.Unlock()
	}

	writeJSON(w, workspaces)
}

// excludedWorkspaces parses LAUNCHPAD_EXCLUDED_WORKSPACES (comma-separated)
// into a set for O(1) lookup.
func excludedWorkspaces() map[string]bool {
	val := os.Getenv("LAUNCHPAD_EXCLUDED_WORKSPACES")
	set := map[string]bool{}
	for _, name := range strings.Split(val, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			set[name] = true
		}
	}
	return set
}

// resourcesCacheTTL bounds how stale the /api/workspaces/{name}/resources
// listing can be for guest workspaces. A refresh costs one GitHub call per file,
// and anyone can ask for it, so the TTL caps what polling a sandbox can spend.
// Only this API writes guest files, and create, patch and cleanup update the cache themselves.
const resourcesCacheTTL = 30 * time.Second

// nonGuestResourcesCacheTTL applies to hand-maintained workspaces (everything
// not prefixed guest-). Those are committed directly to homelab-workspaces
// outside launchpad-api entirely, so there's no create/delete event to react
// to either way - a much longer TTL just means fewer repeat GitHub calls for
// data that in practice changes on the order of days, not seconds.
const nonGuestResourcesCacheTTL = 5 * time.Minute

type resourceCacheEntry struct {
	resources []resourceJSON
	at        time.Time
}

// parseXR reads one workspace file as a platform XR, or returns nil for anything else.
func parseXR(content []byte) *resourceJSON {
	// apiVersion alone first. A full unmarshal of a non-XR file can fail with a
	// type error that quotes the offending value, so anything committed here
	// that is not ours never reaches a decoder that could log its contents.
	var head struct {
		APIVersion string `yaml:"apiVersion"`
	}
	if err := yaml.Unmarshal(content, &head); err != nil {
		slog.Warn("parse yaml", "err", err)
		return nil
	}
	if !strings.HasPrefix(head.APIVersion, "platform.local.lab") {
		return nil
	}
	var m xrManifest
	if err := yaml.Unmarshal(content, &m); err != nil {
		slog.Warn("parse xr", "err", err)
		return nil
	}
	ns, _ := m.Spec.Parameters["namespace"].(string)
	return &resourceJSON{
		Name:      m.Metadata.Name,
		Kind:      m.Kind,
		Namespace: ns,
		Spec:      m.Spec.Parameters,
	}
}

func (a *app) handleListResources(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validWorkspaceName.MatchString(name) {
		http.Error(w, "invalid workspace name", http.StatusBadRequest)
		return
	}

	ttl := nonGuestResourcesCacheTTL
	if strings.HasPrefix(name, guestPrefix) {
		ttl = resourcesCacheTTL
	}

	a.resourceCacheMu.Lock()
	if entry, ok := a.resourceCache[name]; ok && time.Since(entry.at) < ttl {
		a.resourceCacheMu.Unlock()
		writeJSON(w, entry.resources)
		return
	}
	a.resourceCacheMu.Unlock()

	// A sandbox nobody made has no files.
	known, err := a.workspaceExists(r.Context(), name)
	if err != nil {
		slog.Error("list resources: check workspace", "workspace", name, "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	if !known {
		writeJSON(w, []resourceJSON{})
		return
	}

	entries, err := a.gh.listDir(r.Context(), name)
	if err != nil {
		slog.Error("list resources", "workspace", name, "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}

	var files []ghEntry
	for _, e := range entries {
		if e.Type != "file" || !strings.HasSuffix(e.Name, ".yaml") || isInfraFile(e.Name) {
			continue
		}
		files = append(files, e)
	}

	// Fetch file contents in parallel - each is a separate GitHub API call,
	// and doing them serially made this endpoint take seconds per workspace.
	parsed := make([]*resourceJSON, len(files))
	var fetchFailed atomic.Bool
	var wg sync.WaitGroup
	for i, e := range files {
		wg.Add(1)
		go func(idx int, entry ghEntry) {
			defer wg.Done()
			content, err := a.gh.fileContent(r.Context(), entry.Path)
			if err != nil {
				slog.Warn("fetch file", "path", entry.Path, "err", err)
				fetchFailed.Store(true)
				return
			}
			parsed[idx] = parseXR(content)
		}(i, e)
	}
	wg.Wait()

	// A partial list reads as a sandbox with nothing built, and the page offers Build it again.
	// It also never goes in the cache, so the next request tries GitHub again.
	if fetchFailed.Load() {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}

	resources := make([]resourceJSON, 0, len(parsed))
	for _, r := range parsed {
		if r != nil {
			resources = append(resources, *r)
		}
	}

	// GitHub can list a directory without its newest files for a moment after a commit.
	// The page reads again 1.5s after a build to get past that.
	// A cached empty list would answer that second read too.
	if len(resources) > 0 {
		a.resourceCacheMu.Lock()
		a.resourceCache[name] = resourceCacheEntry{resources: resources, at: time.Now()}
		a.resourceCacheMu.Unlock()
	}

	writeJSON(w, resources)
}

// workspaceExists reports false for a sandbox name that isn't running.
// The guest list is cached, so a made-up sandbox name costs no GitHub call.
// Other names go to GitHub. Traefik's per-visitor rate limit bounds those.
func (a *app) workspaceExists(ctx context.Context, name string) (bool, error) {
	if !strings.HasPrefix(name, guestPrefix) {
		return true, nil
	}
	guests, err := a.loadGuestWorkspaces(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(guests, func(ws guestWorkspaceJSON) bool { return ws.Name == name }), nil
}

// handleCreateWorkspace creates a new workspace by writing namespace.yaml to GitHub.
func (a *app) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	if !requireContributor(w, r) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4*1024)
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if !validWorkspaceName.MatchString(req.Name) {
		http.Error(w, "invalid workspace name: must be lowercase alphanumeric with hyphens", http.StatusUnprocessableEntity)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	nsPath := fmt.Sprintf("%s/namespace.yaml", req.Name)
	commitMsg := fmt.Sprintf("feat: create workspace %s", req.Name)
	err := a.gh.createFile(ctx, nsPath, commitMsg, RenderNamespace(req.Name))
	if errors.Is(err, errExists) {
		http.Error(w, "that workspace already exists", http.StatusConflict)
		return
	}
	if err != nil {
		slog.Error("create workspace", "err", err)
		http.Error(w, "failed to create workspace", http.StatusInternalServerError)
		return
	}

	a.invalidateWorkspacesCache()
	slog.Info("created workspace", "name", req.Name)
	w.WriteHeader(http.StatusCreated)
}

// handleDeleteWorkspace deletes a workspace by removing namespace.yaml from GitHub.
// Returns 409 if the workspace still has resource files.
func (a *app) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	if !requireContributor(w, r) {
		return
	}
	name := r.PathValue("name")
	if !validWorkspaceName.MatchString(name) {
		http.Error(w, "invalid workspace name", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	entries, err := a.gh.listDir(ctx, name)
	if err != nil {
		slog.Error("delete workspace: list dir", "workspace", name, "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}

	for _, e := range entries {
		// Deliberately not isInfraFile: this path removes namespace.yaml alone, so
		// any other file left behind would be orphaned. Guest workspaces carry
		// guest.yaml and are torn down by the guest cleanup instead.
		if e.Type == "file" && e.Name != "namespace.yaml" {
			http.Error(w, "workspace is not empty", http.StatusConflict)
			return
		}
	}

	nsPath := fmt.Sprintf("%s/namespace.yaml", name)
	commitMsg := fmt.Sprintf("feat: delete workspace %s", name)
	if err := a.gh.deleteFile(ctx, nsPath, commitMsg); err != nil {
		slog.Error("delete workspace", "err", err)
		http.Error(w, "failed to delete workspace", http.StatusInternalServerError)
		return
	}

	a.invalidateWorkspacesCache()
	slog.Info("deleted workspace", "name", name)
	w.WriteHeader(http.StatusNoContent)
}

// fetchGuestMeta reads guest.yaml and returns expiry, phase timestamps, and doneAt.
// Returns zero-value struct on any error so the workspace is still listed without metadata.
func (a *app) fetchGuestMeta(ctx context.Context, workspace string) guestMeta {
	content, err := a.gh.fileContent(ctx, workspace+"/guest.yaml")
	if err != nil {
		return guestMeta{}
	}
	var raw struct {
		CreatedAt  string            `yaml:"createdAt"`
		PhaseTimes map[string]string `yaml:"phaseTimes,omitempty"`
		DoneAt     string            `yaml:"doneAt,omitempty"`
	}
	if err := yaml.Unmarshal(content, &raw); err != nil {
		return guestMeta{}
	}
	t, err := time.Parse(time.RFC3339, raw.CreatedAt)
	if err != nil {
		return guestMeta{}
	}
	expiry := t.Add(guestTTL)
	var doneAt *string
	if raw.DoneAt == "" {
		raw.DoneAt = a.guestReadyAt(workspace, raw.CreatedAt)
	}
	if raw.DoneAt != "" {
		doneAt = &raw.DoneAt
	}
	var phaseTimes map[string]string
	if len(raw.PhaseTimes) > 0 {
		phaseTimes = raw.PhaseTimes
	}
	return guestMeta{expiry: &expiry, phaseTimes: phaseTimes, doneAt: doneAt}
}

// fetchGuestExpiry is a thin wrapper for the guest sweep.
func (a *app) fetchGuestExpiry(ctx context.Context, workspace string) *time.Time {
	return a.fetchGuestMeta(ctx, workspace).expiry
}
