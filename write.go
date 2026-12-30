package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

var (
	errNotFound = errors.New("file not found")
	errExists   = errors.New("file already exists")
)

// upsertFile writes a file whether or not it is already there.
func (c *githubClient) upsertFile(ctx context.Context, path, message, content string) error {
	return c.editFile(ctx, path, message, func([]byte) ([]byte, error) { return []byte(content), nil })
}

// createFile writes a new file, or returns errExists and changes nothing.
func (c *githubClient) createFile(ctx context.Context, path, message, content string) error {
	return c.editFile(ctx, path, message, func(old []byte) ([]byte, error) {
		if old != nil {
			return nil, errExists
		}
		return []byte(content), nil
	})
}

// commitIdentity is the homelab-workspaces-deployer GitHub App.
// GitHub finds the logo beside a commit by this email address.
var commitIdentity = map[string]string{
	"name":  "launchpad",
	"email": "344521357+homelab-workspaces-deployer[bot]@users.noreply.github.com",
}

// deleteFile removes a file, or returns errNotFound.
func (c *githubClient) deleteFile(ctx context.Context, path, message string) error {
	return c.editFile(ctx, path, message, func(old []byte) ([]byte, error) {
		if old == nil {
			return nil, errNotFound
		}
		return nil, nil
	})
}

// editFile changes a file through edit, which gets nil when there is no file yet.
// When edit returns nil, the file is deleted.
// GitHub refuses a write when the file moved on, for example after a CI deploy.
// The loop then reads the new version and applies the same change to that.
func (c *githubClient) editFile(ctx context.Context, path, message string, edit func([]byte) ([]byte, error)) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var err error
	for attempt := range 4 {
		time.Sleep(time.Duration(attempt) * 300 * time.Millisecond)
		old, sha, readErr := c.readFile(ctx, path)
		if readErr != nil && !errors.Is(readErr, errNotFound) {
			return readErr
		}
		changed, editErr := edit(old)
		if editErr != nil {
			return editErr
		}

		body := map[string]any{"message": message, "committer": commitIdentity}
		if old != nil {
			body["sha"] = sha
		}
		method := http.MethodPut
		switch {
		case changed == nil:
			method = http.MethodDelete
		case old != nil && bytes.Equal(changed, old):
			return nil
		default:
			body["content"] = base64.StdEncoding.EncodeToString(changed)
		}
		if err = c.apiJSON(ctx, method, c.contentsURL(path), body, nil); githubStatus(err) != http.StatusConflict {
			return err
		}
	}
	return err
}

// batchFile is one file to write, or delete, as part of an atomic multi-file commit.
type batchFile struct {
	Path    string
	Content string
	Delete  bool
}

// upsertFilesAtomic writes multiple files in a single commit via the Git Data
// API (tree/commit/ref), so a batch of related resources (e.g. an Api plus
// its database/storage add-ons) either all land or none do.
//
// Other endpoints (e.g. phase recording) write to the same branch via
// separate single-file commits, so the ref can move between this function's
// read of it and its write to it. GitHub rejects that write as a
// non-fast-forward. The retry rebuilds the tree and commit from the branch's
// current tip rather than just re-attempting the ref update, because a tree
// built against a stale base is itself invalid once the tip has moved.
func (c *githubClient) upsertFilesAtomic(ctx context.Context, files []batchFile, message string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	const branch = "main"
	// The branch read returns the tip commit and its tree in one round trip.
	branchURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/branches/%s", c.owner, c.repo, branch)
	updateRefURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/git/refs/heads/%s", c.owner, c.repo, branch)

	// Commits from outside this process, such as CI deploys, can still move main.
	const maxAttempts = 5
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 300 * time.Millisecond)
		}

		var tip struct {
			Commit struct {
				SHA    string `json:"sha"`
				Commit struct {
					Tree struct {
						SHA string `json:"sha"`
					} `json:"tree"`
				} `json:"commit"`
			} `json:"commit"`
		}
		if err := c.apiJSON(ctx, http.MethodGet, branchURL, nil, &tip); err != nil {
			return fmt.Errorf("get branch: %w", err)
		}
		baseCommitSHA := tip.Commit.SHA

		treeEntries := make([]map[string]any, 0, len(files))
		for _, f := range files {
			entry := map[string]any{"path": f.Path, "mode": "100644", "type": "blob"}
			if f.Delete {
				// A null sha is how the Git Trees API removes a path.
				entry["sha"] = nil
			} else {
				entry["content"] = f.Content
			}
			treeEntries = append(treeEntries, entry)
		}
		var newTree struct {
			SHA string `json:"sha"`
		}
		treeURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/git/trees", c.owner, c.repo)
		if err := c.apiJSON(ctx, http.MethodPost, treeURL, map[string]any{
			"base_tree": tip.Commit.Commit.Tree.SHA,
			"tree":      treeEntries,
		}, &newTree); err != nil {
			return fmt.Errorf("create tree: %w", err)
		}

		var newCommit struct {
			SHA string `json:"sha"`
		}
		newCommitURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/git/commits", c.owner, c.repo)
		// Without an explicit author/committer, GitHub attributes the commit to
		// whoever owns the PAT (a personal account here) instead of this bot identity.
		if err := c.apiJSON(ctx, http.MethodPost, newCommitURL, map[string]any{
			"message":   message,
			"tree":      newTree.SHA,
			"parents":   []string{baseCommitSHA},
			"author":    commitIdentity,
			"committer": commitIdentity,
		}, &newCommit); err != nil {
			return fmt.Errorf("create commit: %w", err)
		}

		err := c.apiJSON(ctx, http.MethodPatch, updateRefURL, map[string]any{
			"sha": newCommit.SHA,
		}, nil)
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("update ref: %w", err)
	}

	return fmt.Errorf("upsertFilesAtomic: exhausted retries: %w", lastErr)
}

// githubError keeps the status code, so callers can tell a conflict from an outage.
type githubError struct {
	status int
	body   string
}

func (e githubError) Error() string { return fmt.Sprintf("status %d: %s", e.status, e.body) }

// githubStatus returns the HTTP status behind an apiJSON error, or 0.
func githubStatus(err error) int {
	var e githubError
	if errors.As(err, &e) {
		return e.status
	}
	return 0
}

// apiJSON does a JSON GitHub API request and decodes the response into out
// (if non-nil). It reads and includes the response body on error, since
// GitHub's error messages (e.g. why a ref update or tree creation failed)
// are only in the body, not the status code.
func (c *githubClient) apiJSON(ctx context.Context, method, url string, body, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return err
	}
	c.setHeaders(req)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return githubError{status: resp.StatusCode, body: string(respBody)}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}
