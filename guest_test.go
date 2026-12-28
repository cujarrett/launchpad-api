package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRepo is a small in-memory GitHub repo: the Contents API and the Git Data API.
// It counts calls and commits, which is what the abuse limits are about.
type fakeRepo struct {
	mu      sync.Mutex
	files   map[string]string
	pending []map[string]any
	calls   int
	commits int
}

func (f *fakeRepo) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	respond := func(code int, v any) (*http.Response, error) {
		raw, _ := json.Marshal(v)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(raw))), Header: http.Header{}}, nil
	}
	route := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/foo/bar/")
	switch {
	case strings.HasPrefix(route, "GET contents/"):
		p := strings.TrimPrefix(route, "GET contents/")
		if content, ok := f.files[p]; ok {
			return respond(http.StatusOK, map[string]string{"sha": "sha", "content": base64.StdEncoding.EncodeToString([]byte(content))})
		}
		seen := map[string]bool{}
		entries := []ghEntry{}
		for file := range f.files {
			dir := path.Dir(file)
			switch {
			case p == "" && !seen[dir]:
				seen[dir] = true
				entries = append(entries, ghEntry{Name: dir, Path: dir, Type: "dir"})
			case p != "" && dir == p:
				entries = append(entries, ghEntry{Name: path.Base(file), Path: file, Type: "file"})
			}
		}
		if p != "" && len(entries) == 0 {
			return respond(http.StatusNotFound, map[string]string{})
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		return respond(http.StatusOK, entries)
	case strings.HasPrefix(route, "PUT contents/"):
		var body struct{ Content string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		content, _ := base64.StdEncoding.DecodeString(body.Content)
		f.files[strings.TrimPrefix(route, "PUT contents/")] = string(content)
		f.commits++
		return respond(http.StatusOK, map[string]string{})
	case route == "GET branches/main":
		return respond(http.StatusOK, map[string]any{"commit": map[string]any{"sha": "tip"}})
	case route == "POST git/trees":
		var body struct{ Tree []map[string]any }
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, e := range body.Tree {
			// GitHub refuses to delete a path the base tree does not hold.
			if sha, deletes := e["sha"]; deletes && sha == nil {
				if _, ok := f.files[e["path"].(string)]; !ok {
					return respond(http.StatusUnprocessableEntity, map[string]string{})
				}
			}
		}
		f.pending = body.Tree
		return respond(http.StatusCreated, map[string]string{"sha": "tree"})
	case route == "POST git/commits":
		return respond(http.StatusCreated, map[string]string{"sha": "commit"})
	case route == "PATCH git/refs/heads/main":
		for _, e := range f.pending {
			if content, ok := e["content"].(string); ok {
				f.files[e["path"].(string)] = content
			} else {
				delete(f.files, e["path"].(string))
			}
		}
		f.commits++
		return respond(http.StatusOK, map[string]string{})
	}
	return respond(http.StatusInternalServerError, map[string]string{})
}

func (f *fakeRepo) counts() (calls, commits int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.commits
}

// addGuest commits a running sandbox with an Api, as a create would have.
func (f *fakeRepo) addGuest(name string) {
	slug := strings.TrimPrefix(name, guestPrefix)
	api, _ := RenderResource(writeRequest{
		Workspace: name, Kind: "Api", Name: slug + "-api",
		Params: buildGuestParams(name, slug+"-api", "Api", "ghcr.io/cujarrett/demo-api:latest", nil, guestDemo{}),
	})
	f.files[name+"/namespace.yaml"] = RenderNamespace(name)
	f.files[name+"/guest.yaml"] = guestMetaYAML(time.Now().UTC(), false)
	f.files[name+"/"+slug+"-api.yaml"] = api
}

func newGuestApp(repo *fakeRepo) *app {
	gh := newGithubClient("token", "", "foo", "bar")
	gh.client.Transport = repo
	return &app{
		gh:            gh,
		resourceCache: map[string]resourceCacheEntry{},
		guestPhaseSem: make(chan struct{}, 4),
	}
}

func createGuest(a *app, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/guest/workspaces", strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.handleCreateGuestWorkspace(rec, req)
	return rec
}

func patchGuest(a *app, workspace, resource, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/api/guest/workspaces/x/resources/y", strings.NewReader(body))
	req.SetPathValue("name", workspace)
	req.SetPathValue("resource", resource)
	rec := httptest.NewRecorder()
	a.handlePatchGuestResource(rec, req)
	return rec
}

// ─────────────────────────────────────────────────────────────────────────────
// create: names and the cap
// ─────────────────────────────────────────────────────────────────────────────

func TestGuestCreate_OnlyTakesNamesFromTheWordLists(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{"launchpad/namespace.yaml": "x"}}
	a := newGuestApp(repo)

	for _, name := range []string{"", "buy-pills", "matt-sucks", "cosmic", "cosmic-taco-x", "taco-cosmic", "../launchpad", "cosmic-taco/../x", "COSMIC-TACO"} {
		rec := createGuest(a, `{"name":"`+name+`","kind":"Api"}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("name %q: status = %d, want 400", name, rec.Code)
		}
	}
	if _, commits := repo.counts(); commits != 0 {
		t.Fatalf("%d commits for names outside the word lists", commits)
	}

	rec := createGuest(a, `{"name":"cosmic-taco","kind":"Api"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("a listed name: status = %d, want 201", rec.Code)
	}
	if _, ok := repo.files["guest-cosmic-taco/guest.yaml"]; !ok {
		t.Fatal("the sandbox was not committed")
	}
}

func TestGuestCreate_ConcurrentCreatesStayInsideTheCap(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	a := newGuestApp(repo)

	var wg sync.WaitGroup
	codes := make([]int, len(guestWords2))
	for i, word := range guestWords2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = createGuest(a, `{"name":"cosmic-`+word+`","kind":"Api"}`).Code
		}()
	}
	wg.Wait()

	created := 0
	for _, code := range codes {
		if code == http.StatusCreated {
			created++
		} else if code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 201 or 429", code)
		}
	}
	if created != guestMaxCount {
		t.Fatalf("%d sandboxes created, want exactly %d", created, guestMaxCount)
	}
}

