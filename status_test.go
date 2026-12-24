package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
