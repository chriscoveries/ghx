package governor

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func fixture(t *testing.T) []byte {
	b, e := os.ReadFile("../../../testdata/pr-description.json")
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func setup(t *testing.T) *Gate {
	g, e := New(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	g.Now = func() time.Time { return time.Unix(10000, 0) }
	return g
}
func req(method, path string) *http.Request {
	r, _ := http.NewRequest(method, "https://api.github.com"+path, nil)
	r.Header.Set("Authorization", "Bearer fixture-owner")
	return r
}
func response(code int, b []byte, h http.Header) *http.Response {
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b))}
}

var caller = Caller{Lane: "codex-A", Cwd: "fixture", Class: "owner"}

func content(t *testing.T, r *http.Response) []byte {
	t.Helper()
	defer r.Body.Close()
	b, e := io.ReadAll(r.Body)
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func TestETag304AndWrites(t *testing.T) {
	g := setup(t)
	b := fixture(t)
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			if r.Header.Get("If-None-Match") != `"fixture"` {
				t.Fatal("missing conditional header")
			}
			return response(304, nil, http.Header{"X-Ratelimit-Remaining": []string{"1000"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
		}
		return response(200, b, http.Header{"Etag": []string{`"fixture"`}}), nil
	})
	for i := 0; i < 2; i++ {
		r := g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller)
		if i == 0 {
			// Contract: revalidation requires an out-of-TTL entry — the shared
			// TTL means same-moment calls are fresh hits, not 304 checks.
			at := g.Now()
			g.Now = func() time.Time { return at.Add(400 * time.Second) }
		}
		if r.StatusCode != 200 || !bytes.Equal(content(t, r), b) {
			t.Fatal("304 failed to restore captured body")
		}
	}
	// Two calls left the box (one 200 and one 304 revalidation). Only the 200
	// costs quota and stamps the caller; the 304 stands in its own series.
	if g.State.Counts["304"] != 1 || len(g.State.Calls["codex-A"]) != 1 ||
		len(g.State.Calls["304:codex-A"]) != 1 {
		t.Fatal(g.State)
	}
	for i := 0; i < 2; i++ {
		r := g.RoundTrip(req("POST", "/repos/o/r/issues/479/comments"), caller)
		if r.StatusCode != 200 {
			t.Fatal(r.StatusCode)
		}
		content(t, r)
	}
	if calls != 4 {
		t.Fatal("write cached")
	}
	// The entry carries an ETag, so the write marks it for recheck instead of
	// deleting it: the file survives, but no answer comes from it without
	// going upstream again (covered in TestWriteMarksRecheckRevalidates).
	files, _ := filepath.Glob(filepath.Join(g.Dir, "rest", "*.json"))
	if len(files) != 1 {
		t.Fatal("write deleted a validator-carrying entry", len(files))
	}
}
func TestFloorStaleAndPersistent403(t *testing.T) {
	g := setup(t)
	b := fixture(t)
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, b, http.Header{"Etag": []string{`"fixture"`}, "X-Ratelimit-Remaining": []string{"499"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller))
	s := g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller)
	if s.Header.Get("X-Ghgate-Stale") != "true" || !bytes.Equal(content(t, s), b) {
		t.Fatal("floor failed to serve stale")
	}
	r := g.RoundTrip(req("GET", "/repos/o/r/pulls/480"), caller)
	message := string(content(t, r))
	if r.StatusCode != 403 || !strings.Contains(message, "03:03:20") {
		t.Fatal("floor refusal lacks reset", message)
	}
	content(t, g.RoundTrip(req("POST", "/repos/o/r/comments"), caller))
	if calls != 2 {
		t.Fatal("floor blocked write or sent read")
	}
	g.State.Rates = map[string]Rate{}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(403, []byte(`{"message":"API rate limit exceeded"}`), http.Header{"X-Ratelimit-Remaining": []string{"0"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	r = g.RoundTrip(req("GET", "/fresh"), caller)
	if r.StatusCode != 403 {
		t.Fatal(r.StatusCode)
	}
	content(t, r)
	before := calls
	restarted, e := New(g.Dir)
	if e != nil {
		t.Fatal(e)
	}
	restarted.Now = g.Now
	restarted.Transport = g.Transport
	for _, method := range []string{"GET", "POST"} {
		r := restarted.RoundTrip(req(method, "/graphql"), caller)
		if r.StatusCode != 403 {
			t.Fatal("block didn't apply across categories")
		}
		content(t, r)
	}
	if calls != before {
		t.Fatal("blocked request retried")
	}
	state, _ := os.ReadFile(filepath.Join(g.Dir, "fleet-status.json"))
	if !bytes.Contains(state, []byte("GITHUB API BLOCKED")) {
		t.Fatal("alarm missing")
	}
}
func TestQueryClassificationAndIdentity(t *testing.T) {
	for _, s := range []string{`{"query":"query Q { viewer { login } }"}`, `{"query":"#comment\n{viewer{login}}"}`} {
		if !ReadQuery([]byte(s)) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{`{"query":"mutation { addComment(input:{}){id} }"}`, `{"query":"{viewer{login}} mutation {x}"}`, `{"query":"query {x} mutation {y}"}`, `{"query":"subscription {x}"}`} {
		if ReadQuery([]byte(s)) {
			t.Fatal("unsafe query", s)
		}
	}
	g := setup(t)
	g.Policy.Classes["automation"] = Class{Identity: "machine"}
	g.Policy.Tokens["machine"] = "GHGATE_TEST_TOKEN"
	t.Setenv("GHGATE_TEST_TOKEN", "fixture-machine")
	b := fixture(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer fixture-machine" {
			t.Fatal("wrong identity")
		}
		return response(200, b, http.Header{}), nil
	})
	for i := 0; i < 2; i++ {
		content(t, g.RoundTrip(req("POST", "/comments"), Caller{Class: "automation", Lane: "CI"}))
	}
}
func TestCallerBudgetAndOutage(t *testing.T) {
	g := setup(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{"Etag": []string{`"a"`}}), nil
	})
	// A single caller is never refused for volume: 200 distinct reads in one
	// hour, all served. Only GitHub's own signals refuse a read.
	for n := 0; n < 100; n++ {
		r := g.RoundTrip(req("GET", "/x?"+strconv.Itoa(n)), caller)
		if r.StatusCode != 200 {
			t.Fatalf("caller refused at %d: %d", n, r.StatusCode)
		}
		content(t, r)
	}
	// Contract: stale requires an out-of-TTL entry — advance the clock past the
	// shared read TTL so the outage path is exercised, not the fresh-hit path.
	at := g.Now()
	g.Now = func() time.Time { return at.Add(400 * time.Second) }
	g.Transport = transport(func(r *http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })
	r := g.RoundTrip(req("GET", "/x?99"), caller)
	if r.Header.Get("X-Ghgate-Stale") != "true" {
		t.Fatal("outage didn't serve stale")
	}
	content(t, r)
}
func BenchmarkLocalMiss(b *testing.B) {
	g, e := New(b.TempDir())
	if e != nil {
		b.Fatal(e)
	}
	g.Policy.Classes["owner"] = Class{Identity: "owner"}
	payload, _ := os.ReadFile("../../../testdata/pr-description.json")
	g.Transport = transport(func(r *http.Request) (*http.Response, error) { return response(200, payload, http.Header{}), nil })
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := g.RoundTrip(req("GET", "/fresh?"+strconv.Itoa(i)), caller)
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
}
func TestRateLimitEndpointCannotClearState(t *testing.T) {
	g := setup(t)
	g.State.Rates["owner/core"] = Rate{Remaining: 500, Reset: 11000}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, []byte(`{}`), http.Header{"X-Ratelimit-Remaining": []string{"5000"}, "X-Ratelimit-Reset": []string{"15000"}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/rate_limit"), caller))
	if g.State.Rates["owner/core"].Remaining != 500 {
		t.Fatal("trusted rate_limit")
	}
}
func TestGraphQLReadArgsRejectsFilesAndMutations(t *testing.T) {
	for _, a := range [][]string{{"api", "graphql", "-f", "query=query Q {viewer{login}}"}, {"api", "graphql", "--method=POST", "-fquery={viewer{login}}"}} {
		if !ReadArgs(a) {
			t.Fatal(a)
		}
	}
	for _, a := range [][]string{{"api", "graphql", "-fquery=mutation {x}"}, {"api", "graphql", "-Fquery=@file"}, {"api", "graphql", "--input=file"}, {"api", "graphql", "-XDELETE", "-fquery={viewer{login}}"}} {
		if ReadArgs(a) {
			t.Fatal("unsafe query", a)
		}
	}
}
func TestWritePurposeMetadataSurvivesFloor(t *testing.T) {
	g := setup(t)
	g.State.Rates["owner/graphql"] = Rate{Remaining: 499, Reset: 11000}
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, fixture(t), http.Header{}), nil
	})
	r := req("POST", "/graphql")
	r.Body = io.NopCloser(strings.NewReader(`{"query":"query {viewer{login}}"}`))
	c := caller
	c.Essential = true
	v := g.RoundTrip(r, c)
	if v.StatusCode != 200 || calls != 1 {
		t.Fatal("metadata needed by a write was blocked")
	}
	content(t, v)
}
func TestNamedGraphQLOperationsAndQuotedMutation(t *testing.T) {
	for _, s := range []string{`{"query":"query { repository(owner:\"mutation\",name:\"r\"){name}}"}`, `{"query":"fragment F on User {login} query Q {viewer{...F}}"}`, `{"query":"query Read {viewer{login}} mutation Write {x}","operationName":"Read"}`} {
		if !ReadQuery([]byte(s)) {
			t.Fatal(s)
		}
	}
	if ReadQuery([]byte(`{"query":"query Read {viewer{login}} mutation Write {x}","operationName":"Write"}`)) {
		t.Fatal("selected mutation cached")
	}
}

