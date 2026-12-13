package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/brunoborges/ghx/src/internal/authenv"
	"github.com/brunoborges/ghx/src/internal/cache"
	"github.com/brunoborges/ghx/src/internal/executor"
	"github.com/brunoborges/ghx/src/internal/metrics"
	"github.com/brunoborges/ghx/src/internal/protocol"
)

func TestHandlerAggregateMissReasonsWithoutArgumentLogging(t *testing.T) {
	server := newHTTPTestServer(false)
	h := server.handler
	h.cfg.ResourceViews = false // Exercise the normalized exact-key lookup.
	body := captured(t, "pr21")
	h.execute = func(context.Context, string, []string, string, authenv.Environment) *executor.Result {
		return &executor.Result{Stdout: body}
	}
	req := &protocol.Request{Type: protocol.TypeExec, Args: []string{"pr", "view", "21", "--repo", "o/private-repo", "--json", "number"}}
	req.Context.RepoBound = true
	req.Context.TokenHash = "fixture-identity"
	req.Context.Host = "github.com"
	req.Context.Repo = "o/private-repo"
	if first := h.Handle(req); first.Cached || first.ExitCode != 0 || h.cache.Size() != 1 {
		t.Fatal("expected one successful fill")
	}
	if !h.Handle(req).Cached {
		t.Fatal("expected a direct hit")
	}
	key := h.cache.Keys()[0]
	retained := h.cache.Peek(key)
	req.NoCache = true
	if fresh := h.Handle(req); fresh.Cached || fresh.ExitCode != 0 || h.cache.Peek(key) != retained {
		t.Fatal("bypass must leave the retained entry intact")
	}
	req.NoCache = false
	expired := *retained
	expired.CachedAt = time.Now().Add(-time.Minute)
	expired.TTL = time.Second
	h.cache.Set(&expired)
	h.Handle(req) // expired
	mutation := *req
	mutation.Args = []string{"pr", "close", "21", "--repo", "o/private-repo"}
	h.Handle(&mutation) // fake executor only; mutation invalidates the prior read
	h.Handle(req)       // absent, not asserted to be cold
	snap := h.stats.Snapshot(h.cache.Size(), 100)
	want := metrics.MissReasons{Absent: 2, Expired: 1, Bypass: 1}
	if snap.MissReasons != want || snap.Misses != 4 || snap.Hits != 1 || snap.Passthrough != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if h.cache.Usage().RemovalReasons.Invalidated != 1 {
		t.Fatal("mutation invalidation must remain enabled")
	}
	data, err := json.Marshal(h.snapshot())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "private-repo") || strings.Contains(string(data), `"args"`) {
		t.Fatal("aggregate diagnostics must not expose arguments or repository names")
	}
	request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9847/api/stats", nil)
	response := httptest.NewRecorder()
	server.httpHandler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("HTTP status = %d", response.Code)
	}
	for _, body := range [][]byte{response.Body.Bytes(), h.handleStats().Stdout} {
		var counters struct {
			MissReasons    metrics.MissReasons  `json:"miss_reasons"`
			RemovalReasons cache.RemovalReasons `json:"removal_reasons"`
		}
		if err := json.Unmarshal(body, &counters); err != nil {
			t.Fatal(err)
		}
		if counters.MissReasons != want || counters.RemovalReasons.Invalidated != 1 || counters.RemovalReasons.Expired != 1 {
			t.Fatalf("HTTP/IPC counters = %+v", counters)
		}
	}
}
