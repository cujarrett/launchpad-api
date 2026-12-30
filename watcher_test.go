package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// A sandbox and its pod go away while the watch connection is down. No delete event is
// ever sent, so the watcher has to notice both are missing when it reconnects.
func TestWatcher_NoticesADeleteItMissed(t *testing.T) {
	var gone atomic.Bool
	items := map[string]map[string]any{
		"apis": {"apiVersion": "platform.local.lab/v1alpha1", "kind": "Api", "metadata": map[string]any{"name": "foo-api", "namespace": "guest-foo", "resourceVersion": "1"}},
		"pods": {"apiVersion": "v1", "kind": "Pod", "metadata": map[string]any{"name": "foo-pod", "namespace": "guest-foo", "resourceVersion": "1", "labels": map[string]any{"app": "api"}}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resource := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if resource == "pods" && r.URL.Query().Get("labelSelector") != "app=api" {
			t.Error("the pod watch asks for pods it never shows")
		}
		if r.URL.Query().Get("sendInitialEvents") == "true" {
			// Older API servers answer this, and the client then lists instead.
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Invalid","code":422}`))
			return
		}
		if r.URL.Query().Get("watch") != "" {
			if gone.Load() {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			// The connection drops, and the history it would resume from has expired.
			time.Sleep(50 * time.Millisecond)
			_, _ = w.Write([]byte(`{"type":"ERROR","object":{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}}`))
			return
		}
		list := []any{}
		if item, ok := items[resource]; ok && !gone.Load() {
			list = append(list, item)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "List", "metadata": map[string]any{"resourceVersion": "1"}, "items": list})
	}))
	// The watch context ends first, so no open watch holds the server up.
	t.Cleanup(srv.Close)

	client, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	b := newBroadcaster()
	events := b.subscribe()
	startWatcher(t.Context(), b, client)

	cached := func() int {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return len(b.cache)
	}
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitFor("both to show up", func() bool { return cached() == 2 })
	gone.Store(true)
	waitFor("both to be dropped", func() bool { return cached() == 0 })
	waitFor("open pages to hear the pod is gone", func() bool {
		select {
		case s := <-events:
			return s.Deleted && s.Kind == "Pod" && s.Name == "foo-pod"
		default:
			return false
		}
	})
}
