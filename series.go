package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

const (
	seriesRefresh = 5 * time.Minute
	seriesRetry   = time.Minute
)

type series struct {
	Metric map[string]string `json:"metric"`
	// A timestamp, then the number as text.
	Value [2]any `json:"value"`
}

// querySeries runs one metric query and returns its current values.
// Loki and Prometheus answer in the same format. Only the endpoint differs.
func querySeries(ctx context.Context, client *http.Client, endpoint, query string) ([]series, error) {
	target := endpoint + "?" + url.Values{"query": {query}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned %d", endpoint, resp.StatusCode)
	}

	var body struct {
		Data struct {
			Result []series `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body.Data.Result, nil
}

// keepFresh runs refresh at startup and then on a timer, so requests only read memory.
// After a failure the last good answer stays, and the next try comes sooner.
func keepFresh(ctx context.Context, name string, every time.Duration, refresh func(context.Context) error) {
	for {
		wait := every
		if err := refresh(ctx); err != nil {
			slog.Warn("refresh", "name", name, "err", err)
			wait = min(every, seriesRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