func TestRESTCacheBoundAndAmbiguousWriteInvalidation(t *testing.T) {
	g := setup(t)
	g.Policy.Classes["owner"] = Class{Identity: "owner"}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{"Etag": []string{`"bounded"`}}), nil
	})
	for n := 0; n < 130; n++ {
		content(t, g.RoundTrip(req("GET", "/x?"+strconv.Itoa(n)), caller))
	}
	files, _ := filepath.Glob(filepath.Join(g.Dir, "rest", "*.json"))
	if len(files) != 128 {
		t.Fatal("unbounded cache", len(files))
	}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })
	content(t, g.RoundTrip(req("POST", "/write"), caller))
	// The entries carry ETags: the ambiguous write marks every one of them for
	// recheck instead of deleting them. With upstream down the mark bites the
	// other way — no pre-write answer may be served as stale fallback.
	files, _ = filepath.Glob(filepath.Join(g.Dir, "rest", "*.json"))
	if len(files) != 128 {
		t.Fatal("ambiguous write deleted validator-carrying entries", len(files))
	}
	v := g.RoundTrip(req("GET", "/x?99"), caller)
	if v.StatusCode != 503 {
		t.Fatal("pre-write entry served as stale fallback after the write", v.StatusCode)
	}
	content(t, v)
}

func TestRepeatedGraphQLReadAndRemainingZero(t *testing.T) {
	g := setup(t)
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, []byte(`{"data":{"viewer":{"login":"fixture"}}}`), http.Header{}), nil
	})
	for n := 0; n < 4; n++ {
		r := req("POST", "/graphql")
		r.Body = io.NopCloser(strings.NewReader(`{"query":"query {viewer{login}}"}`))
		v := g.RoundTrip(r, caller)
		content(t, v)
		if v.StatusCode != 200 {
			t.Fatalf("repeated read refused: %d", v.StatusCode)
		}
		if n > 0 && v.Header.Get("X-Ghgate-Cache") != "hit" {
			t.Fatalf("repeat %d did not come from the shared cache", n)
		}
	}
	// One upstream read serves every caller inside the shared window; repeats
	// are hits, never refusals.
	if calls != 1 {
		t.Fatal("repeated read went upstream", calls)
	}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, fixture(t), http.Header{"X-Ratelimit-Remaining": []string{"0"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/fresh-zero"), caller))
	before := calls
	v := g.RoundTrip(req("POST", "/write"), caller)
	content(t, v)
	if v.StatusCode != 403 || calls != before {
		t.Fatal("zero budget allowed a write")
	}
}

func TestBoxBudgetAndFreeRateLimit(t *testing.T) {
	g := setup(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) { return response(200, fixture(t), http.Header{}), nil })
	// Two lanes reading two resources is not a shared budget: the box cap is
	// gone, so both reads go through and are only attributed.
	first := g.RoundTrip(req("GET", "/repos/chriscoveries/ghx/pulls/21"), Caller{Lane: "runner-a", Class: "automation"})
	first.Body.Close()
	second := g.RoundTrip(req("GET", "/repos/chriscoveries/ghx/pulls/22"), Caller{Lane: "runner-b", Class: "automation"})
	defer second.Body.Close()
	if first.StatusCode != 200 || second.StatusCode != 200 {
		t.Fatalf("box cap still refuses: %d %d", first.StatusCode, second.StatusCode)
	}
	if got := g.HourCalls(); got["runner-a"] != 1 || got["runner-b"] != 1 {
		t.Fatalf("callers not attributed: %v", got)
	}
	before := g.State.Counts["upstream"]
	free := g.RoundTrip(req("GET", "/rate_limit"), Caller{Lane: "measurement", Class: "automation"})
	free.Body.Close()
	if free.StatusCode != 200 || g.State.Counts["upstream"] != before {
		t.Fatal("free measurement budgeted")
	}
}

