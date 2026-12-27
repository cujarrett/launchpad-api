package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

func newCleanupEnv(t *testing.T) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	acts := &cleanupActivities{}
	env.RegisterActivityWithOptions(acts.DeleteGuestWorkspace, activity.RegisterOptions{Name: "DeleteGuestWorkspace"})
	env.RegisterActivityWithOptions(acts.SweepGuests, activity.RegisterOptions{Name: "SweepGuests"})
	return env
}

func TestCleanupWaitsForExpiryThenDeletes(t *testing.T) {
	env := newCleanupEnv(t)
	start := env.Now()
	var deletedAt time.Time
	env.OnActivity("DeleteGuestWorkspace", mock.Anything, "guest-happy-otter", mock.Anything).Return(func(context.Context, string, time.Time) error {
		deletedAt = env.Now()
		return nil
	}).Once()

	env.ExecuteWorkflow(SandboxCleanupWorkflow, cleanupInput{Workspace: "guest-happy-otter", ExpiresAt: start.Add(10 * time.Minute)})

	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if got := deletedAt.Sub(start); got < 10*time.Minute {
		t.Errorf("deleted after %s, want no earlier than the 10 minute expiry", got)
	}
}

func TestCleanupDeletesAtOnceWhenAlreadyExpired(t *testing.T) {
	env := newCleanupEnv(t)
	env.OnActivity("DeleteGuestWorkspace", mock.Anything, "guest-old-otter", mock.Anything).Return(nil).Once()

	env.ExecuteWorkflow(SandboxCleanupWorkflow, cleanupInput{Workspace: "guest-old-otter", ExpiresAt: env.Now().Add(-time.Hour)})

	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	env.AssertExpectations(t)
}

func TestCleanupRetriesUntilTheDeleteWorks(t *testing.T) {
	env := newCleanupEnv(t)
	calls := 0
	env.OnActivity("DeleteGuestWorkspace", mock.Anything, "guest-busy-otter", mock.Anything).Return(func(context.Context, string, time.Time) error {
		calls++
		if calls < 3 {
			return errors.New("github is down")
		}
		return nil
	})

	env.ExecuteWorkflow(SandboxCleanupWorkflow, cleanupInput{Workspace: "guest-busy-otter", ExpiresAt: env.Now()})

	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Errorf("delete ran %d times, want 3", calls)
	}
}

func TestSweepWorkflowRunsTheSweep(t *testing.T) {
	env := newCleanupEnv(t)
	env.OnActivity("SweepGuests", mock.Anything).Return(nil).Once()
	env.ExecuteWorkflow(GuestSweepWorkflow)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	env.AssertExpectations(t)
}

func TestCleanupTimeReachesMetrics(t *testing.T) {
	gh := newGithubClient("ok", "", "foo", "bar")
	// A 404 listing means the files are already gone, so the delete succeeds.
	gh.client.Transport = fakeGitHub(http.StatusNotFound)
	a := &app{gh: gh}
	acts := &cleanupActivities{app: a}
	if err := acts.DeleteGuestWorkspace(context.Background(), "guest-happy-otter", time.Now().Add(-5*time.Second)); err != nil {
		t.Fatal(err)
	}
	gh.client.Transport = fakeGitHub(http.StatusInternalServerError)
	if err := acts.DeleteGuestWorkspace(context.Background(), "guest-busy-otter", time.Now()); err == nil {
		t.Fatal("a failed delete reported success")
	}

	rec := httptest.NewRecorder()
	a.handleMetrics(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, want := range []string{"launchpad_guest_cleanup_seconds_sum 5", "launchpad_guest_cleanup_seconds_count 1\n"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics missing %q:\n%s", want, rec.Body.String())
		}
	}
}
