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
	lokiRefresh = 5 * time.Minute
	lokiRetry   = time.Minute
)

type lokiSeries struct {
	Metric map[string]string `json:"metric"`
	// A timestamp, then the number as text.
	Value [2]any `json:"value"`
}

// queryLoki runs one metric query and returns its current values.
func queryLoki(ctx context.Context, client *http.Client, lokiURL, query string) ([]lokiSeries, error) {
	target := lokiURL + "/loki/api/v1/query?" + url.Values{"query": {query}}.Encode()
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
		return nil, fmt.Errorf("loki returned %d", resp.StatusCode)
	}

	var body struct {
		Data struct {
			Result []lokiSeries `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body.Data.Result, nil
}

// keepFresh runs refresh at startup and then every few minutes, so requests only read memory.
// After a failure the last good answer stays, and the next try comes sooner.
func keepFresh(ctx context.Context, name string, refresh func(context.Context) error) {
	for {
		wait := lokiRefresh
		if err := refresh(ctx); err != nil {
			slog.Warn("loki refresh", "name", name, "err", err)
			wait = lokiRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
