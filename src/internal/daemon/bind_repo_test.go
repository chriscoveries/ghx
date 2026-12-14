//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brunoborges/ghx/src/internal/authenv"
	execctx "github.com/brunoborges/ghx/src/internal/context"
	"github.com/brunoborges/ghx/src/internal/executor"
	"github.com/brunoborges/ghx/src/internal/protocol"
	"github.com/brunoborges/ghx/src/internal/resource"
)

// clientContext is what cmd/ghx sends: Resolve on this process, then the
// explicit-repo binding. gh is a stub that only answers `auth token`.
func clientContext(t *testing.T, args []string) execctx.ExecContext {
	t.Helper()
	for _, name := range []string{"GH_REPO", "GH_HOST", "GHX_GATE_DIR"} {
		t.Setenv(name, "")
	}
	gh := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(gh, []byte("#!/bin/sh\necho stub-credential\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := execctx.Resolve(gh)
	if ctx.TokenHash == "" || ctx.RepoBound {
		t.Fatalf("resolve = %+v, want an identity and no binding", ctx)
	}
	return resource.BindExplicitRepo(ctx, args)
}

// pr21.json is `gh pr view 21 --json <all of its fields>` for brunoborges/ghx.
func pr21Args(t *testing.T) []string {
	fields := []string{"additions", "assignees", "author", "baseRefName", "body", "changedFiles", "closedAt", "comments", "createdAt", "deletions", "headRefName", "headRefOid", "id", "isDraft", "labels", "mergeCommit", "mergeStateStatus", "mergeable", "mergedAt", "mergedBy", "number", "reviewDecision", "reviewRequests", "reviews", "state", "statusCheckRollup", "title", "updatedAt", "url"}
	if body := string(captured(t, "pr21")); !strings.HasPrefix(body, `{"additions":`) {
		t.Fatal("pr21 capture changed")
	}
	return []string{"pr", "view", "21", "-R", "brunoborges/ghx", "--json", strings.Join(fields, ",")}
}

func TestExplicitRepoReadIsStoredThenHit(t *testing.T) {
	args := pr21Args(t)
	body := captured(t, "pr21")
	h := newTestHandler()
	h.cfg.ResourceViews = false // the exact-key path every pre-install hit used
	calls := 0
	h.execute = func(_ context.Context, _ string, _ []string, _ string, _ authenv.Environment) *executor.Result {
		calls++
		return &executor.Result{Stdout: body}
	}
	req := &protocol.Request{Type: protocol.TypeExec, Args: args, Context: clientContext(t, args)}
	if first := h.Handle(req); first.Cached || first.ExitCode != 0 || h.cache.Size() != 1 {
		t.Fatalf("first read: cached=%v exit=%d size=%d, want one stored miss", first.Cached, first.ExitCode, h.cache.Size())
	}
	second := h.Handle(req)
	if !second.Cached || calls != 1 || string(second.Stdout) != string(body) {
		t.Fatalf("second read: cached=%v upstream calls=%d, want a hit with the captured bytes", second.Cached, calls)
	}
	if snap := h.snapshot().Snapshot; snap.Hits != 1 || snap.Misses != 1 || snap.Passthrough != 0 {
		t.Fatalf("stats hits=%d misses=%d passthrough=%d", snap.Hits, snap.Misses, snap.Passthrough)
	}
}

func TestUnboundReadsStillPassThrough(t *testing.T) {
	// The 14 Dec install's behaviour for every read: origin guess only, no binding.
	args := pr21Args(t)
	h := newTestHandler()
	h.cfg.ResourceViews = false
	h.execute = func(context.Context, string, []string, string, authenv.Environment) *executor.Result {
		return &executor.Result{Stdout: captured(t, "pr21")}
	}
	unbound := clientContext(t, []string{"pr", "view", "21", "--json", "state"})
	req := &protocol.Request{Type: protocol.TypeExec, Args: args, Context: unbound}
	h.Handle(req)
	h.Handle(req)
	if snap := h.snapshot().Snapshot; snap.Passthrough != 2 || h.cache.Size() != 0 {
		t.Fatalf("passthrough=%d size=%d, want 2 and 0", snap.Passthrough, h.cache.Size())
	}
}

func TestExplicitRepoAPIReadLeavesPassthrough(t *testing.T) {
	// repository.json is the REST body of GET repos/brunoborges/ghx. Without a
	// captured --include framing the conditional path falls back to a plain read,
	// so this asserts the routing decision (a miss, not passthrough), not storage.
	args := []string{"api", "repos/brunoborges/ghx"}
	body, err := os.ReadFile("../../../testdata/resource/repository.json")
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler()
	h.execute = func(context.Context, string, []string, string, authenv.Environment) *executor.Result {
		return &executor.Result{Stdout: body}
	}
	got := h.Handle(&protocol.Request{Type: protocol.TypeExec, Args: args, Context: clientContext(t, args)})
	if got.ExitCode != 0 || string(got.Stdout) != string(body) {
		t.Fatalf("exit=%d, want the captured body", got.ExitCode)
	}
	if snap := h.snapshot().Snapshot; snap.Passthrough != 0 || snap.Misses != 1 {
		t.Fatalf("passthrough=%d misses=%d, want a cache miss", snap.Passthrough, snap.Misses)
	}
}
