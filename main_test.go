package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ─────────────────────────────────────────────────────────────────────────────
// validate
// ─────────────────────────────────────────────────────────────────────────────

func TestValidate_MissingKind(t *testing.T) {
	err := validate(writeRequest{Name: "foo"})
	if err == nil || !strings.Contains(err.Error(), "kind is required") {
		t.Fatalf("expected kind error, got %v", err)
	}
}

func TestValidate_Sql_StorageSize(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
		ok     bool
	}{
		{"private-cloud with size", map[string]any{"backend": "private-cloud", "storageSize": "1Gi"}, true},
		{"default backend needs size", map[string]any{}, false},
		{"bad size", map[string]any{"storageSize": "1GB"}, false},
		{"cap is allowed", map[string]any{"storageSize": "100Gi"}, true},
		{"too big", map[string]any{"storageSize": "101Gi"}, false},
		{"not whole gi", map[string]any{"storageSize": "512Mi"}, false},
		{"public-cloud needs a size", map[string]any{"backend": "public-cloud"}, false},
		{"public-cloud below 20Gi", map[string]any{"backend": "public-cloud", "storageSize": "10Gi"}, false},
		{"public-cloud at 20Gi", map[string]any{"backend": "public-cloud", "storageSize": "20Gi"}, true},
	}
	for _, c := range cases {
		err := validate(writeRequest{Kind: "Sql", Name: "foo-db", Params: c.params})
		if (err == nil) != c.ok {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
}

func TestValidate_MissingName(t *testing.T) {
	err := validate(writeRequest{Kind: "Api"})
	if err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("expected name error, got %v", err)
	}
}

func TestValidate_InvalidName(t *testing.T) {
	err := validate(writeRequest{Kind: "Api", Name: "UPPERCASE"})
	if err == nil || !strings.Contains(err.Error(), "invalid resource name") {
		t.Fatalf("expected name validation error, got %v", err)
	}
}

func TestValidate_UnknownKind(t *testing.T) {
	err := validate(writeRequest{Kind: "XFoo", Name: "my-resource"})
	if err == nil || !strings.Contains(err.Error(), "unknown kind") {
		t.Fatalf("expected unknown kind error, got %v", err)
	}
}

