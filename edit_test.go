package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const editSample = `# Why this API exists.
apiVersion: platform.local.lab/v1alpha1
kind: Api
metadata:
  name: foo-api
  annotations:
    example.com/keep: "me"
spec:
  parameters:
    image: ghcr.io/foo/bar:sha-1 # pinned by CI
    replicas: 1 # one is enough
    sqlRef:
      # shared with the reports job
      name: foo-sql
      backend: private-cloud
    provides:
      - name: baz
        allowedCallers:
          - {namespace: foo, app: bar}
    # talks to the outside
    consumes:
      - {host: api.example.com}
`

func TestEditXR_TouchesOnlyWhatChanged(t *testing.T) {
	cases := map[string]struct {
		patch map[string]any
		old   string
		new   string
	}{
		"change a number": {map[string]any{"replicas": 3.0}, "    replicas: 1 # one is enough", "    replicas: 3 # one is enough"},
		"add a setting":   {map[string]any{"size": "md"}, "      - {host: api.example.com}\n", "      - {host: api.example.com}\n    size: md\n"},
		"remove":          {map[string]any{"replicas": nil}, "    replicas: 1 # one is enough\n", ""},
		"nested":          {map[string]any{"sqlRef": map[string]any{"name": "bar-sql"}}, "      name: foo-sql", "      name: bar-sql"},
		"add a block":     {map[string]any{"cache": map[string]any{"enabled": true}}, "      - {host: api.example.com}\n", "      - {host: api.example.com}\n    cache:\n      enabled: true\n"},
		"remove a block":  {map[string]any{"sqlRef": nil}, "    sqlRef:\n      # shared with the reports job\n      name: foo-sql\n      backend: private-cloud\n", ""},
		"add to a list": {
			map[string]any{"consumes": []any{map[string]any{"host": "api.example.com"}, map[string]any{"host": "foo.example.com", "port": 8443.0}}},
			"      - {host: api.example.com}\n",
			"      - {host: api.example.com}\n      - host: foo.example.com\n        port: 8443\n",
		},
		"already gone": {map[string]any{"topicRef": nil}, "", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := editXR([]byte(editSample), tc.patch)
			if err != nil {
				t.Fatal(err)
			}
			if want := strings.Replace(editSample, tc.old, tc.new, 1); string(got) != want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestEditXR_Refuses(t *testing.T) {
	sql := "apiVersion: platform.local.lab/v1alpha1\nkind: Sql\nmetadata:\n  name: foo\nspec:\n  parameters:\n    storageSize: 10Gi\n"
	cases := map[string]struct {
		file  string
		patch map[string]any
	}{
		"the image, which CI owns":         {editSample, map[string]any{"image": "evil"}},
		"another workspace":                {editSample, map[string]any{"namespace": "bar"}},
		"a smaller disk":                   {sql, map[string]any{"storageSize": "5Gi"}},
		"a required setting being removed": {sql, map[string]any{"storageSize": nil}},
		"text that breaks the file":        {editSample, map[string]any{"readinessCheckPath": "\n\tfoo"}},
		"a file that is not ours":          {"apiVersion: v1\nkind: Secret\n", map[string]any{"replicas": 2.0}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got, err := editXR([]byte(tc.file), tc.patch); err == nil {
				t.Fatalf("accepted:\n%s", got)
			}
		})
	}
}

func TestEditXR_TextCannotAddSettings(t *testing.T) {
	got, err := editXR([]byte(editSample), map[string]any{"host": "foo\n    image: evil"})
	if err == nil && strings.Contains(string(got), "\n    image: evil") && parseXR(got).Spec["image"] != "ghcr.io/foo/bar:sha-1" {
		t.Fatalf("a value added a setting:\n%s", got)
	}
}

// deployingRepo is one file that a CI deploy changes just before the first write.
type deployingRepo struct {
	content string
	version int
	deleted bool
	deploy  func(string) string
}

func (f *deployingRepo) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	}
	if !strings.HasSuffix(req.URL.Path, "/foo/foo-api.yaml") {
		if req.Method == http.MethodPut {
			return reply(http.StatusCreated, "{}")
		}
		return reply(http.StatusNotFound, "{}")
	}
	if req.Method == http.MethodGet && f.deleted {
		return reply(http.StatusNotFound, "{}")
	}
	if req.Method == http.MethodGet {
		body, _ := json.Marshal(map[string]string{"sha": fmt.Sprint(f.version), "content": base64.StdEncoding.EncodeToString([]byte(f.content))})
		return reply(http.StatusOK, string(body))
	}
	if f.deploy != nil {
		f.content, f.deploy = f.deploy(f.content), nil
		f.version++
	}
	var put struct{ SHA, Content string }
	if err := json.NewDecoder(req.Body).Decode(&put); err != nil {
		return nil, err
	}
	if put.SHA != fmt.Sprint(f.version) {
		return reply(http.StatusConflict, "{}")
	}
	if req.Method == http.MethodDelete {
		f.deleted = true
		return reply(http.StatusOK, "{}")
	}
	raw, _ := base64.StdEncoding.DecodeString(put.Content)
	f.content = string(raw)
	f.version++
	return reply(http.StatusOK, "{}")
}

