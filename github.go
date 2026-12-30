package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type githubClient struct {
	token     string // read-write PAT, the local-development fallback
	tokenFile string // mounted Secret, re-read per request so a rotation lands without a restart
	owner     string
	repo      string
	client    *http.Client

	// Every write moves main, so concurrent writes make each other's commits stale.
	// Phase records commit alongside sandbox creates, so writes take turns.
	writeMu sync.Mutex

	// 401s from GitHub, exported on /metrics so an expired or revoked token alerts.
	authFailures atomic.Uint64
}

type authFailureCounter struct {
	next  http.RoundTripper
	count *atomic.Uint64
}

func (t authFailureCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.count.Add(1)
	}
	return resp, err
}

type ghEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "file" or "dir"
	Path string `json:"path"`
}

func newGithubClient(token, tokenFile, owner, repo string) *githubClient {
	// Go's default Transport only keeps 2 idle connections per host. Guest
	// sandbox creation fans out several concurrent calls to api.github.com
	// (reads + writes), and GET /api/workspaces cache-miss requests share this
	// same client - with only 2 idle conns, that concurrency thrashes the pool
	// and forces a fresh TCP+TLS handshake per request, which was dragging
	// down unrelated reads under load. Raise the per-host idle pool so
	// concurrent requests can reuse connections instead of re-dialing.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 20
	c := &githubClient{
		token:     token,
		tokenFile: tokenFile,
		owner:     owner,
		repo:      repo,
	}
	c.client = &http.Client{Timeout: 10 * time.Second, Transport: authFailureCounter{next: transport, count: &c.authFailures}}
	return c
}

func (c *githubClient) contentsURL(path string) string {
	return fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/%s", c.owner, c.repo, path)
}

// listDir answers a missing directory like an empty one. A workspace directory only
// exists once a file is committed into it, and GitHub lags a commit by a moment.
func (c *githubClient) listDir(ctx context.Context, path string) ([]ghEntry, error) {
	var entries []ghEntry
	err := c.apiJSON(ctx, http.MethodGet, c.contentsURL(path), nil, &entries)
	if githubStatus(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %q: %w", path, err)
	}
	return entries, nil
}

// fileContent reads a file, or returns errNotFound.
func (c *githubClient) fileContent(ctx context.Context, path string) ([]byte, error) {
	content, _, err := c.readFile(ctx, path)
	return content, err
}

// readFile also returns the SHA, which GitHub wants back when the file is changed.
func (c *githubClient) readFile(ctx context.Context, path string) (content []byte, sha string, err error) {
	var f struct {
		SHA     string `json:"sha"`
		Content string `json:"content"`
	}
	err = c.apiJSON(ctx, http.MethodGet, c.contentsURL(path), nil, &f)
	if githubStatus(err) == http.StatusNotFound {
		return nil, "", fmt.Errorf("read %s: %w", path, errNotFound)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", path, err)
	}
	// GitHub breaks the base64 text into lines.
	content, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
	return content, f.SHA, err
}

// authToken prefers the mounted file so a rotated PAT is picked up without a
// restart. The env var stays as the fallback, which is how it is set locally.
func (c *githubClient) authToken() string {
	if c.tokenFile != "" {
		if b, err := os.ReadFile(c.tokenFile); err == nil {
			if t := strings.TrimSpace(string(b)); t != "" {
				return t
			}
		}
	}
	return c.token
}

func (c *githubClient) setHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.authToken())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "launchpad-api/1")
}
