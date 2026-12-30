package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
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
	ExpiresAt  string            `json:"expiresAt,omitempty"`
	PhaseTimes map[string]string `json:"phaseTimes,omitempty"`
	DoneAt     string            `json:"doneAt,omitempty"`
}

// guestMeta is a sandbox's guest.yaml.
type guestMeta struct {
	CreatedAt  string            `yaml:"createdAt"`
	PhaseTimes map[string]string `yaml:"phaseTimes,omitempty"`
	DoneAt     string            `yaml:"doneAt,omitempty"`
}

// parseGuestMeta also checks createdAt, because every expiry is worked out from it.
func parseGuestMeta(content []byte) (guestMeta, error) {
	var meta guestMeta
	if err := yaml.Unmarshal(content, &meta); err != nil {
		return guestMeta{}, err
	}
	_, err := time.Parse(time.RFC3339, meta.CreatedAt)
	return meta, err
}

func (m guestMeta) expiresAt() time.Time {
	created, _ := time.Parse(time.RFC3339, m.CreatedAt)
	return created.Add(guestTTL)
}

// workspace is one directory in homelab-workspaces. Only sandboxes have the guest part.
type workspace struct {
	Name string
	guestMeta
}

func (ws workspace) isGuest() bool { return strings.HasPrefix(ws.Name, guestPrefix) }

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

const (
	// workspacesRefresh is how soon a commit made outside launchpad-api shows up.
	workspacesRefresh = 20 * time.Second
	// workspacesLag is how long this server's own create or delete wins over a GitHub
	// read that disagrees. The read can be from before the commit, or GitHub can lag it.
	workspacesLag = time.Minute
)

// workspaceList is every workspace, held in memory so a request never waits for GitHub.
type workspaceList struct {
	// loadMu lets one caller read GitHub while the rest wait for its answer.
	loadMu sync.Mutex

	mu     sync.Mutex
	loaded bool
	items  []workspace // never changed in place, so readers can keep it
	recent map[string]recentChange
}

// recentChange is a create or delete this server just made.
type recentChange struct {
	at time.Time
	ws *workspace // nil after a delete
}

func (l *workspaceList) get() ([]workspace, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.items, l.loaded
}

// store takes a fresh GitHub read, corrected by what this server did in the last minute.
func (l *workspaceList) store(fetched []workspace) {
	l.mu.Lock()
	defer l.mu.Unlock()
	items := make([]workspace, 0, len(fetched))
	seen := map[string]bool{}
	for _, ws := range fetched {
		change, ok := l.recent[ws.Name]
		if ok && time.Since(change.at) < workspacesLag && (change.ws == nil || change.ws.CreatedAt != ws.CreatedAt) {
			continue
		}
		items = append(items, ws)
		seen[ws.Name] = true
	}
	for name, change := range l.recent {
		if time.Since(change.at) >= workspacesLag {
			delete(l.recent, name)
		} else if change.ws != nil && !seen[name] {
			items = append(items, *change.ws)
		}
	}
	slices.SortFunc(items, func(a, b workspace) int { return strings.Compare(a.Name, b.Name) })
	l.items, l.loaded = items, true
}

// record applies this server's own create, or its delete when ws is nil, at once.
func (l *workspaceList) record(name string, ws *workspace) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.recent == nil {
		l.recent = map[string]recentChange{}
	}
	l.recent[name] = recentChange{at: time.Now(), ws: ws}
	items := slices.DeleteFunc(slices.Clone(l.items), func(old workspace) bool { return old.Name == name })
	if ws != nil {
		items = append(items, *ws)
	}
	l.items = items
}

// loadWorkspaces returns the list from memory. Only a request that arrives before the
// first refresh has finished reads GitHub.
func (a *app) loadWorkspaces(ctx context.Context) ([]workspace, error) {
	if items, ok := a.workspaces.get(); ok {
		return items, nil
	}
	a.workspaces.loadMu.Lock()
	defer a.workspaces.loadMu.Unlock()
	if items, ok := a.workspaces.get(); ok {
		return items, nil
	}
	if err := a.fetchWorkspaces(ctx); err != nil {
		return nil, err
	}
	items, _ := a.workspaces.get()
	return items, nil
}

// refreshWorkspaces is run by keepFresh. After a failure the last good list stays.
func (a *app) refreshWorkspaces(ctx context.Context) error {
	a.workspaces.loadMu.Lock()
	defer a.workspaces.loadMu.Unlock()
	return a.fetchWorkspaces(ctx)
}