func TestLoadGuestWorkspaces_KeepsANewSandboxGitHubHasNotListedYet(t *testing.T) {
	// An empty repo stands in for a root listing that lags the create commit.
	a := newGuestApp(&fakeRepo{files: map[string]string{}})
	now := time.Now().UTC()
	fresh := guestWorkspaceJSON{Name: "guest-cosmic-taco", CreatedAt: now.Format(time.RFC3339)}
	old := guestWorkspaceJSON{Name: "guest-golden-llama", CreatedAt: now.Add(-2 * guestListLag).Format(time.RFC3339)}
	a.guestListCache = []guestWorkspaceJSON{old, fresh}
	a.invalidateWorkspacesCache()

	guests, err := a.loadGuestWorkspaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(guests) != 1 || guests[0].Name != fresh.Name {
		t.Fatalf("guests = %+v, want only the sandbox made a moment ago", guests)
	}
}

// hangUp cancels the visitor's request as the first guest.yaml read starts.
type hangUp struct {
	*fakeRepo
	cancel context.CancelFunc
}

func (h hangUp) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/guest.yaml") {
		h.cancel()
		return nil, context.Canceled
	}
	return h.fakeRepo.RoundTrip(r)
}

func TestCreateGuestWorkspace_AHangUpDoesNotLiftTheCap(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	for _, word := range guestWords2[:guestMaxCount] {
		repo.addGuest(guestPrefix + guestWords1[0] + "-" + word)
	}
	a := newGuestApp(repo)

	ctx, cancel := context.WithCancel(context.Background())
	a.gh.client.Transport = hangUp{repo, cancel}
	if guests, err := a.loadGuestWorkspaces(ctx); err == nil {
		t.Fatalf("a cancelled load returned %d sandboxes and no error", len(guests))
	}

	a.gh.client.Transport = repo
	rec := createGuest(a, `{"name":"`+guestWords1[1]+"-"+guestWords2[0]+`","kind":"Api"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("create with all sandboxes in use = %d, want 429", rec.Code)
	}
}

func TestLoadGuestWorkspaces_SkipsASandboxBeingDeleted(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	repo.addGuest("guest-golden-llama")
	delete(repo.files, "guest-golden-llama/guest.yaml")

	guests, err := newGuestApp(repo).loadGuestWorkspaces(context.Background())
	if err != nil || len(guests) != 1 {
		t.Fatalf("guests = %+v, err = %v, want only the live sandbox", guests, err)
	}
}

func TestLoadGuestWorkspaces_ABurstRefreshesOnce(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = a.loadGuestWorkspaces(context.Background())
		}()
	}
	wg.Wait()
	// The root listing, then one guest.yaml.
	if calls, _ := repo.counts(); calls != 2 {
		t.Fatalf("%d GitHub calls for 50 concurrent loads, want 2", calls)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// made-up names cost nothing
// ─────────────────────────────────────────────────────────────────────────────

func TestGuestRoutes_UnknownNamesCostNoGitHubCall(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)
	// Warm the guest list, as any page load does.
	if _, err := a.loadGuestWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	callsBefore, _ := repo.counts()

	routes := map[string]struct {
		handler http.HandlerFunc
		method  string
		body    string
	}{
		"phases": {a.handleRecordGuestPhase, http.MethodPost, `{"phase":"1"}`},
		"batch":  {a.handleCreateGuestResourceBatch, http.MethodPost, `{"kind":"Api"}`},
		"patch":  {a.handlePatchGuestResource, http.MethodPatch, `{"withSql":true}`},
		"list":   {a.handleListResources, http.MethodGet, ""},
	}
	names := map[string]int{
		"guest-golden-llama":             http.StatusNotFound, // a real name, but no such sandbox
		"guest-zzzzzz-qqqqqq":            http.StatusForbidden,
		"launchpad":                      http.StatusForbidden,
		"guest-cosmic-taco/../launchpad": http.StatusForbidden,
		"..":                             http.StatusForbidden,
	}
	for route, tc := range routes {
		for name, want := range names {
			// Other workspaces go through the root listing, which has its own test.
			if route == "list" && !strings.HasPrefix(name, guestPrefix) {
				continue
			}
			req := httptest.NewRequest(tc.method, "/", strings.NewReader(tc.body))
			req.SetPathValue("name", name)
			req.SetPathValue("resource", "cosmic-taco-api")
			rec := httptest.NewRecorder()
			tc.handler(rec, req)
			if route == "list" {
				// The list keeps its old answer for a sandbox that is not there.
				if isGuestName(name) && strings.TrimSpace(rec.Body.String()) != "[]" {
					t.Errorf("list %q: body = %q, want []", name, rec.Body.String())
				}
				continue
			}
			if rec.Code != want {
				t.Errorf("%s %q: status = %d, want %d", route, name, rec.Code, want)
			}
		}
	}
	if calls, commits := repo.counts(); calls != callsBefore || commits != 0 {
		t.Fatalf("unknown names cost %d GitHub calls and %d commits, want 0", calls-callsBefore, commits)
	}
}

func TestGuestCleanup_RefusesAMadeUpNameBeforeTemporal(t *testing.T) {
	// A nil Temporal client answers 503, so a 403 shows the name check came first.
	a := &app{}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("name", "guest-zzzzzz-qqqqqq")
	rec := httptest.NewRecorder()
	a.handleGuestCleanup(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// patch
// ─────────────────────────────────────────────────────────────────────────────

func TestGuestPatch_SameConnectionsIsNotACommit(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)

	for range 20 {
		if rec := patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", `{"withSql":false,"withCache":false}`); rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rec.Code)
		}
	}
	if _, commits := repo.counts(); commits != 0 {
		t.Fatalf("%d commits for a patch that changes nothing", commits)
	}
}

func TestGuestPatch_StopsAtTheCommitCap(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)

	var last int
	for i := range guestMaxPatchWrites + 1 {
		// Flip the switch each time, so every patch is a real change.
		last = patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", fmt.Sprintf(`{"withCache":%t}`, i%2 == 0)).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("status past the cap = %d, want 429", last)
	}
	if _, commits := repo.counts(); commits != guestMaxPatchWrites {
		t.Fatalf("%d commits, want the cap of %d", commits, guestMaxPatchWrites)
	}
}

func TestGuestPatch_BodyCannotSetAnythingButItsSettings(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)

	body := `{"withCache":true,"image":"evil.example/miner","host":"evil.example","namespace":"launchpad","kind":"Wordpress","name":"launchpad","params":{"image":"evil.example/miner"}}`
	if rec := patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", body); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	committed := repo.files["guest-cosmic-taco/cosmic-taco-api.yaml"]
	res := parseXR([]byte(committed))
	if res == nil || res.Kind != "Api" || res.Name != "cosmic-taco-api" || !strings.Contains(committed, `namespace: "guest-cosmic-taco"`) {
		t.Fatalf("patched file is not the same Api in the same sandbox:\n%s", committed)
	}
	if res.Spec["image"] != "ghcr.io/cujarrett/demo-api:latest" || res.Spec["host"] != "cosmic-taco-api.mattjarrett.dev" || res.Spec["cache"] == nil {
		t.Fatalf("spec = %v, want the server's image and host, with cache on", res.Spec)
	}
	if strings.Contains(committed, "evil") || strings.Contains(committed, "launchpad\n") {
		t.Fatal("text from the request body reached the committed file")
	}
	if len(repo.files) != 3 {
		t.Fatalf("%d files, want the sandbox's own three", len(repo.files))
	}
}

func TestGuestPatch_ScalesUpToThreeCopies(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)

	for _, n := range []int{-1, 4, 1000} {
		if rec := patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", fmt.Sprintf(`{"replicas":%d}`, n)); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("replicas %d: status = %d, want 422", n, rec.Code)
		}
	}
	if _, commits := repo.counts(); commits != 0 {
		t.Fatalf("%d commits from refused copy counts", commits)
	}
	if rec := patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", `{"replicas":3}`); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	res := parseXR([]byte(repo.files["guest-cosmic-taco/cosmic-taco-api.yaml"]))
	if res == nil || res.Spec["replicas"] != 3 {
		t.Fatalf("committed Api = %+v, want 3 replicas", res)
	}
}

func TestGuestPatch_AddsADatabaseOnceInOneCommit(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)
	a.resourceCache["guest-cosmic-taco"] = resourceCacheEntry{resources: []resourceJSON{{Name: "cosmic-taco-api", Kind: "Api"}}, at: time.Now()}

	for i, on := range []bool{true, false, true} {
		if rec := patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", fmt.Sprintf(`{"withSql":%t}`, on)); rec.Code != http.StatusNoContent {
			t.Fatalf("withSql %t: status = %d, want 204", on, rec.Code)
		}
		if _, commits := repo.counts(); commits != i+1 {
			t.Fatalf("%d commits after %d changes", commits, i+1)
		}
		// Off keeps the database, so its rows are there when it goes back on.
		sql := parseXR([]byte(repo.files["guest-cosmic-taco/cosmic-taco-sql.yaml"]))
		if sql == nil || sql.Kind != "Sql" || len(repo.files) != 4 {
			t.Fatalf("withSql %t: %d files, Sql = %+v", on, len(repo.files), sql)
		}
		res := parseXR([]byte(repo.files["guest-cosmic-taco/cosmic-taco-api.yaml"]))
		if got := res.Spec["sqlRef"] != nil; got != on {
			t.Fatalf("withSql %t: sqlRef present = %t", on, got)
		}
		if got := len(a.resourceCache["guest-cosmic-taco"].resources); got != 2 {
			t.Fatalf("%d resources listed, want the Api and its database", got)
		}
	}
}

func TestGuestPatch_ConnectsAndDisconnectsTheCloudStores(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	repo.files["guest-cosmic-taco/cosmic-taco-nosql.yaml"] = "x"
	repo.files["guest-cosmic-taco/cosmic-taco-store.yaml"] = "x"
	a := newGuestApp(repo)

	for _, on := range []bool{true, false, true} {
		patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", fmt.Sprintf(`{"withNoSql":%t,"withStorage":%t}`, on, !on))
		res := parseXR([]byte(repo.files["guest-cosmic-taco/cosmic-taco-api.yaml"]))
		if noSql, storage := res.Spec["nosqlRef"] != nil, res.Spec["objectStorageRefs"] != nil; noSql != on || storage == on {
			t.Fatalf("withNoSql %t, withStorage %t: refs present = %t, %t", on, !on, noSql, storage)
		}
	}
}

func TestGuestPatch_RefusesNamesThatLeaveTheSandbox(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{"launchpad/launchpad-api.yaml": "x"}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)

	cases := []struct {
		workspace, resource string
		want                int
	}{
		{"launchpad", "launchpad-api", http.StatusForbidden},
		{"guest-cosmic-taco/../launchpad", "launchpad-api", http.StatusForbidden},
		{"guest-cosmic-taco", "../launchpad/launchpad-api", http.StatusBadRequest},
		{"guest-cosmic-taco", "..", http.StatusBadRequest},
		{"guest-cosmic-taco", "cosmic-taco-api?ref=x", http.StatusBadRequest},
		{"guest-cosmic-taco", "namespace", http.StatusBadRequest},
		{"guest-cosmic-taco", "other-api", http.StatusNotFound},
	}
	for _, tc := range cases {
		if rec := patchGuest(a, tc.workspace, tc.resource, `{"withCache":true}`); rec.Code != tc.want {
			t.Errorf("patch %q/%q: status = %d, want %d", tc.workspace, tc.resource, rec.Code, tc.want)
		}
	}
	if _, commits := repo.counts(); commits != 0 {
		t.Fatalf("%d commits from refused patches", commits)
	}
	if repo.files["launchpad/launchpad-api.yaml"] != "x" {
		t.Fatal("a file outside the sandbox changed")
	}
}

func TestGuestPatch_UpdatesTheCachedList(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)
	a.resourceCache["guest-cosmic-taco"] = resourceCacheEntry{
		resources: []resourceJSON{{Name: "cosmic-taco-api", Kind: "Api", Spec: map[string]any{}}},
		at:        time.Now(),
	}

	patchGuest(a, "guest-cosmic-taco", "cosmic-taco-api", `{"withCache":true}`)

	if got := a.resourceCache["guest-cosmic-taco"].resources[0].Spec["cache"]; got == nil {
		t.Fatal("the cached list has no cache on the Api straight after the patch")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// cleanup
// ─────────────────────────────────────────────────────────────────────────────

func TestDeleteGuestWorkspaceFiles_IsOneCommitAndSafeToRepeat(t *testing.T) {
	repo := &fakeRepo{files: map[string]string{"launchpad/namespace.yaml": "x"}}
	repo.addGuest("guest-cosmic-taco")
	a := newGuestApp(repo)
	a.resourceCache["guest-cosmic-taco"] = resourceCacheEntry{at: time.Now()}

	for run := range 3 {
		if err := a.deleteGuestWorkspaceFiles(context.Background(), "guest-cosmic-taco"); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
	}

	if _, commits := repo.counts(); commits != 1 {
		t.Fatalf("%d commits for three cleanup runs, want 1", commits)
	}
	if len(repo.files) != 1 || repo.files["launchpad/namespace.yaml"] != "x" {
		t.Fatalf("files left = %v, want only the other workspace", repo.files)
	}
	if _, cached := a.resourceCache["guest-cosmic-taco"]; cached {
		t.Fatal("the deleted sandbox's resources are still cached")
	}
}

func TestLoadGuestWorkspaces_BuildSeconds(t *testing.T) {
	clicked := time.Now().UTC().Truncate(time.Second)
	meta := "createdAt: \"" + clicked.Format(time.RFC3339) + "\"\nphaseTimes:\n  \"0\": \"" + clicked.Format(time.RFC3339) + "\"\n"
	done := "doneAt: \"" + clicked.Add(32*time.Second).Format(time.RFC3339) + "\"\n"
	for name, tc := range map[string]struct {
		yaml string
		want int
	}{
		"still building": {meta, 0},
		"finished":       {meta + done, 32},
	} {
		repo := &fakeRepo{files: map[string]string{}}
		repo.addGuest("guest-cosmic-taco")
		repo.files["guest-cosmic-taco/guest.yaml"] = tc.yaml
		guests, err := newGuestApp(repo).loadGuestWorkspaces(context.Background())
		if err != nil || len(guests) != 1 {
			t.Fatalf("%s: guests = %+v, err = %v", name, guests, err)
		}
		if guests[0].BuildSeconds != tc.want {
			t.Errorf("%s: BuildSeconds = %d, want %d", name, guests[0].BuildSeconds, tc.want)
		}
	}
}