func TestValidate_Api_Valid(t *testing.T) {
	err := validate(writeRequest{
		Kind:   "Api",
		Name:   "my-api",
		Params: map[string]any{"image": "ghcr.io/foo/bar:latest"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_Api_MissingImage(t *testing.T) {
	err := validate(writeRequest{Kind: "Api", Name: "my-api"})
	if err == nil || !strings.Contains(err.Error(), "params.image") {
		t.Fatalf("expected image error, got %v", err)
	}
}

func TestValidate_Spa_Valid(t *testing.T) {
	err := validate(writeRequest{
		Kind:   "Spa",
		Name:   "my-spa",
		Params: map[string]any{"image": "ghcr.io/foo/spa:1.0", "host": "spa.example.com"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_Spa_MissingHost(t *testing.T) {
	err := validate(writeRequest{
		Kind:   "Spa",
		Name:   "my-spa",
		Params: map[string]any{"image": "ghcr.io/foo/spa:1.0"},
	})
	if err == nil || !strings.Contains(err.Error(), "params.host") {
		t.Fatalf("expected host error, got %v", err)
	}
}

func TestValidate_Topic_Valid(t *testing.T) {
	err := validate(writeRequest{
		Kind:   "Topic",
		Name:   "my-topic",
		Params: map[string]any{"streamName": "events", "subjects": []string{"foo.>"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_Subscription_Valid(t *testing.T) {
	err := validate(writeRequest{
		Kind:   "Subscription",
		Name:   "my-sub",
		Params: map[string]any{"topicRef": "events"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidate_Wordpress_Valid(t *testing.T) {
	err := validate(writeRequest{
		Kind:   "Wordpress",
		Name:   "my-wp",
		Params: map[string]any{"host": "wp.example.com"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Line breaks YAML honours beyond \n and \r, and a list item, which the old
// string-only check never looked at.
func TestRenderResource_Injection(t *testing.T) {
	cases := map[string]writeRequest{
		"newline":   {Kind: "Api", Name: "a", Params: map[string]any{"namespace": "dev", "image": "foo\nmetadata: {namespace: kube-system}"}},
		"nel":       {Kind: "Api", Name: "a", Params: map[string]any{"namespace": "dev", "image": "foo\u0085evil: x"}},
		"separator": {Kind: "Api", Name: "a", Params: map[string]any{"namespace": "dev", "image": "foo\u2028evil: x"}},
		"list item": {Kind: "Topic", Name: "a", Params: map[string]any{"namespace": "dev", "streamName": "S", "subjects": []any{"a\n---\nkind: RoleBinding"}}},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := RenderResource(req)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			dec := yaml.NewDecoder(strings.NewReader(out))
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				t.Fatalf("parse: %v\n%s", err, out)
			}
			if err := dec.Decode(&map[string]any{}); err != io.EOF {
				t.Fatalf("rendered more than one document:\n%s", out)
			}
			meta := doc["metadata"].(map[string]any)
			if meta["namespace"] != "dev" {
				t.Errorf("namespace = %v, want dev:\n%s", meta["namespace"], out)
			}
			for k := range doc["spec"].(map[string]any)["parameters"].(map[string]any) {
				if k == "evil" {
					t.Errorf("injected key reached parameters:\n%s", out)
				}
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// RenderResource
// ─────────────────────────────────────────────────────────────────────────────

func TestRenderResource_Api(t *testing.T) {
	yaml, err := RenderResource(writeRequest{
		Kind:      "Api",
		Name:      "my-api",
		Workspace: "dev",
		Params:    map[string]any{"image": "ghcr.io/foo/bar:1.0", "namespace": "dev"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The poll-interval annotation is what keeps AWS binding secrets from waiting
	// a full minute for Crossplane's next render pass.
	for _, want := range []string{"kind: Api", `name: "my-api"`, `image: "ghcr.io/foo/bar:1.0"`, `crossplane.io/poll-interval: "5s"`} {
		if !strings.Contains(yaml, want) {
			t.Errorf("expected %q in rendered YAML:\n%s", want, yaml)
		}
	}
}

func TestRenderResource_WorkflowSandbox(t *testing.T) {
	wf, err := RenderResource(writeRequest{
		Kind:   "WorkflowSpace",
		Name:   "neon-volcano-workflow-space",
		Params: buildGuestParams("guest-neon-volcano", "neon-volcano-workflow-space", "WorkflowSpace", "", nil, guestDemo{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kind: WorkflowSpace", `namespace: "guest-neon-volcano"`, `retention: "24h"`} {
		if !strings.Contains(wf, want) {
			t.Errorf("expected %q in rendered WorkflowSpace:\n%s", want, wf)
		}
	}

	api, err := RenderResource(writeRequest{
		Kind: "Api",
		Name: "neon-volcano-api",
		Params: map[string]any{
			"image": "ghcr.io/cujarrett/demo-workflow:latest", "namespace": "guest-neon-volcano",
			"replicas": 2, "workflowSpaceRef": "neon-volcano-workflow-space",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"replicas: 2", "workflowSpaceRef:\n      name: \"neon-volcano-workflow-space\""} {
		if !strings.Contains(api, want) {
			t.Errorf("expected %q in rendered Api:\n%s", want, api)
		}
	}
}

func TestRenderResource_Api_DefaultPort(t *testing.T) {
	yaml, err := RenderResource(writeRequest{
		Kind:   "Api",
		Name:   "my-api",
		Params: map[string]any{"image": "foo:latest", "namespace": "dev"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(yaml, "port: 8080") {
		t.Errorf("expected default port 8080 in rendered YAML:\n%s", yaml)
	}
}

func TestRenderResource_Spa(t *testing.T) {
	yaml, err := RenderResource(writeRequest{
		Kind:   "Spa",
		Name:   "my-spa",
		Params: map[string]any{"image": "foo:latest", "host": "spa.example.com", "namespace": "dev"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{"kind: Spa", `host: "spa.example.com"`} {
		if !strings.Contains(yaml, want) {
			t.Errorf("expected %q in rendered YAML:\n%s", want, yaml)
		}
	}
}

func TestRenderResource_Api_OptionalHost(t *testing.T) {
	yaml, err := RenderResource(writeRequest{
		Kind:   "Api",
		Name:   "my-api",
		Params: map[string]any{"image": "foo:latest", "namespace": "dev", "host": "api.example.com"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(yaml, `host: "api.example.com"`) {
		t.Errorf("expected host in rendered YAML:\n%s", yaml)
	}
}

func TestRenderResource_Sql(t *testing.T) {
	yaml, err := RenderResource(writeRequest{
		Kind:   "Sql",
		Name:   "my-db",
		Params: map[string]any{"namespace": "dev"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(yaml, "kind: Sql") {
		t.Errorf("expected kind Sql in rendered YAML:\n%s", yaml)
	}
}

func TestRenderResource_UnknownKind(t *testing.T) {
	_, err := RenderResource(writeRequest{Kind: "XFoo", Name: "x"})
	if err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestRenderNamespace_OnlySandboxesGetTheSandboxLabel(t *testing.T) {
	for name, want := range map[string]string{"guest-cosmic-taco": "true", "my-workspace": ""} {
		var ns struct {
			Metadata struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(RenderNamespace(name)), &ns); err != nil {
			t.Fatal(err)
		}
		if got := ns.Metadata.Labels["platform.local.lab/sandbox"]; got != want {
			t.Errorf("%s: sandbox label = %q, want %q", name, got, want)
		}
		if ns.Metadata.Labels["istio-injection"] != "enabled" {
			t.Errorf("%s: istio-injection label is missing", name)
		}
	}
}

func TestRenderNamespace(t *testing.T) {
	yaml := RenderNamespace("my-workspace")
	// The sync-wave is what keeps namespace teardown from deadlocking on
	// managed-resource finalizers, and the two labels are what admission policy
	// matches on, so assert them rather than trust them.
	for _, want := range []string{
		"kind: Namespace",
		"name: my-workspace",
		`platform.local.lab/workloads: "true"`,
		// The render check refuses a namespace without these.
		"pod-security.kubernetes.io/enforce: restricted",
		"pod-security.kubernetes.io/warn: restricted",
		"pod-security.kubernetes.io/audit: restricted",
		"istio-injection: enabled",
		`argocd.argoproj.io/sync-wave: "-1"`,
	} {
		if !strings.Contains(yaml, want) {
			t.Errorf("expected %q in namespace YAML:\n%s", want, yaml)
		}
	}
}

func TestIsGuestName(t *testing.T) {
	cases := map[string]bool{
		"guest-phantom-burrito":            true,
		"phantom-burrito":                  false,
		"guest-foo-bar":                    false,
		"guest-burrito-phantom":            false,
		"guest-phantom-burrito-api":        false,
		"guest-phantom":                    false,
		"guest-phantom-burrito/../my-app":  false,
		"guest-phantom-burrito%2F..":       false,
		"guest-a/../my-vinyl":              false,
		"guest-a/../../launchpad":          false,
		"guest-a?ref=main":                 false,
		"guest-" + strings.Repeat("a", 64): false,
	}
	for name, want := range cases {
		if got := isGuestName(name); got != want {
			t.Errorf("isGuestName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestExtractStatus_ComposedKinds(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "foo-api", "namespace": "guest-foo"},
		"spec": map[string]any{"crossplane": map[string]any{"resourceRefs": []any{
			map[string]any{"kind": "Deployment", "apiVersion": "apps/v1"},
			map[string]any{"kind": "Role", "apiVersion": "iam.aws.m.upbound.io/v1beta1"},
			map[string]any{"kind": "RoleAssignment", "apiVersion": "app.azuread.m.upbound.io/v1beta1"},
		}}},
	}}
	got := strings.Join(extractStatus(obj, "Api").Composed, ",")
	if got != "Deployment,AWS Role,Entra RoleAssignment" {
		t.Fatalf("got %s, want Deployment,AWS Role,Entra RoleAssignment", got)
	}
}

func TestGuestListAllowsAnyOrigin(t *testing.T) {
	a := &app{guestListCache: []guestWorkspaceJSON{}, guestListCacheAt: time.Now()}
	rec := httptest.NewRecorder()
	a.handleListGuestWorkspaces(rec, httptest.NewRequest(http.MethodGet, "/api/guest/workspaces", nil))
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
	}
}

func TestScrubMessage(t *testing.T) {
	in := `cannot create: AccessDenied: User: arn:aws:sts::123456789012:assumed-role/xp-abc/s is not authorized, account 123456789012, tenant 7f4c1900-e63c-456b-ab5f-898189b24ec4`
	got := scrubMessage(in)
	for _, leak := range []string{"123456789012", "assumed-role", "7f4c1900"} {
		if strings.Contains(got, leak) {
			t.Errorf("message still contains %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "AccessDenied") || !strings.Contains(got, "is not authorized") {
		t.Errorf("message lost its meaning: %s", got)
	}
}

// ───────────────────────────────────────────────
// guest resource reads and builds
// ───────────────────────────────────────────────

// fakeContents answers GitHub Contents API requests by path, and 500s anything else.
type fakeContents map[string]string

func (f fakeContents) RoundTrip(r *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(r.URL.Path, "/repos/foo/bar/contents/")
	body, ok := f[path]
	code := http.StatusOK
	if !ok {
		code, body = http.StatusInternalServerError, "{}"
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

// knownGuest puts a running sandbox in the cached guest list, as a create does.
func knownGuest(a *app, name string) {
	now := time.Now().UTC()
	a.guestListCache = append(a.guestListCache, guestWorkspaceJSON{
		Name:      name,
		CreatedAt: now.Format(time.RFC3339),
		ExpiresAt: now.Add(guestTTL).Format(time.RFC3339),
	})
	a.guestListCacheAt = time.Now()
}

func TestListResources_FailedFetchIsAnErrorAndNotCached(t *testing.T) {
	gh := newGithubClient("token", "", "foo", "bar")
	gh.client.Transport = fakeContents{
		"guest-foo-bar": `[{"name":"foo-api.yaml","path":"guest-foo-bar/foo-api.yaml","type":"file"}]`,
	}
	a := &app{gh: gh, resourceCache: map[string]resourceCacheEntry{}}
	knownGuest(a, "guest-foo-bar")

	req := httptest.NewRequest(http.MethodGet, "/api/workspaces/guest-foo-bar/resources", nil)
	req.SetPathValue("name", "guest-foo-bar")
	rec := httptest.NewRecorder()
	a.handleListResources(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 so the page can't read the sandbox as empty", rec.Code)
	}
	if _, cached := a.resourceCache["guest-foo-bar"]; cached {
		t.Fatal("a failed read was cached")
	}
}

func TestListResources_EmptyListIsNotCached(t *testing.T) {
	gh := newGithubClient("token", "", "foo", "bar")
	gh.client.Transport = fakeContents{
		"guest-foo-bar": `[{"name":"guest.yaml","path":"guest-foo-bar/guest.yaml","type":"file"}]`,
	}
	a := &app{gh: gh, resourceCache: map[string]resourceCacheEntry{}}
	knownGuest(a, "guest-foo-bar")

	req := httptest.NewRequest(http.MethodGet, "/api/workspaces/guest-foo-bar/resources", nil)
	req.SetPathValue("name", "guest-foo-bar")
	rec := httptest.NewRecorder()
	a.handleListResources(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if _, cached := a.resourceCache["guest-foo-bar"]; cached {
		t.Fatal("an empty list was cached, so a read just after a build stays empty")
	}
}

func TestGuestBatch_RefusesASecondBuild(t *testing.T) {
	gh := newGithubClient("token", "", "foo", "bar")
	gh.client.Transport = fakeContents{
		"guest-cosmic-taco": `[{"name":"guest.yaml","type":"file"},{"name":"cosmic-taco-api.yaml","type":"file"}]`,
	}
	a := &app{gh: gh}
	knownGuest(a, "guest-cosmic-taco")

	req := httptest.NewRequest(http.MethodPost, "/api/guest/workspaces/guest-cosmic-taco/resources/batch", strings.NewReader(`{"kind":"Api"}`))
	req.SetPathValue("name", "guest-cosmic-taco")
	rec := httptest.NewRecorder()
	a.handleCreateGuestResourceBatch(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
}

func TestGuestCreate_RefusesAKindGuestsCannotPick(t *testing.T) {
	a := &app{}
	req := httptest.NewRequest(http.MethodPost, "/api/guest/workspaces", strings.NewReader(`{"name":"foo-bar","kind":"Wordpress"}`))
	rec := httptest.NewRecorder()
	a.handleCreateGuestWorkspace(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
}

func TestGuestMetaYAML_StampsTheClickWithADemo(t *testing.T) {
	now := time.Date(2026, 12, 4, 23, 52, 20, 0, time.UTC)
	var meta struct {
		CreatedAt  string            `yaml:"createdAt"`
		PhaseTimes map[string]string `yaml:"phaseTimes"`
	}
	if err := yaml.Unmarshal([]byte(guestMetaYAML(now, true)), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.PhaseTimes["0"] != meta.CreatedAt || meta.CreatedAt != "2026-12-04T23:52:20Z" {
		t.Fatalf("phase 0 = %q, createdAt = %q, want both 2026-12-04T23:52:20Z", meta.PhaseTimes["0"], meta.CreatedAt)
	}
	if err := yaml.Unmarshal([]byte(guestMetaYAML(now, false)), &meta); err != nil {
		t.Fatal(err)
	}
}

func TestRenderGuestDemo_FullApiDemoIsOneCommit(t *testing.T) {
	files, names, err := renderGuestDemo("guest-foo-bar", fullGuestDemo("Api"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	specs := map[string]string{}
	for _, f := range files {
		res := parseXR([]byte(f.Content))
		if res == nil {
			t.Fatalf("%s does not parse as an XR", f.Path)
		}
		kinds = append(kinds, res.Kind)
		specs[res.Kind] = f.Content
	}
	// The page's route and the API's permission only work as a pair.
	for kind, want := range map[string]string{
		"Spa": "apiProxies:\n      - path: /api/\n        app: \"foo-bar-api\"",
		"Api": "- namespace: \"guest-foo-bar\"\n            app: \"foo-bar-spa\"",
	} {
		if !strings.Contains(specs[kind], want) {
			t.Errorf("%s does not declare %q:\n%s", kind, want, specs[kind])
		}
	}
	for kind, want := range map[string]string{
		"Spa": `host: "foo-bar.mattjarrett.dev"`,
		"Api": `host: "foo-bar-api.mattjarrett.dev"`,
	} {
		if !strings.Contains(specs[kind], want) {
			t.Errorf("%s does not declare %q:\n%s", kind, want, specs[kind])
		}
	}
	if got := strings.Join(kinds, ","); got != "ObjectStorage,Sql,NoSql,Spa,Api" {
		t.Fatalf("kinds = %s, want ObjectStorage,Sql,NoSql,Spa,Api", got)
	}
	if len(names) != len(files) {
		t.Fatalf("%d names for %d files", len(names), len(files))
	}
}

func TestDeleteResource_RefusesInfraFiles(t *testing.T) {
	for _, name := range []string{"namespace", "guest"} {
		req := httptest.NewRequest(http.MethodDelete, "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), rolesKey, []string{"Contributor"}))
		req.SetPathValue("name", "shop")
		req.SetPathValue("resource", name)
		rec := httptest.NewRecorder()
		// No GitHub client: a request that got past the check would panic.
		(&app{}).handleDeleteResource(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("delete %s = %d, want 400", name, rec.Code)
		}
	}
}

func TestAuthDisabled_IsRefusedInACluster(t *testing.T) {
	t.Setenv("ENTRA_AUTH_DISABLED", "true")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := newAuthMiddleware(t.Context()); err != nil {
		t.Errorf("local dev: %v", err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	if _, err := newAuthMiddleware(t.Context()); err == nil {
		t.Error("sign-in was off inside a cluster")
	}
}