func TestStatusReadsShareOneWindowAcrossLanes(t *testing.T) {
	g := setup(t)
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, fixture(t), http.Header{
			"Etag":          []string{`"status"`},
			"Cache-Control": []string{"private, max-age=60"},
		}), nil
	})
	// Lane A reads the checks; GitHub advertises only 60s of freshness.
	content(t, g.RoundTrip(req("GET", "/repos/o/r/commits/main/check-runs"), Caller{Lane: "lane-a", Class: "automation"}))
	at := g.Now()
	g.Now = func() time.Time { return at.Add(90 * time.Second) }
	// Lane B asks 90s later: still inside the shared status window, so it is
	// the same upstream read, not a second one and not a refusal.
	second := g.RoundTrip(req("GET", "/repos/o/r/commits/main/check-runs"), Caller{Lane: "lane-b", Class: "automation"})
	content(t, second)
	if second.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("status read missed the shared window")
	}
	if calls != 1 {
		t.Fatal("status read went upstream twice", calls)
	}
	// A non-status read keeps honouring the shorter upstream max-age.
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/1"), Caller{Lane: "lane-a", Class: "automation"}))
	later := g.Now()
	g.Now = func() time.Time { return later.Add(90 * time.Second) }
	before := calls
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(304, nil, http.Header{"Etag": []string{`"pull"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/1"), Caller{Lane: "lane-b", Class: "automation"}))
	if calls != before+1 {
		t.Fatal("non-status read skipped revalidation", calls)
	}
}

// A repo-scoped write invalidates that repo's reads only. Wiping every repo
// turns every other watching lane's next read into an upstream call, which is
// how a cache ends up at a hit rate near zero while the box is being polite.
func TestWriteInvalidatesOnlyItsRepo(t *testing.T) {
	g := setup(t)
	calls := map[string]int{}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls[r.URL.Path]++
		return response(200, fixture(t), http.Header{"Etag": []string{`"r"`}}), nil
	})
	a := "/repos/o/a/pulls/1"
	b := "/repos/o/b/pulls/1"
	read := func(path string) *http.Response {
		v := g.RoundTrip(req("GET", path), caller)
		content(t, v)
		return v
	}
	read(a)
	read(b)
	// A write in repo a.
	write := g.RoundTrip(req("POST", "/repos/o/a/issues"), caller)
	write.Body.Close()
	// Repo a must go upstream again; repo b must still be served from cache.
	read(a)
	after := read(b)
	if after.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("write in repo a dropped repo b's cached read")
	}
	if calls[a] != 2 || calls[b] != 1 {
		t.Fatalf("calls a=%d b=%d", calls[a], calls[b])
	}
	// A non-repo write cannot be scoped, so it still clears everything.
	write = g.RoundTrip(req("POST", "/notifications"), caller)
	write.Body.Close()
	if got := read(a); got.Header.Get("X-Ghgate-Cache") == "hit" {
		t.Fatal("unscoped write left the cache intact")
	}
}

// A caller that asked for a fresh read must not be handed a stale body on the
// outage path: the staleness marker travels in a header that a JSON-only CLI
// never prints, so the authority decision would silently use an old approval.
func TestRevalidateIsNeverAnsweredFromStale(t *testing.T) {
	g := setup(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{"Etag": []string{`"s"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/1"), caller))
	at := g.Now()
	g.Now = func() time.Time { return at.Add(400 * time.Second) }
	g.Transport = transport(func(r *http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })

	// Shared read: stale is the whole point and stays available.
	shared := g.RoundTrip(req("GET", "/repos/o/r/pulls/1"), caller)
	if shared.Header.Get("X-Ghgate-Stale") != "true" {
		t.Fatal("shared read lost its stale fallback")
	}
	content(t, shared)
	// Explicit revalidation: fail rather than answer with an old body.
	fresh := req("GET", "/repos/o/r/pulls/1")
	freshCaller := caller
	freshCaller.Revalidate = true
	r := g.RoundTrip(fresh, freshCaller)
	if r.StatusCode != 503 || r.Header.Get("X-Ghgate-Stale") != "" {
		t.Fatalf("revalidation served stale: %d %q", r.StatusCode, r.Header.Get("X-Ghgate-Stale"))
	}
	content(t, r)
}

// Same rule on the cooldown path: a 403 that would otherwise be softened into
// a cached 200 for ordinary readers must stay a refusal for a revalidator.
func TestRevalidateIsNeverAnsweredFromStaleDuringCooldown(t *testing.T) {
	g := setup(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{"Etag": []string{`"c"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/2"), caller))
	// GitHub answers a 403 with a reset far in the future: the gate records a
	// block for this identity.
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(403, []byte(`{"message":"rate limit"}`), http.Header{
			"X-Ratelimit-Remaining": []string{"0"},
			"X-Ratelimit-Reset":     []string{strconv.FormatInt(g.Now().Unix()+3600, 10)},
		}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/3"), caller))

	shared := g.RoundTrip(req("GET", "/repos/o/r/pulls/2"), caller)
	if shared.StatusCode != 200 || shared.Header.Get("X-Ghgate-Stale") != "true" {
		t.Fatalf("shared read should still serve stale under cooldown: %d", shared.StatusCode)
	}
	content(t, shared)

	fresh := req("GET", "/repos/o/r/pulls/2")
	freshCaller := caller
	freshCaller.Revalidate = true
	r := g.RoundTrip(fresh, freshCaller)
	if r.StatusCode == 200 {
		t.Fatal("revalidation served a cached 200 under cooldown")
	}
	content(t, r)
}

func TestRefusalAndRevalidationStampPerCaller(t *testing.T) {
	g := setup(t)
	b := fixture(t)
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, b, http.Header{"Etag": []string{`"fixture"`}, "X-Ratelimit-Remaining": []string{"499"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller))
	if r := g.RoundTrip(req("GET", "/repos/o/r/pulls/480"), caller); r.StatusCode != 403 {
		t.Fatal("floor refusal expected", r.StatusCode)
	}
	if got := g.RefusedCalls(); got["codex-A"] != 1 {
		t.Fatal("refusal not stamped per caller", g.State.Calls)
	}
	if got := g.HourCalls(); got["codex-A"] != 1 {
		t.Fatal("refused call must not count as an upstream call", got)
	}
	g.State.Rates = map[string]Rate{}
	at := g.Now()
	g.Now = func() time.Time { return at.Add(400 * time.Second) }
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(304, nil, http.Header{"X-Ratelimit-Remaining": []string{"600"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	if r := g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller); r.StatusCode != 200 {
		t.Fatal(r.StatusCode)
	}
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller))
	if got := g.RevalidatedCalls(); got["codex-A"] != 1 {
		t.Fatal("304 revalidation not stamped per caller", g.State.Calls)
	}
	if got := g.HourCalls(); got["codex-A"] != 1 {
		t.Fatal("a revalidation costs no quota and does not count", got)
	}
}

func TestUnknownPolicyFieldsReported(t *testing.T) {
	dir := t.TempDir()
	raw := `{"Floor":500,"BoxHourly":500,"Classes":{"owner":{"Identity":"owner","Hourly":150,"PerMinute":3}},"Callers":{"lane-a":{"Identity":"owner","Hourly":60,"Typo":1}}}`
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	g, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"BoxHourly": true, "Classes.owner.PerMinute": true, "Callers.lane-a.Typo": true}
	if len(g.PolicyUnknown) != len(want) {
		t.Fatalf("unknown fields %v", g.PolicyUnknown)
	}
	for _, f := range g.PolicyUnknown {
		if !want[f] {
			t.Fatal("unexpected field", f)
		}
	}
	// known fields still decode, including the cap keys
	if g.Policy.Classes["owner"].Hourly != 150 || g.Policy.Callers["lane-a"].Hourly != 60 {
		t.Fatal("known fields lost")
	}
}

func TestUnknownPolicyFieldsCleanWhenExact(t *testing.T) {
	dir := t.TempDir()
	raw := `{"Floor":500,"StatusTTL":120,"Classes":{"owner":{"Identity":"owner","Hourly":150,"Exempt":true}},"Tokens":{},"Callers":{"lane-a":{"Identity":"owner","Hourly":60,"Exempt":false}},"Floors":{"core":500},"EnforceCaps":false}`
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	g, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.PolicyUnknown) != 0 {
		t.Fatal("clean policy flagged", g.PolicyUnknown)
	}
}

func TestCallerCapShadowServesAndCounts(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner", Hourly: 3}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{}), nil
	})
	for i := 0; i < 5; i++ {
		now += 10
		v := g.RoundTrip(req("GET", "/shadow?"+strconv.Itoa(i)), caller)
		if v.StatusCode != 200 {
			t.Fatal("shadow mode refused a call")
		}
		content(t, v)
	}
	// calls 4 and 5 exceeded the cap of 3: two shadow stamps, none refused
	if n := len(g.State.Calls["shadowcap:codex-A"]); n != 2 {
		t.Fatal("shadow stamps", n)
	}
	if len(g.State.Calls["refused:codex-A"]) != 0 {
		t.Fatal("shadow mode refused")
	}
	// the per-hour series recorded every upstream-consuming call
	hour := now - (now % 3600)
	if n := g.State.Hours["codex-A|"+strconv.FormatInt(hour, 10)]; n != 5 {
		t.Fatal("hour series", n)
	}
}

func TestCallerCapEnforcedRefuses(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner", Hourly: 2}
	g.Policy.EnforceCaps = true
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		return response(200, fixture(t), http.Header{}), nil
	})
	refused := 0
	for i := 0; i < 4; i++ {
		now += 10
		v := g.RoundTrip(req("GET", "/enforced?"+strconv.Itoa(i)), caller)
		if v.StatusCode == 403 {
			refused++
		}
		content(t, v)
	}
	if upstream != 2 || refused != 2 {
		t.Fatal("upstream", upstream, "refused", refused)
	}
	if len(g.State.Calls["shadowcap:codex-A"]) != 0 {
		t.Fatal("enforced refusal must not double-count as shadow")
	}
	if len(g.State.Calls["refused:codex-A"]) != 2 {
		t.Fatal("refusals not stamped")
	}
}

func TestCallerCapExemptNeverRefusedButStamped(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner", Hourly: 1, Exempt: true}
	g.Policy.EnforceCaps = true
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{}), nil
	})
	for i := 0; i < 3; i++ {
		now += 10
		v := g.RoundTrip(req("GET", "/exempt?"+strconv.Itoa(i)), caller)
		if v.StatusCode != 200 {
			t.Fatal("exempt caller refused")
		}
		content(t, v)
	}
	// over the cap twice, exempt: stamped both times so enforcement impact is visible
	if n := len(g.State.Calls["shadowcap:codex-A"]); n != 2 {
		t.Fatal("exempt shadow stamps", n)
	}
}

func TestCallerCapHitsStayFree(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner", Hourly: 1}
	g.Policy.EnforceCaps = true
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{"Etag": []string{`"x"`}}), nil
	})
	now += 10
	content(t, g.RoundTrip(req("GET", "/cached"), caller)) // cap consumed: 1/1
	now += 10
	v := g.RoundTrip(req("GET", "/cached"), caller) // fresh hit, free despite the cap
	if v.StatusCode != 200 || v.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("hit not served over cap")
	}
	content(t, v)
	if len(g.State.Calls["shadowcap:codex-A"]) != 0 {
		t.Fatal("a hit must never be cap-counted")
	}
}

func TestHoursRotateAfter72h(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{}), nil
	})
	content(t, g.RoundTrip(req("GET", "/old"), caller))
	firstHour := now - (now % 3600)
	if len(g.State.Hours) == 0 {
		t.Fatal("no hour recorded")
	}
	now += 73 * 3600
	content(t, g.RoundTrip(req("GET", "/new"), caller))
	if _, ok := g.State.Hours["codex-A|"+strconv.FormatInt(firstHour, 10)]; ok {
		t.Fatal("stale hour kept")
	}
	secondHour := now - (now % 3600)
	if g.State.Hours["codex-A|"+strconv.FormatInt(secondHour, 10)] != 1 {
		t.Fatal("current hour missing")
	}
}

func TestLoadPolicyWritesNothing(t *testing.T) {
	dir := t.TempDir()
	raw := `{"Floor":500,"Classes":{"owner":{"Identity":"owner","Hourly":150}}}`
	if err := os.WriteFile(filepath.Join(dir, "policy.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := filepath.Glob(filepath.Join(dir, "*"))
	pol, unknown, err := LoadPolicy(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 || pol.Classes["owner"].Hourly != 150 {
		t.Fatal("load wrong", unknown, pol.Classes["owner"].Hourly)
	}
	after, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(before) != len(after) {
		t.Fatal("LoadPolicy wrote to the directory", before, after)
	}
	// a missing directory is not created either
	missing := filepath.Join(dir, "no-such-place")
	if _, _, err := LoadPolicy(missing); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("LoadPolicy created a directory")
	}
}

func TestCapsSummaryCountsArmed(t *testing.T) {
	p := Policy{
		Classes: map[string]Class{"owner": {Identity: "owner", Hourly: 150}, "machine": {Identity: "machine"}},
		Callers: map[string]Class{"lane-a": {Identity: "owner", Hourly: 60}, "lane-b": {Identity: "owner"}},
	}
	enforce, callers, classes := p.CapsSummary()
	if enforce || callers != 1 || classes != 1 {
		t.Fatal(enforce, callers, classes)
	}
	p.EnforceCaps = true
	enforce, _, _ = p.CapsSummary()
	if !enforce {
		t.Fatal("switch not reported")
	}
}

func TestUnnamedCallerShadowCapAndKey(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner"} // class uncapped
	g.Policy.UnnamedHourly = 2
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{}), nil
	})
	anon := Caller{Lane: "", Cwd: "", Class: "owner", Proc: "gh<bash<python3"}
	for i := 0; i < 3; i++ {
		now += 10
		v := g.RoundTrip(req("GET", "/anon?"+strconv.Itoa(i)), anon)
		if v.StatusCode != 200 {
			t.Fatal("shadow mode refused an unnamed call")
		}
		content(t, v)
	}
	// calls 2 and 3 were at/over the cap of 2 minus the first: one stamp per over-cap call
	if n := len(g.State.Calls["shadowcap:unnamed"]); n != 1 {
		t.Fatal("unnamed shadow stamps", n)
	}
	if len(g.State.Calls["unnamed"]) != 3 {
		t.Fatal("unnamed calls keyed", len(g.State.Calls["unnamed"]))
	}
	// a named caller of the same class stays uncapped
	v := g.RoundTrip(req("GET", "/named"), caller)
	if v.StatusCode != 200 {
		t.Fatal("named caller hit the unnamed cap")
	}
	content(t, v)
	if len(g.State.Calls["shadowcap:codex-A"]) != 0 {
		t.Fatal("named caller stamped")
	}
}

func TestUnnamedCapIsTheLowerOne(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner", Hourly: 100}
	g.Policy.UnnamedHourly = 2
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{}), nil
	})
	anon := Caller{Class: "owner"}
	for i := 0; i < 3; i++ {
		now += 10
		content(t, g.RoundTrip(req("GET", "/low?"+strconv.Itoa(i)), anon))
	}
	if n := len(g.State.Calls["shadowcap:unnamed"]); n != 1 {
		t.Fatal("the lower cap must win", n)
	}
}

func patientSetup(t *testing.T) (*Gate, *int64) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Policy.Classes["owner"] = Class{Identity: "owner"}
	g.Policy.Classes["patient"] = Class{Identity: "owner", MaxAge: 3600}
	return g, &now
}

func TestPatientCallerReadsOlderEntry(t *testing.T) {
	g, nowp := patientSetup(t)
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		return response(200, fixture(t), http.Header{"Etag": []string{`"p"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/shared-object"), caller)) // stored at t0
	*nowp += 400                                                  // past the 300 s default
	v := g.RoundTrip(req("GET", "/shared-object"), Caller{Lane: "reader-a", Class: "patient"})
	if v.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("patient caller should read the 400 s entry")
	}
	content(t, v)
	if upstream != 1 {
		t.Fatal("patient hit went upstream")
	}
	// same entry, impatient caller: still the shared window
	v = g.RoundTrip(req("GET", "/shared-object"), caller)
	if v.Header.Get("X-Ghgate-Cache") == "hit" {
		t.Fatal("impatient caller served the old entry")
	}
	content(t, v)
}

func TestRevalidateBeatsClassPatience(t *testing.T) {
	g, nowp := patientSetup(t)
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		return response(200, fixture(t), http.Header{"Etag": []string{`"p"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/authority-object"), caller))
	*nowp += 100 // inside even the shared window: only revalidation proves the point
	v := g.RoundTrip(req("GET", "/authority-object"), Caller{Lane: "authority", Class: "patient", Revalidate: true})
	if v.Header.Get("X-Ghgate-Cache") == "hit" {
		t.Fatal("a revalidating authority caller became patient")
	}
	content(t, v)
	if upstream != 2 {
		t.Fatal("revalidation did not go upstream", upstream)
	}
}

func TestWriteWipeOwnNextRead(t *testing.T) {
	g, nowp := patientSetup(t)
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		return response(200, fixture(t), http.Header{"Etag": []string{`"p"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/issues/1"), caller)) // stored
	*nowp += 30
	w := req("POST", "/repos/o/r/issues")
	w.Body = io.NopCloser(strings.NewReader(`{"title":"x"}`))
	content(t, g.RoundTrip(w, caller)) // the write wipes the repo's entries
	v := g.RoundTrip(req("GET", "/repos/o/r/issues/1"), caller)
	if v.Header.Get("X-Ghgate-Cache") == "hit" {
		t.Fatal("read after own write came from the pre-write entry")
	}
	content(t, v)
	if upstream != 3 {
		t.Fatal("expected read, write, read upstream", upstream)
	}
}

func TestRefusalServesStoredWithAge(t *testing.T) {
	g, nowp := patientSetup(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), http.Header{"Etag": []string{`"p"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/kept-object"), caller)) // stored
	*nowp += 500                                                // past every shared window
	g.State.Rates["owner/core"] = Rate{Remaining: 100, Reset: *nowp + 3600}
	v := g.RoundTrip(req("GET", "/kept-object"), caller) // floor refuses, stored answers
	if v.StatusCode != 200 || v.Header.Get("X-Ghgate-Stale") != "true" {
		t.Fatal("refusal did not serve the stored answer")
	}
	if v.Header.Get("Age") == "" {
		t.Fatal("no age header on the stored answer")
	}
	content(t, v)
}

func TestChainLogRatedOnceAMinute(t *testing.T) {
	g := setup(t)
	if !g.chainLogDue("chain-a", 10000) {
		t.Fatal("first line for a chain must print")
	}
	if g.chainLogDue("chain-a", 10030) {
		t.Fatal("repeat inside the minute must be silent")
	}
	if !g.chainLogDue("chain-b", 10030) {
		t.Fatal("the rate is per chain")
	}
	if !g.chainLogDue("chain-a", 10061) {
		t.Fatal("the chain prints again after a minute")
	}
}

func TestRevalidationDoesNotCountAgainstCaller(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("If-None-Match") != "" {
			return response(304, nil, http.Header{"Etag": []string{`"p"`}}), nil
		}
		return response(200, fixture(t), http.Header{"Etag": []string{`"p"`}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/watched-object"), caller)) // stored
	now += 400                                                     // past the shared window
	content(t, g.RoundTrip(req("GET", "/watched-object"), caller)) // revalidates, 304
	if len(g.State.Calls["codex-A"]) != 1 {
		t.Fatal("the 304 still counts against the caller", g.State.Calls["codex-A"])
	}
	if len(g.State.Calls["304:codex-A"]) != 1 {
		t.Fatal("the revalidation is missing from its own column")
	}
	hour := int64(10000) - (10000 % 3600)
	if g.State.Hours["codex-A|"+strconv.FormatInt(hour, 10)] != 1 {
		t.Fatal("the hour series still counts the 304")
	}
	if g.State.Hours["304:codex-A|"+strconv.FormatInt(hour, 10)] != 1 {
		t.Fatal("the 304 hour column is missing")
	}
}

// anonHeaders reads the real captured anonymous reply (testdata/anon-core-reply,
// headers only, curl direct without a login) into the rate headers a transport
// fixture returns.
func anonHeaders(t *testing.T) http.Header {
	t.Helper()
	b, err := os.ReadFile("../../../testdata/anon-core-reply.headers.txt")
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	for _, line := range strings.Split(string(b), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(strings.ToLower(key), "x-ratelimit-") {
			continue
		}
		h.Set(key, strings.TrimSpace(strings.TrimRight(value, "\r")))
	}
	if h.Get("X-Ratelimit-Limit") != "60" {
		t.Fatal("fixture lost its anonymous-budget signature")
	}
	return h
}

func anonReq(method, path string) *http.Request {
	r, _ := http.NewRequest(method, "https://api.github.com"+path, nil)
	return r
}

// captureHeaders reads a real captured reply (headers only, curl direct without
// a login — testdata/anon-core-*) into an http.Header, every header included.
func captureHeaders(t *testing.T, name string) http.Header {
	t.Helper()
	b, err := os.ReadFile("../../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	for i, line := range strings.Split(string(b), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			if i == 0 && !strings.HasPrefix(line, "HTTP/") {
				t.Fatal("capture lost its status line")
			}
			continue
		}
		h.Set(key, strings.TrimSpace(strings.TrimRight(value, "\r")))
	}
	return h
}

func TestAnonymousReplyNeverTouchesOwnerBudget(t *testing.T) {
	g := setup(t)
	b := fixture(t)
	// An authorized roundtrip books owner/core with a healthy remaining.
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, b, http.Header{"X-Ratelimit-Remaining": []string{"4000"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller))
	if g.State.Rates["owner/core"].Remaining != 4000 {
		t.Fatal("seed booking missing")
	}
	// An anonymous request — no Authorization header at all — gets the real
	// captured anonymous reply: 60-limit, 58 remaining.
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, b, anonHeaders(t)), nil
	})
	content(t, g.RoundTrip(anonReq("GET", "/repos/o/r/pulls/480"), caller))
	if got := g.State.Rates["owner/core"].Remaining; got != 4000 {
		t.Fatalf("owner/core moved by an anonymous reply: %d", got)
	}
	if got := g.State.Rates["anonymous/core"].Remaining; got != 58 {
		t.Fatalf("anonymous/core not booked: %d", got)
	}
	// The owner read right after it is served: the floor measures owner/core,
	// which the anonymous reply never poisoned.
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, b, http.Header{"X-Ratelimit-Remaining": []string{"3999"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	r := g.RoundTrip(req("GET", "/repos/o/r/pulls/481"), caller)
	if r.StatusCode != 200 {
		t.Fatalf("owner read after anonymous reply refused: %d", r.StatusCode)
	}
	content(t, r)
}

func TestOwnerReplyStillBooks(t *testing.T) {
	g := setup(t)
	b := fixture(t)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, b, http.Header{"X-Ratelimit-Remaining": []string{"2500"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/479"), caller))
	if got := g.State.Rates["owner/core"].Remaining; got != 2500 {
		t.Fatalf("owner reply not booked: %d", got)
	}
	if _, exists := g.State.Rates["anonymous/core"]; exists {
		t.Fatal("an authorized reply wrote the anonymous budget")
	}
	// The second guard, whatever the request looked like: even an authorized
	// request whose reply carries the 60-limit books anonymous/core — a header
	// stripped anywhere in flight cannot poison the owner entry.
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, b, anonHeaders(t)), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/482"), caller))
	if got := g.State.Rates["owner/core"].Remaining; got != 2500 {
		t.Fatalf("owner/core moved by a 60-limit reply: %d", got)
	}
	if got := g.State.Rates["anonymous/core"].Remaining; got != 58 {
		t.Fatalf("60-limit reply not booked anonymous: %d", got)
	}
}

func TestAnonymousFloorIsExhaustionOnly(t *testing.T) {
	g := setup(t)
	b := fixture(t)
	// Anonymous remaining 10 of 60: far under the owner floor of 500, yet the
	// read must pass — only 0 or a block refuses the anonymous budget.
	g.State.Rates["anonymous/core"] = Rate{Remaining: 10, Reset: 11000}
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, b, anonHeaders(t)), nil
	})
	r := g.RoundTrip(anonReq("GET", "/repos/o/r/pulls/479"), caller)
	if r.StatusCode != 200 {
		t.Fatalf("anonymous read at remaining 10 refused: %d", r.StatusCode)
	}
	content(t, r)
	// Exhausted anonymous budget refuses the read.
	g.State.Rates["anonymous/core"] = Rate{Remaining: 0, Reset: 11000}
	r = g.RoundTrip(anonReq("GET", "/repos/o/r/pulls/482"), caller)
	if r.StatusCode != 403 {
		t.Fatalf("exhausted anonymous read not refused: %d", r.StatusCode)
	}
	content(t, r)
}

// A write no longer wipes validator-carrying reads: it marks its time, the
// next read revalidates with the entry's own ETag, and an unchanged answer is
// a free 304. Replies are the real captured anonymous ones (testdata/anon-core-*,
// headers only, curl direct without a login).
func TestWriteMarksRecheckRevalidates(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	body := fixture(t)
	h200 := captureHeaders(t, "anon-core-reply.headers.txt")
	h304 := captureHeaders(t, "anon-core-304.headers.txt")
	etag := h200.Get("Etag")
	if etag == "" {
		t.Fatal("200 capture lost its validator")
	}
	read := "/repos/o/r/pulls/479"

	// The plain read is stored with the real captured validators.
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, body, h200), nil
	})
	content(t, g.RoundTrip(req("GET", read), caller))

	// A write in the same repo marks its time; the entry file survives.
	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/o/r/issues"), caller))
	files, _ := filepath.Glob(filepath.Join(g.Dir, "rest", "*.json"))
	if len(files) != 1 {
		t.Fatal("write deleted a validator-carrying entry", len(files))
	}

	// The next read asks GitHub with the entry's own ETag; the unchanged
	// answer is the real captured 304, costs no quota and restores the body.
	now += 10
	sawConditional := ""
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		sawConditional = r.Header.Get("If-None-Match")
		if r.Method != "GET" {
			return response(200, body, h200), nil
		}
		return response(304, nil, h304), nil
	})
	v := g.RoundTrip(req("GET", read), caller)
	if sawConditional != etag {
		t.Fatalf("recheck read went out without the entry validator: %q", sawConditional)
	}
	if v.StatusCode != 200 || !bytes.Equal(content(t, v), body) {
		t.Fatal("304 after the write failed to restore the stored body")
	}
	if g.State.Counts["304"] != 1 {
		t.Fatal("the 304 was not counted as a free revalidation", g.State.Counts)
	}

	// After the revalidation the entry is current again: the next read is a hit.
	now += 10
	v = g.RoundTrip(req("GET", read), caller)
	if v.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("revalidated entry did not turn fresh again")
	}
	content(t, v)

	// A changed answer after a write replaces the old one.
	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/o/r/issues"), caller))
	now += 10
	changed := []byte(`{"changed":true}`)
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, changed, h200), nil
	})
	v = g.RoundTrip(req("GET", read), caller)
	if !bytes.Equal(content(t, v), changed) {
		t.Fatal("changed answer after write did not replace the old one")
	}
	now += 5
	v = g.RoundTrip(req("GET", read), caller)
	if !bytes.Equal(content(t, v), changed) {
		t.Fatal("stored entry was not replaced by the changed answer")
	}
	content(t, v)

	// Below the floor no answer from before the write is served: the refusal
	// stands alone instead of falling back to the marked entry.
	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/o/r/issues"), caller))
	now += 10
	g.State.Rates["owner/core"] = Rate{Remaining: 100, Reset: now + 3600}
	v = g.RoundTrip(req("GET", read), caller)
	if v.StatusCode != 403 {
		t.Fatalf("floor-refused read after write served the pre-write entry: %d", v.StatusCode)
	}
	content(t, v)
}

// Entries without a validator — every GraphQL read — are covered by the
// write's mark just the same: they are never fresh and never a fallback, so
// the next read goes upstream as a plain read. Nothing is deleted; the store
// limits clear what ages out. And a repo-scoped write leaves the other
// repos' entries fresh.
func TestWriteMarksGraphQLRecheckAndRepoIsolated(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	body := fixture(t)
	h200 := captureHeaders(t, "anon-core-reply.headers.txt")
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, body, h200), nil
	})

	// A cached GraphQL read (its reply carries no validator).
	gr := req("POST", "/graphql")
	gr.Body = io.NopCloser(strings.NewReader(`{"query":"query {viewer{login}}"}`))
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/graphql" {
			return response(200, []byte(`{"data":{"viewer":{"login":"fixture"}}}`), http.Header{}), nil
		}
		return response(200, body, h200), nil
	})
	content(t, g.RoundTrip(gr, caller))
	content(t, g.RoundTrip(req("GET", "/repos/o/a/pulls/1"), caller))
	content(t, g.RoundTrip(req("GET", "/repos/o/b/pulls/1"), caller))
	files, _ := filepath.Glob(filepath.Join(g.Dir, "rest", "*.json"))
	if len(files) != 3 {
		t.Fatal("seed entries missing", len(files))
	}

	// A GraphQL mutation names no repo: nothing is deleted, the GraphQL entry
	// and both REST entries stay on disk as recheck entries.
	now += 10
	mut := req("POST", "/graphql")
	mut.Body = io.NopCloser(strings.NewReader(`{"query":"mutation Write {x}"}`))
	content(t, g.RoundTrip(mut, caller))
	files, _ = filepath.Glob(filepath.Join(g.Dir, "rest", "*.json"))
	if len(files) != 3 {
		t.Fatal("mutation deleted entries", len(files))
	}

	// The next GraphQL read goes upstream — a plain read, since the entry
	// carries no validator for a conditional — and gets the new answer.
	now += 10
	after := []byte(`{"data":{"viewer":{"login":"after-write"}}}`)
	sawGraphQL := false
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/graphql" {
			sawGraphQL = true
			return response(200, after, http.Header{}), nil
		}
		return response(304, nil, captureHeaders(t, "anon-core-304.headers.txt")), nil
	})
	gr2 := req("POST", "/graphql")
	gr2.Body = io.NopCloser(strings.NewReader(`{"query":"query {viewer{login}}"}`))
	v := g.RoundTrip(gr2, caller)
	if !sawGraphQL {
		t.Fatal("GraphQL read after the mutation did not go upstream")
	}
	if !bytes.Equal(content(t, v), after) {
		t.Fatal("GraphQL read after the mutation did not get the new answer")
	}

	// Below the floor the old GraphQL answer is not served either: the
	// refusal stands alone.
	now += 10
	mut2 := req("POST", "/graphql")
	mut2.Body = io.NopCloser(strings.NewReader(`{"query":"mutation Write {x}"}`))
	content(t, g.RoundTrip(mut2, caller))
	now += 10
	g.State.Rates["owner/graphql"] = Rate{Remaining: 100, Reset: now + 3600}
	gr3 := req("POST", "/graphql")
	gr3.Body = io.NopCloser(strings.NewReader(`{"query":"query {viewer{login}}"}`))
	v = g.RoundTrip(gr3, caller)
	if v.StatusCode != 403 {
		t.Fatalf("floor-refused GraphQL read served the pre-write answer: %d", v.StatusCode)
	}
	content(t, v)
	delete(g.State.Rates, "owner/graphql")

	// The mutation's global mark covers both repos — correctly, an unscoped
	// write can have changed anything — so both revalidate once, and their
	// entries are current again afterwards.
	now += 10
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		if r.Method != "GET" {
			return response(200, body, h200), nil
		}
		return response(304, nil, captureHeaders(t, "anon-core-304.headers.txt")), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/a/pulls/1"), caller))
	content(t, g.RoundTrip(req("GET", "/repos/o/b/pulls/1"), caller))
	if upstream != 2 {
		t.Fatal("recheck reads after the mutation did not revalidate", upstream)
	}

	// Now a write in repo a leaves the other repo alone: repo b answers from
	// cache, repo a revalidates.
	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/o/a/issues"), caller))
	now += 10
	before := upstream
	v = g.RoundTrip(req("GET", "/repos/o/b/pulls/1"), caller)
	if v.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("repo b read after a write in repo a was not served fresh")
	}
	content(t, v)
	if upstream != before {
		t.Fatal("repo b read went upstream after a write in repo a", upstream)
	}
	v = g.RoundTrip(req("GET", "/repos/o/a/pulls/1"), caller)
	if upstream != before+1 {
		t.Fatal("repo a read after its repo's write did not revalidate", upstream)
	}
	content(t, v)
}

// A write reads no entry file and deletes none: the mark alone invalidates.
// Garbage in the store — an unreadable file, an unparseable one, an entry
// without a validator — must still be there afterwards, byte for byte.
func TestWriteReadsNoEntryFiles(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	h200 := captureHeaders(t, "anon-core-reply.headers.txt")
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		return response(200, fixture(t), h200), nil
	})
	content(t, g.RoundTrip(req("GET", "/repos/o/r/pulls/1"), caller))

	rest := filepath.Join(g.Dir, "rest")
	garbage := map[string][]byte{
		"unparseable.json": []byte(`{not json`),
		"locked.json":      []byte(`{not json either`),
	}
	for name, data := range garbage {
		p := filepath.Join(rest, name)
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(rest, "locked.json"), 0000); err != nil {
		t.Fatal(err)
	}
	before, _ := filepath.Glob(filepath.Join(rest, "*.json"))
	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/o/r/issues"), caller))
	after, _ := filepath.Glob(filepath.Join(rest, "*.json"))
	if len(after) != len(before) {
		t.Fatalf("the write touched entry files: %d before, %d after", len(before), len(after))
	}
	// locked.json cannot be read back while it is unreadable — restore its
	// mode first; what matters is that the write left it in place, content
	// and all.
	os.Chmod(filepath.Join(rest, "locked.json"), 0600)
	for name, data := range garbage {
		got, err := os.ReadFile(filepath.Join(rest, name))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("garbage file %s changed by the write", name)
		}
	}
}

// GitHub owner and repository names are case-insensitive: a write using
// different casing must mark the same repo scope for revalidation as a
// cached read stored under the original casing.
func TestWriteMarksRecheckCaseInsensitiveRepo(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	body := fixture(t)
	h200 := captureHeaders(t, "anon-core-reply.headers.txt")
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		if r.Method != "GET" {
			return response(200, body, h200), nil
		}
		if r.Header.Get("If-None-Match") != "" {
			return response(304, nil, http.Header{"X-Ratelimit-Remaining": []string{"1000"}, "X-Ratelimit-Reset": []string{"11000"}}), nil
		}
		return response(200, body, h200), nil
	})

	content(t, g.RoundTrip(req("GET", "/repos/Owner/Repo/pulls/1"), caller))
	if upstream != 1 {
		t.Fatalf("expected initial read upstream, got %d", upstream)
	}

	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/owner/repo/issues"), caller))
	if upstream != 2 {
		t.Fatalf("expected write upstream, got %d", upstream)
	}

	now += 10
	v := g.RoundTrip(req("GET", "/repos/Owner/Repo/pulls/1"), caller)
	if v.Header.Get("X-Ghgate-Cache") == "hit" {
		t.Fatal("read after differently-cased write in same repo served stale cache hit")
	}
	content(t, v)
	if upstream != 3 {
		t.Fatalf("expected recheck read to revalidate upstream, got %d", upstream)
	}
}

// Marks saved by a build that kept the casing of the request must still cover
// their entries after a restart: without that, an entry a write had already
// invalidated would be served as fresh again.
func TestSavedMixedCaseMarkStillCoversItsRepo(t *testing.T) {
	g := setup(t)
	h200 := captureHeaders(t, "anon-core-reply.headers.txt")
	upstream := 0
	tr := transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		return response(200, fixture(t), h200), nil
	})
	g.Transport = tr
	content(t, g.RoundTrip(req("GET", "/repos/Owner/Repo/pulls/1"), caller))
	g.State.WriteMarks = map[string]int64{"/repos/Owner/Repo": 10010, "/repos/owner/repo": 9000}
	if err := g.persist(); err != nil {
		t.Fatal(err)
	}

	restarted, err := New(g.Dir)
	if err != nil {
		t.Fatal(err)
	}
	restarted.Now = func() time.Time { return time.Unix(10020, 0) }
	restarted.Transport = tr
	content(t, restarted.RoundTrip(req("GET", "/repos/Owner/Repo/pulls/1"), caller))
	if upstream != 2 {
		t.Fatalf("a saved mark lost its entry over the restart: %d upstream calls, want 2", upstream)
	}
}

// GitHub's CLI reads pull requests and issues over GraphQL. A REST write in a
// repository can change those answers too, so cached GraphQL reads that name
// the repository, or that name none, go upstream again. A read that names
// another repository stays a hit.
func TestRepoWriteRechecksGraphQLReads(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		if r.URL.Path == "/graphql" {
			return response(200, []byte(`{"data":{"viewer":{"login":"fixture"}}}`), http.Header{}), nil
		}
		return response(200, fixture(t), http.Header{}), nil
	})
	read := func(body string) bool {
		r := req("POST", "/graphql")
		r.Body = io.NopCloser(strings.NewReader(body))
		before := upstream
		content(t, g.RoundTrip(r, caller))
		return upstream > before
	}
	const pull = `{"query":"query P($owner:String!,$repo:String!){repository(owner:$owner,name:$repo){pullRequest(number:479){state}}}","variables":{"owner":"%s","repo":"%s"}}`
	const view = `{"query":"query V($owner:String!,$name:String!){repository(owner:$owner,name:$name){id}}","variables":{"owner":"o","name":"a"}}`
	const two = `{"query":"query T($owner:String!,$name:String!){x:repository(owner:$owner,name:$name){id} y:repository(owner:\"o\",name:\"a\"){id}}","variables":{"owner":"o","name":"b"}}`
	const node = `{"query":"query N($id:ID!){node(id:$id){id}}","variables":{"id":"PR_1"}}`
	tests := []struct {
		name, body string
		recheck    bool
	}{
		{"the written repository", fmt.Sprintf(pull, "o", "a"), true},
		{"the written repository in another casing", fmt.Sprintf(pull, "O", "A"), true},
		{"owner and name", view, true},
		{"two repositories", two, true},
		{"no repository", node, true},
		{"another repository", fmt.Sprintf(pull, "o", "b"), false},
	}
	for _, tt := range tests {
		if !read(tt.body) || read(tt.body) {
			t.Fatalf("%s: the read was not stored", tt.name)
		}
	}
	now += 10
	content(t, g.RoundTrip(req("PUT", "/repos/o/a/pulls/479/merge"), caller))
	now += 10
	for _, tt := range tests {
		if got := read(tt.body); got != tt.recheck {
			t.Errorf("%s: went upstream after the write = %v, want %v", tt.name, got, tt.recheck)
		}
	}
	// A recheck stores the new answer: the next read is a hit again.
	for _, tt := range tests {
		if read(tt.body) {
			t.Errorf("%s: not fresh again after the recheck", tt.name)
		}
	}
}

// Page links carry /repositories/ID/ instead of the names, so no write can be
// matched to them. Any repository's write makes them recheck.
func TestRepoWriteRechecksReadsByRepositoryID(t *testing.T) {
	g := setup(t)
	now := int64(10000)
	g.Now = func() time.Time { return time.Unix(now, 0) }
	upstream := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		upstream++
		return response(200, fixture(t), http.Header{}), nil
	})
	const page = "/repositories/1/pulls"
	content(t, g.RoundTrip(req("GET", page), caller))
	now += 10
	content(t, g.RoundTrip(req("POST", "/repos/o/a/pulls"), caller))
	now += 10
	before := upstream
	content(t, g.RoundTrip(req("GET", page), caller))
	if upstream == before {
		t.Fatal("a page read by repository ID was served from before the write")
	}
}

// Host names have no casing. A client that spells the API host differently
// must meet the same gate, not an uncounted tunnel past it.
func TestProxyTerminatesTheAPIHostInAnyCasing(t *testing.T) {
	g := setup(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"api.github.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{"ca.pem": {Type: "CERTIFICATE", Bytes: der}, "ca-key.pem": {Type: "EC PRIVATE KEY", Bytes: private}} {
		if err := os.WriteFile(filepath.Join(g.Dir, name), pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		return response(200, fixture(t), http.Header{}), nil
	})
	ln, err := g.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	proxy, err := url.Parse(ProxyURL(ln.Addr().String(), caller, g.Dir))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "api.github.com"}}}
	r, err := client.Get("https://API.GitHub.com/repos/o/r/pulls/479")
	if err != nil {
		t.Fatalf("the request went past the gate: %v", err)
	}
	if !bytes.Equal(content(t, r), fixture(t)) || calls != 1 {
		t.Fatal("the gate did not answer", calls)
	}
}
