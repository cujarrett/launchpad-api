package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGuestBaseline(t *testing.T) {
	var gotPath, gotQuery string
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.Query().Get("query")
		_, _ = w.Write([]byte(seriesResult(
			`{"metric":{"store":"Cache"},"value":[1,"2.6"]},` +
				`{"metric":{"store":"Object Storage"},"value":[1,"NaN"]},` +
				`{"metric":{},"value":[1,"9"]}`,
		)))
	}))
	defer prometheus.Close()

	a := &app{storeBaseline: newStoreBaseline(prometheus.URL)}
	ask := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleGuestBaseline(rec, httptest.NewRequest(http.MethodGet, "/api/guest/baseline", nil))
		return rec
	}

	if rec := ask(); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("before the first refresh: status = %d, want 503", rec.Code)
	}
	if err := a.storeBaseline.refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if rec := ask(); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"Cache":3}` {
		t.Errorf("got %d %s, want 200 {\"Cache\":3}", rec.Code, rec.Body.String())
	}
	if got := ask().Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if gotPath != "/api/v1/query" || gotQuery != storeBaselineQuery {
		t.Errorf("asked Prometheus %s %q", gotPath, gotQuery)
	}
}