func (a *app) fetchWorkspaces(ctx context.Context) error {
	entries, err := a.gh.listDir(ctx, "")
	if err != nil {
		return err
	}
	var items []workspace
	for _, e := range entries {
		if e.Type == "dir" && !strings.HasPrefix(e.Name, ".") && !a.excluded[e.Name] {
			items = append(items, workspace{Name: e.Name})
		}
	}

	readErrs := make([]error, len(items))
	var wg sync.WaitGroup
	for i := range items {
		if !items[i].isGuest() {
			continue
		}
		wg.Go(func() {
			items[i].guestMeta, readErrs[i] = a.readGuestMeta(ctx, items[i].Name)
		})
	}
	wg.Wait()

	// The sandbox cap and the name check trust this list, so a partial one is never kept.
	if err := errors.Join(readErrs...); err != nil {
		return err
	}
	// A sandbox being deleted has no guest.yaml, so it leaves the list.
	a.workspaces.store(slices.DeleteFunc(items, func(ws workspace) bool {
		return ws.isGuest() && ws.CreatedAt == ""
	}))
	return nil
}

// readGuestMeta returns an empty guestMeta when guest.yaml is missing or can't be parsed.
// An error means GitHub did not answer, which says nothing about the sandbox.
func (a *app) readGuestMeta(ctx context.Context, name string) (guestMeta, error) {
	content, err := a.gh.fileContent(ctx, name+"/guest.yaml")
	if errors.Is(err, errNotFound) {
		return guestMeta{}, nil
	}
	if err != nil {
		return guestMeta{}, err
	}
	meta, err := parseGuestMeta(content)
	if err != nil {
		slog.Warn("parse guest meta", "workspace", name, "err", err)
		return guestMeta{}, nil
	}
	return meta, nil
}

func (a *app) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	items, err := a.loadWorkspaces(r.Context())
	if err != nil {
		slog.Error("list workspaces", "err", err)
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	out := make([]workspaceJSON, len(items))
	for i, ws := range items {
		out[i] = workspaceJSON{Name: ws.Name, IsGuest: ws.isGuest()}
		if ws.isGuest() {
			out[i].ExpiresAt = ws.expiresAt().Format(time.RFC3339)
			out[i].PhaseTimes = ws.PhaseTimes
			out[i].DoneAt = a.guestDoneAt(ws)
		}
	}
	writeJSON(w, out)
}

// parseExcluded reads a comma-separated list of workspace names to leave out of the list.
func parseExcluded(val string) map[string]bool {
	set := map[string]bool{}
	for name := range strings.SplitSeq(val, ",") {
		if name = strings.TrimSpace(name); name != "" {
			set[name] = true
		}
	}
	return set
}

// guestResourcesTTL is how long a sandbox's files read from GitHub are kept.
// It is short, because the read can miss a change made a moment before.
// Create and patch store what they wrote, and that lasts the sandbox's whole life.
const guestResourcesTTL = 30 * time.Second

// resourcesTTL is for every other workspace. People commit to those by hand, days apart.
const resourcesTTL = 5 * time.Minute

type resourceCacheEntry struct {
	resources []resourceJSON
	expires   time.Time
}

func (a *app) cacheResources(name string, resources []resourceJSON, ttl time.Duration) {
	a.resourceCacheMu.Lock()
	defer a.resourceCacheMu.Unlock()
	a.resourceCache[name] = resourceCacheEntry{resources: resources, expires: time.Now().Add(ttl)}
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

	a.resourceCacheMu.Lock()
	if entry, ok := a.resourceCache[name]; ok && time.Now().Before(entry.expires) {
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
		ttl := resourcesTTL
		if strings.HasPrefix(name, guestPrefix) {
			ttl = guestResourcesTTL
		}
		a.cacheResources(name, resources, ttl)
	}

	writeJSON(w, resources)
}

// workspaceExists reports false for a sandbox name that isn't running.
// The list is in memory, so a made-up sandbox name costs no GitHub call.
// Other names go to GitHub. Traefik's per-visitor rate limit bounds those.
func (a *app) workspaceExists(ctx context.Context, name string) (bool, error) {
	if !strings.HasPrefix(name, guestPrefix) {
		return true, nil
	}
	items, err := a.loadWorkspaces(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(items, func(ws workspace) bool { return ws.Name == name }), nil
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
	// The sweep removes a guest- workspace that has no guest.yaml.
	if strings.HasPrefix(req.Name, guestPrefix) {
		http.Error(w, "names starting with guest- are for sandboxes", http.StatusUnprocessableEntity)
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

	a.workspaces.record(req.Name, &workspace{Name: req.Name})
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

	a.workspaces.record(name, nil)
	slog.Info("deleted workspace", "name", name)
	w.WriteHeader(http.StatusNoContent)
}
