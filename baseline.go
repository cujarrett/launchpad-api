package main

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// The usual round trip to each data store in ms, across every sandbox of the last 7 days.
// It is the median sandbox's median, so one busy sandbox can't set the number.
// Fixed text with no request input, so a visitor never chooses what Prometheus is asked.
const storeBaselineQuery = `1000 * quantile by (store) (0.5, quantile_over_time(0.5, demo_store_round_trip_seconds{namespace=~"guest-.+"}[7d]))`

type storeBaseline struct {
	prometheusURL string
	client        *http.Client

	mu sync.RWMutex
	ms map[string]float64
}

func newStoreBaseline(prometheusURL string) *storeBaseline {
	return &storeBaseline{prometheusURL: prometheusURL, client: &http.Client{Timeout: 20 * time.Second}}
}

// handleGuestBaseline returns milliseconds keyed by demo-api's store name, such as {"Cache": 3}.
func (a *app) handleGuestBaseline(w http.ResponseWriter, r *http.Request) {
	// Sandbox pages such as cosmic-taco.mattjarrett.dev read this from their own origin.
	// The numbers are public and send no credentials, so any origin may read them.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	ms := a.storeBaseline.get()
	if ms == nil {
		http.Error(w, "baseline unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, ms)
}

func (s *storeBaseline) get() map[string]float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ms
}

func (s *storeBaseline) refresh(ctx context.Context) error {
	found, err := querySeries(ctx, s.client, s.prometheusURL+"/api/v1/query", storeBaselineQuery)
	if err != nil {
		return err
	}
	ms := map[string]float64{}
	for _, one := range found {
		text, _ := one.Value[1].(string)
		v, err := strconv.ParseFloat(text, 64)
		// JSON has no NaN or infinity, so one would break the whole answer.
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || one.Metric["store"] == "" {
			continue
		}
		ms[one.Metric["store"]] = math.Round(v)
	}
	s.mu.Lock()
	s.ms = ms
	s.mu.Unlock()
	return nil
}
