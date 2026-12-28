package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestStatusStreamKeepsErrorsFromVisitors(t *testing.T) {
	a := &app{bcast: newBroadcaster()}
	a.bcast.publish(ResourceStatus{Workspace: "foo", Kind: "Api", Name: "foo", Message: "foo-error"})
	a.bcast.publish(ResourceStatus{Workspace: "guest-bar", Kind: "Api", Name: "bar", Message: "bar-error"})

	stream := func(roles ...string) string {
		ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), rolesKey, roles), 100*time.Millisecond)
		defer cancel()
		rec := httptest.NewRecorder()
		a.handleStatusWatch(rec, httptest.NewRequest(http.MethodGet, "/api/status/watch", nil).WithContext(ctx))
		return rec.Body.String()
	}

	visitor := stream()
	if strings.Contains(visitor, "foo-error") {
		t.Error("a visitor received a workspace's error text")
	}
	if !strings.Contains(visitor, `"workspace":"foo"`) || !strings.Contains(visitor, "bar-error") {
		t.Errorf("a visitor should still get statuses and sandbox messages, got %s", visitor)
	}
	if !strings.Contains(stream("Contributor"), "foo-error") {
		t.Error("a Contributor should receive the error text")
	}
}

func TestExtractPodStatus_ReportsEveryGuestApiPod(t *testing.T) {
	pod := func(ns, app string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "x", "namespace": ns, "labels": map[string]any{"app": app}},
			"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
		}}
	}
	// An Api with every store off has nothing to wait for, and its page still counts the copy.
	if s := extractPodStatus(pod("guest-cosmic-taco", "api")); s == nil || !s.Ready {
		t.Errorf("Api pod with no stores = %+v, want it ready", s)
	}
	for _, p := range []*unstructured.Unstructured{
		pod("guest-cosmic-taco", "cosmic-taco-api-cache-redis"),
		pod("guest-cosmic-taco", "spa"),
		pod("my-vinyl", "api"),
	} {
		if s := extractPodStatus(p); s != nil {
			t.Errorf("%v pod in %s was reported", p.GetLabels(), p.GetNamespace())
		}
	}
}