func editApp(repo http.RoundTripper) http.Handler {
	gh := newGithubClient("token", "", "foo", "bar")
	gh.client.Transport = repo
	a := &app{gh: gh, resourceCache: map[string]resourceCacheEntry{"foo": {expires: time.Now().Add(resourcesTTL)}}}
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /api/workspaces/{name}/resources/{resource}", a.handleEditResource)
	mux.HandleFunc("POST /api/workspaces/{name}/resources", a.handleCreateResource)
	return (&authMiddleware{disabled: true}).requireAuth(mux)
}

func send(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestEditResource_KeepsADeployThatLandedMeanwhile(t *testing.T) {
	repo := &deployingRepo{content: editSample, deploy: func(s string) string { return strings.Replace(s, "sha-1", "sha-2", 1) }}
	rec := send(editApp(repo), http.MethodPatch, "/api/workspaces/foo/resources/foo-api", `{"replicas":3}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(repo.content, "sha-2") || !strings.Contains(repo.content, "replicas: 3") {
		t.Fatalf("lost a change:\n%s", repo.content)
	}
}

func TestDeleteFile_SurvivesADeployThatLandedMeanwhile(t *testing.T) {
	repo := &deployingRepo{content: editSample, deploy: func(s string) string { return s + "\n" }}
	gh := newGithubClient("token", "", "foo", "bar")
	gh.client.Transport = repo
	if err := gh.deleteFile(t.Context(), "foo/foo-api.yaml", "delete"); err != nil || !repo.deleted {
		t.Fatalf("deleted = %t, err = %v", repo.deleted, err)
	}
	if err := gh.deleteFile(t.Context(), "foo/foo-api.yaml", "delete"); !errors.Is(err, errNotFound) {
		t.Fatalf("deleting a missing file: err = %v, want errNotFound", err)
	}
}

func TestEditResource_Answers(t *testing.T) {
	for body, want := range map[string]int{`{}`: 400, `nope`: 400, `{"image":"x"}`: 422} {
		if rec := send(editApp(&deployingRepo{content: editSample}), http.MethodPatch, "/api/workspaces/foo/resources/foo-api", body); rec.Code != want {
			t.Errorf("%s: status = %d, want %d", body, rec.Code, want)
		}
	}
	if rec := send(editApp(&deployingRepo{}), http.MethodPatch, "/api/workspaces/foo/resources/gone", `{"replicas":2}`); rec.Code != 404 {
		t.Errorf("missing file: status = %d, want 404", rec.Code)
	}
}

func TestEditResource_NeedsContributor(t *testing.T) {
	a := &app{}
	rec := httptest.NewRecorder()
	a.handleEditResource(rec, httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"replicas":2}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestCreateResource_NeverReplacesAnExistingOne(t *testing.T) {
	repo := &deployingRepo{content: editSample}
	rec := send(editApp(repo), http.MethodPost, "/api/workspaces/foo/resources", `{"kind":"Api","name":"foo-api","params":{"image":"new"}}`)
	if rec.Code != http.StatusConflict || repo.content != editSample {
		t.Fatalf("status = %d, file:\n%s", rec.Code, repo.content)
	}
}

func TestExtractStatus_HostAndLastChange(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "foo", "namespace": "bar"},
		"spec":     map[string]any{"parameters": map[string]any{"host": "foo.example.com"}},
	}}
	at := func(h int) *metav1.Time { return &metav1.Time{Time: time.Date(2026, 1, 2, h, 0, 0, 0, time.UTC)} }
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		{Manager: "crossplane", Operation: "Apply", Time: at(5)},
		{Manager: "argocd-controller", Operation: "Apply", Time: at(3)},
	})
	s := extractStatus(obj, "Spa")
	if s.Host != "foo.example.com" || s.ChangedAt != "2026-01-02T03:00:00Z" {
		t.Fatalf("host = %q, changedAt = %q", s.Host, s.ChangedAt)
	}
}
