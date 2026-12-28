package governor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Class struct {
	Identity string
	// Hourly caps one caller's upstream-consuming calls per hour; 0 means
	// uncapped. Cache hits never count against it: a caller over its cap can
	// still read anything the shared cache holds.
	Hourly int
	// Exempt callers are never refused by the cap (recovery and merge
	// authority). They are still shadow-counted.
	Exempt bool
	// MaxAge is how many seconds old a stored answer may be for this caller:
	// patience belongs to the reader, never to the entry, so one patient
	// caller takes an answer up to its limit while every other caller still
	// gets the shared window on the same entry. 0 means the shared TTLs.
	// Explicit no-cache and revalidation always win over it, so authority
	// flows — they revalidate — cannot become patient even by class default.
	MaxAge int64
}
type Policy struct {
	// Floor is the last line for reads: stop when GitHub reports fewer than
	// this many calls remaining on the identity. Classes/Callers choose the
	// credential, attribute the call and carry the per-caller hourly cap.
	Floor     int
	StatusTTL int64
	Classes   map[string]Class
	Tokens    map[string]string
	Callers   map[string]Class
	Floors    map[string]int
	// EnforceCaps gives the caps teeth. While false the gate only counts
	// what a cap would have refused, under "shadowcap:" per caller.
	EnforceCaps bool
	// UnnamedHourly is the cap for a call carrying no identity at all: no
	// lane, no working directory. It is meant to be low — its real purpose
	// is detection. Whatever automation forgot its name hits the low cap
	// quickly, and the log line then names its parent process chain.
	UnnamedHourly int
	// CacheEntries is the count cap on stored reads; 0 means 128. Patient
	// readers are pointless when entries do not survive their patience: a
	// fleet polling hundreds of distinct objects evicts a 128-entry cache
	// in about a minute. The size cap bounds what raising this costs.
	CacheEntries int
}
type Rate struct {
	Remaining      int
	Reset, Blocked int64
	Failures       int64
}
type State struct {
	Rates map[string]Rate
	Calls map[string][]int64
	// Hours is the per-caller per-hour series of upstream-consuming calls,
	// keyed "caller|<hour epoch>", rotated after 72 hours. It exists so caps
	// can be sized from measurement instead of guesses.
	Hours     map[string]int64
	Counts    map[string]int64
	NextWrite int64
	// WriteMarks is the write-invalidation clock: key "" is the global mark
	// of a write that names no repo, key "/repos/owner/name" (lower case, see
	// repoScope) the mark of a repo-scoped write. An entry stored at or before
	// its mark is kept for its validator but is never served without going
	// upstream again. Key anyRepo is the latest mark of any repository.
	WriteMarks map[string]int64
}
type Entry struct {
	At     int64
	Header http.Header
	Body   []byte
	// URL is the path the entry was stored for (no query). Entries written
	// before this field existed have it empty and are purged on any write,
	// which is the conservative reading of an unknown scope.
	URL string `json:"url,omitempty"`
}
type Caller struct {
	Lane, Cwd, Class string
	Essential        bool
	Revalidate       bool
	// Proc is the parent process chain a client captured when no identity
	// variable was set at all. It is attribution evidence, never a name to
	// cap on: an unnamed caller is capped as unnamed, and Proc tells the
	// operator which program that was.
	Proc string
}
type Gate struct {
	Dir    string
	Policy Policy
	// PolicyUnknown lists policy.json fields the gate does not know, reported
	// loudly at startup: unknown fields are silently inert, and an operator
	// who wrote one believes in a protection that does not exist.
	PolicyUnknown []string
	State         State
	Transport     http.RoundTripper
	Now           func() time.Time
	mu            sync.Mutex
	Invalidate    func()
	// chainLogged stamps when an unnamed caller's parent chain was last
	// logged: a process may put anything into its name, and a storm of
	// over-cap unnamed calls must not fill the log — one line a minute
	// per chain still names the program within a minute.
	chainLogged map[string]int64
}

// UnknownPolicyFields reports the keys in raw that the Policy struct does not
// know, as dotted paths. The comparison is a round trip: the decoded struct
// is marshalled again and any original key missing from the re-marshall never
// reached a field. Unknown keys are inert configuration — the operator who
// wrote them believes in a protection the gate does not have.
func UnknownPolicyFields(raw []byte, pol Policy) []string {
	re, err := json.Marshal(pol)
	if err != nil {
		return nil
	}
	var original, roundtrip any
	if json.Unmarshal(raw, &original) != nil || json.Unmarshal(re, &roundtrip) != nil {
		return nil
	}
	out := []string{}
	diffKeys(original, roundtrip, "", &out)
	return out
}

func diffKeys(x, y any, path string, out *[]string) {
	xm, ok := x.(map[string]any)
	if !ok {
		return
	}
	ym, _ := y.(map[string]any)
	for k, v := range xm {
		p := k
		if path != "" {
			p = path + "." + k
		}
		yv, exists := ym[k]
		if !exists {
			*out = append(*out, p)
			continue
		}
		diffKeys(v, yv, p, out)
	}
}

// LoadPolicy reads the policy file of dir over the defaults and reports the
// fields the gate does not know. It is the check command's whole input: it
// only reads, so running it against a live state directory changes nothing.
func LoadPolicy(dir string) (Policy, []string, error) {
	pol := Policy{Floor: 500, StatusTTL: 120, Classes: map[string]Class{"owner": {Identity: "owner"}, "automation": {Identity: "owner"}}, Tokens: map[string]string{}}
	b, err := os.ReadFile(filepath.Join(dir, "policy.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return pol, nil, nil
		}
		return pol, nil, err
	}
	if err := json.Unmarshal(b, &pol); err != nil {
		return pol, nil, err
	}
	return pol, UnknownPolicyFields(b, pol), nil
}

// chainLogDue rates the unnamed-caller log line to once a minute per chain.
func (g *Gate) chainLogDue(chain string, now int64) bool {
	if now-g.chainLogged[chain] < 60 {
		return false
	}
	g.chainLogged[chain] = now
	return true
}

// CapsSummary reports the enforcement switch and how many caller overrides
// and classes carry an hourly cap, for the startup line: what is armed must
// never be something an operator has to guess.
func (p Policy) CapsSummary() (enforce bool, callers, classes int) {
	for _, c := range p.Callers {
		if c.Hourly > 0 {
			callers++
		}
	}
	for _, c := range p.Classes {
		if c.Hourly > 0 {
			classes++
		}
	}
	return p.EnforceCaps, callers, classes
}

func New(dir string) (*Gate, error) {
	g := &Gate{Dir: dir, State: State{Rates: map[string]Rate{}, Calls: map[string][]int64{}, Counts: map[string]int64{}}, Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: 30 * time.Second}, Now: time.Now, chainLogged: map[string]int64{}}
	if err := os.MkdirAll(filepath.Join(dir, "rest"), 0700); err != nil {
		return nil, err
	}
	pol, unknown, err := LoadPolicy(dir)
	if err != nil {
		return nil, err
	}
	g.Policy = pol
	g.PolicyUnknown = unknown
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		if err = json.Unmarshal(b, &g.State); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if g.State.Hours == nil {
		g.State.Hours = map[string]int64{}
	}
	if g.State.WriteMarks == nil {
		g.State.WriteMarks = map[string]int64{}
	}
	// Earlier builds saved marks in the casing of the request.
	for scope, at := range g.State.WriteMarks {
		if folded := repoScope(scope); folded != "" && folded != scope {
			delete(g.State.WriteMarks, scope)
			g.markWrite(folded, at)
		}
	}
	if g.Policy.Floor < 500 {
		return nil, fmt.Errorf("floor must be >= 500")
	}
	if g.Policy.StatusTTL <= 0 {
		g.Policy.StatusTTL = 120
	}
	return g, nil
}
func save(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p := path + ".tmp"
	if err = os.WriteFile(p, b, 0600); err != nil {
		return err
	}
	return os.Rename(p, path)
}
func (g *Gate) persist() error {
	if err := save(filepath.Join(g.Dir, "state.json"), g.State); err != nil {
		return err
	}
	findings := []string{}
	for id, r := range g.State.Rates {
		if r.Blocked > g.Now().Unix() {
			findings = append(findings, fmt.Sprintf("GITHUB API BLOCKED: %s until %s", id, time.Unix(r.Blocked, 0).UTC().Format(time.RFC3339)))
		} else if r.Reset > g.Now().Unix() && r.Remaining < g.floor(strings.SplitN(id, "/", 2)[1]) {
			findings = append(findings, fmt.Sprintf("GITHUB API LOW: %s until %s", id, time.Unix(r.Reset, 0).UTC().Format(time.RFC3339)))
		}
	}
	return save(filepath.Join(g.Dir, "fleet-status.json"), map[string]any{"at": g.Now().UTC(), "findings": findings, "counts": g.State.Counts})
}

// bodyReadDeadline bounds the mutex-held upstream body read (D4).
const bodyReadDeadline = 30 * time.Second

// readAllDeadline bounds a body read while the gate mutex is held: on expiry
// the body is closed so a hung upstream cannot serialize the governor (D4).
func readAllDeadline(body io.ReadCloser, limit int64, timeout time.Duration) ([]byte, error) {
	type result struct {
		b   []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(body, limit+1))
		done <- result{b, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.b, r.err
	case <-timer.C:
		body.Close()
		return nil, fmt.Errorf("upstream body read exceeded %s deadline", timeout)
	}
}

func failure(code int, msg string) *http.Response {
	b, _ := json.Marshal(map[string]string{"message": "ghgate: " + msg})
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b))}
}

// HitRate is the share of reads answered from the shared cache without an
// upstream call. Every upstream attempt counts, including 304 revalidations,
// because both spend GitHub calls.
func (g *Gate) HitRate() float64 {
	hit, upstream := g.State.Counts["hit"], g.State.Counts["upstream"]
	if total := hit + upstream; total > 0 {
		return float64(hit) / float64(total)
	}
	return 0
}

// HourCalls reports the last hour's calls per caller: what cost quota. A
// revalidation that comes back 304 costs none and is uncounted — the 304:
// series beside it carries those. The same window the hourly cap is measured
// on; shadowcap: stamps are excluded so the report reads as what the box
// spent, not what a cap would have refused.
// prefixCalls is the same last-hour window for one stamped outcome per
// caller: "hit:" reads answered from the shared cache, "304:" conditional
// revalidations and "refused:" policy refusals. HourCalls is what the box
// spent; the prefixed maps are why it spent or saved it.
func (g *Gate) prefixCalls(prefix string) map[string]int64 {
	out := map[string]int64{}
	after := g.Now().Unix() - 3600
	for key, calls := range g.State.Calls {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		var count int64
		for _, at := range calls {
			if at > after {
				count++
			}
		}
		if count > 0 {
			out[strings.TrimPrefix(key, prefix)] = count
		}
	}
	return out
}

func (g *Gate) HitCalls() map[string]int64         { return g.prefixCalls("hit:") }
func (g *Gate) RefusedCalls() map[string]int64     { return g.prefixCalls("refused:") }
func (g *Gate) RevalidatedCalls() map[string]int64 { return g.prefixCalls("304:") }

func (g *Gate) HourCalls() map[string]int64 {
	out := map[string]int64{}
	after := g.Now().Unix() - 3600
	for key, calls := range g.State.Calls {
		if key == "box" || strings.HasPrefix(key, "read:") || strings.HasPrefix(key, "hit:") ||
			strings.HasPrefix(key, "refused:") || strings.HasPrefix(key, "304:") || strings.HasPrefix(key, "chain:") ||
			strings.HasPrefix(key, "shadowcap:") {
			continue
		}
		var count int64
		for _, at := range calls {
			if at > after {
				count++
			}
		}
		if count > 0 {
			out[key] = count
		}
	}
	return out
}

func operation(b []byte) ast.Operation {
	var q struct {
		Query         string
		OperationName string
	}
	if json.Unmarshal(b, &q) != nil {
		return ""
	}
	doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: q.Query}, 10000)
	if err != nil {
		return ""
	}
	if q.OperationName == "" && len(doc.Operations) != 1 {
		return ""
	}
	if op := doc.Operations.ForName(q.OperationName); op != nil {
		return op.Operation
	}
	return ""
}
func ReadQuery(b []byte) bool { return operation(b) == ast.Query }
func (g *Gate) RoundTrip(r *http.Request, c Caller) (result *http.Response) {
	// One queue is deliberate: primary/secondary budgets are shared; no retries/polling.
	g.mu.Lock()
	defer g.mu.Unlock()
	defer func() {
		if g.persist() != nil {
			if result != nil {
				result.Body.Close()
			}
			result = failure(503, "state save failed")
		}
	}()
	now := g.Now().Unix()
	cls, ok := g.Policy.Classes[c.Class]
	if override, exists := g.Policy.Callers[c.Lane]; exists {
		cls = override
		ok = true
	}
	if !ok {
		return failure(403, "unknown caller class")
	}
	if cls.Identity == "" {
		return failure(403, "caller identity not configured")
	}
	r = r.Clone(r.Context())
	r.RequestURI = ""
	r.Header = r.Header.Clone()
	if c.Revalidate {
		r.Header.Set("Cache-Control", "no-cache")
	}
	if name := g.Policy.Tokens[cls.Identity]; name != "" {
		token := os.Getenv(name)
		if token == "" {
			return failure(403, "configured identity unavailable")
		}
		r.Header.Set("Authorization", "Bearer "+token)
	} else if cls.Identity != "owner" {
		return failure(403, "configured identity unavailable")
	}
	// The budget belongs to the login the request carries, not to the caller's
	// name: without an Authorization header GitHub answers on the anonymous
	// 60-per-hour budget, and booking that reply under the identity would close
	// its floor on a number that was never its own. An anonymous request reads
	// and writes only anonymous/<category> entries.
	budgetNS := cls.Identity
	if r.Header.Get("Authorization") == "" {
		budgetNS = "anonymous"
	}
	body := []byte{}
	if r.Body != nil && r.URL.Path == "/graphql" {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, 2*1024*1024+1))
		if err != nil || len(body) > 2*1024*1024 {
			return failure(413, "request body too large")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}

	kind := operation(body)
	read := r.Method == "GET" || r.Method == "HEAD" || (r.URL.Path == "/graphql" && kind == ast.Query)
	nonessential := read || (r.URL.Path == "/graphql" && kind != ast.Mutation)
	category := "core"
	if r.URL.Path == "/graphql" {
		category = "graphql"
	}
	if r.URL.Path == "/search/code" {
		category = "code_search"
	} else if strings.HasPrefix(r.URL.Path, "/search/") {
		category = "search"
	}
	id := budgetNS + "/" + category
	rate := g.State.Rates[id]
	key := readKey(r, body)
	path := filepath.Join(g.Dir, "rest", key+".json")
	var e Entry
	cacheable := (r.Method == "GET" || (r.URL.Path == "/graphql" && kind == ast.Query)) && r.Header.Get("Range") == "" && !directive(r.Header, "no-store")
	if cacheable {
		if b, err := os.ReadFile(path); err == nil {
			json.Unmarshal(b, &e)
		}
	}
	// A write marks its time instead of wiping entries that carry a validator.
	// An entry stored at or before its mark is a recheck entry: never fresh,
	// never a stale fallback, but its ETag or Last-Modified still goes out, so
	// the revalidation is live and a 304 costs nothing.
	recheck := false
	if e.At > 0 {
		mark := g.State.WriteMarks[""]
		if scope := readScope(e.URL, body); scope != "" && g.State.WriteMarks[scope] > mark {
			mark = g.State.WriteMarks[scope]
		}
		// An entry without a URL cannot be scoped to anything, so no write
		// mark can ever be known to cover it — the conservative reading is
		// that every write does, and it revalidates every time.
		recheck = e.URL == "" || (mark > 0 && e.At <= mark)
	}
	stale := func(reason string) *http.Response {
		// An explicit revalidation is a promise that the answer is current. A
		// stale body carries its marker in a response header a CLI does not
		// print (gh snapshot prints JSON only), so serving stale here would hand
		// an authority caller an old approval it cannot detect. Fail instead.
		if c.Revalidate {
			return nil
		}
		if recheck {
			return nil
		}
		limit := int64(3600)
		if cls.MaxAge > limit {
			limit = cls.MaxAge
		}
		if e.At > 0 && now-e.At <= limit {
			g.State.Counts["stale"]++
			h := e.Header.Clone()
			h.Set("X-Ghgate-Stale", "true")
			h.Set("Age", strconv.FormatInt(now-e.At, 10))
			h.Set("Warning", `110 ghgate "`+reason+`"`)
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(bytes.NewReader(e.Body)), ContentLength: int64(len(e.Body))}
		}
		return nil
	}
	floor := g.floor(category)
	// The floor of a few hundred protects a budget of thousands. The
	// anonymous budget is 60, so measured against it every read would be
	// refused: for the anonymous namespace only exhaustion or a block refuses.
	if budgetNS == "anonymous" {
		floor = 1
	}
	reason := ""
	// /rate_limit is free measurement: never budgeted, refused or upstream-counted.
	freeMeasurement := r.URL.Path == "/rate_limit"
	for k, v := range g.State.Rates {
		if strings.HasPrefix(k, budgetNS+"/") && v.Blocked > now && v.Blocked > rate.Blocked {
			rate.Blocked = v.Blocked
		}
	}
	essential := c.Essential
	if rate.Blocked > now {
		reason = "blocked until " + time.Unix(rate.Blocked, 0).UTC().Format(time.RFC3339)
	} else if nonessential && !essential && rate.Reset > now && rate.Remaining < floor {
		reason = "budget floor until " + time.Unix(rate.Reset, 0).UTC().Format(time.RFC3339)
	}
	// The gate is the one serialized cache for the whole box. An ordinary
	// fresh hit consumes no caller/upstream budget. Explicit no-cache reads
	// always revalidate and cannot use this path for authority decisions.
	caller := c.Lane
	if caller == "" {
		caller = c.Cwd
	}
	unnamed := caller == ""
	if unnamed {
		caller = "unnamed"
	}
	ttl := g.readTTL(r)
	patient := cls.MaxAge > 0
	if patient {
		ttl = cls.MaxAge
	}
	if reason == "" && cacheable && !recheck && freshEntry(r, e, now, ttl, patient) {
		g.State.Counts["hit"]++
		// A hit costs the box nothing, but it is still this caller being served:
		// without this stamp the report cannot tell a lane that reads once from
		// a lane that reads a hundred times and is answered by the cache.
		g.State.Calls["hit:"+caller] = append(g.keep("hit:"+caller, now-3600), now)
		_ = os.Chtimes(path, g.Now(), g.Now())
		h := e.Header.Clone()
		h.Set("Age", strconv.FormatInt(now-e.At, 10))
		h.Set("X-Ghgate-Cache", "hit")
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(bytes.NewReader(e.Body)), ContentLength: int64(len(e.Body))}
	}
	kept := g.keep(caller, now-3600)

	// The cap restrains one caller before the shared budget is endangered;
	// the floor stays the last line when the caps together exceed it. Only
	// upstream-consuming calls count: the cache hit above already returned.
	// A call the floor or a block refuses anyway is not cap-counted — it
	// would not have consumed budget either way. In shadow mode the over-cap
	// call is served and stamped, so caps can be sized from measurement
	// before they have teeth; exempt callers are stamped but never refused.
	hourly := cls.Hourly
	if unnamed && g.Policy.UnnamedHourly > 0 && (hourly == 0 || g.Policy.UnnamedHourly < hourly) {
		hourly = g.Policy.UnnamedHourly
	}
	if hourly > 0 && len(kept) >= hourly && !freeMeasurement && reason == "" {
		if g.Policy.EnforceCaps && !cls.Exempt {
			reason = fmt.Sprintf("caller hourly cap %d/h", hourly)
		} else {
			g.State.Calls["shadowcap:"+caller] = append(g.keep("shadowcap:"+caller, now-3600), now)
			if unnamed && g.chainLogDue(c.Proc, now) {
				// The cap is low on purpose: the next unnamed mass is found in
				// a minute, and this line says which program it is. Quoted,
				// because a process may put anything into its own name.
				fmt.Fprintf(os.Stderr, "ghgate: unnamed caller over the shadow cap, parent chain: %q\n", c.Proc)
			}
		}
	}

	if reason != "" && !freeMeasurement {
		g.State.Counts["refused"]++
		g.State.Calls["refused:"+caller] = append(g.keep("refused:"+caller, now-3600), now)
		if v := stale(reason); read && v != nil {
			return v
		}
		return failure(403, reason)
	}
	if !read {
		// A write invalidates what it can have changed. A repo-scoped write
		// marks only that repo's reads and those that may include it (readScope): check-runs and run lists for other
		// repos are untouched by it, and wiping them turns every watching lane
		// into a revalidation. Anything else (GraphQL mutations, /user,
		// /orgs, /notifications) can affect reads we cannot name, so its mark
		// is the global one.
		scope := repoScope(r.URL.Path)
		mark := func(at int64) {
			g.markWrite(scope, at)
			if scope != "" {
				g.markWrite(anyRepo, at)
			}
		}
		mark(now)
		defer func() { mark(g.Now().Unix()) }()
		if wait := time.Duration(g.State.NextWrite - g.Now().UnixNano()); wait > 0 {
			time.Sleep(wait)
		}
		g.State.NextWrite = g.Now().Add(2 * time.Second).UnixNano()
		if g.Invalidate != nil {
			g.Invalidate()
			defer g.Invalidate()
		}
	}
	if r.Method == "GET" && cacheable && e.Header.Get("ETag") != "" {
		r.Header.Set("If-None-Match", e.Header.Get("ETag"))
	} else if r.Method == "GET" && cacheable && e.Header.Get("Last-Modified") != "" {
		r.Header.Set("If-Modified-Since", e.Header.Get("Last-Modified"))
	}
	if !freeMeasurement {
		g.State.Calls[caller] = append(kept, now)
		hour := now - (now % 3600)
		g.State.Hours[caller+"|"+strconv.FormatInt(hour, 10)]++
	}
	cutoffHour := now - (now % 3600) - 72*3600
	for k := range g.State.Hours {
		if i := strings.LastIndexByte(k, '|'); i >= 0 {
			if h, err := strconv.ParseInt(k[i+1:], 10, 64); err == nil && h < cutoffHour {
				delete(g.State.Hours, k)
			}
		}
	}
	for k, v := range g.State.Calls {
		if strings.HasPrefix(k, "read:") && len(v) > 0 && v[len(v)-1] <= now-60 {
			delete(g.State.Calls, k)
		}
	}
	if !freeMeasurement {
		g.State.Counts["upstream"]++
	}
	if c.Lane == "" {
		g.State.Counts["unattributed"]++
	}
	if err := g.persist(); err != nil {
		return failure(503, "state save failed")
	}
	resp, err := g.Transport.RoundTrip(r)
	if err != nil {
		g.State.Counts["outage"]++
		if v := stale("upstream unavailable"); read && v != nil {
			return v
		}
		return failure(503, "upstream unavailable")
	}
	freshUpstream := true
	// /rate_limit can disagree with real request headers; it never clears a block/floor.
	// D3: rate introspection is exempt from the cooldown block itself.
	if r.URL.Path != "/rate_limit" {
		observed := resp.Header.Get("X-RateLimit-Resource")
		if observed != "" {
			id = budgetNS + "/" + observed
			rate = g.State.Rates[id]
		}
		// Second guard, independent of the request shape: a core reply on the
		// 60-per-hour limit describes the anonymous budget — no logged-in core
		// budget is sized 60 — so it is never written to an identity's entry.
		if (observed == "" && category == "core") || observed == "core" {
			if resp.Header.Get("X-RateLimit-Limit") == "60" && id != "anonymous/core" {
				id = "anonymous/core"
				rate = g.State.Rates[id]
			}
		}
		if remaining, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); err == nil {
			rate.Remaining = remaining
		}
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			rate.Reset = reset
		}
	}
	// GraphQL can surface rate errors inside HTTP 200. Preserve the original
	// bytes, but apply the same persistent cooldown and never cache partial data.
	limitedQuery := false
	if r.URL.Path == "/graphql" && resp.StatusCode == 200 {
		b, err := readAllDeadline(resp.Body, 8*1024*1024, bodyReadDeadline)
		if err != nil {
			resp.Body.Close()
			return failure(503, "upstream body unavailable")
		}
		if len(b) <= 8*1024*1024 {
			resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(b))
			resp.ContentLength = int64(len(b))
			limitedQuery = rateLimitedQueryBody(b)
		} else {
			resp.Body = &joinedBody{Reader: io.MultiReader(bytes.NewReader(b), resp.Body), Closer: resp.Body}
		}
	}
	// D2 (seat ruling): cool down on rate-limit signals only — a permission
	// denial is not a rate signal. Rate-limit 403s carry Retry-After or a
	// depleted Remaining counter; plain denials carry neither.
	rateLimited := resp.StatusCode == 429 || limitedQuery ||
		(resp.StatusCode == 403 &&
			(resp.Header.Get("Retry-After") != "" ||
				resp.Header.Get("X-RateLimit-Remaining") == "0"))
	if rateLimited {
		if rate.Failures < 32 {
			rate.Failures++
		}
		rate.Blocked = blockedUntil(resp.Header, now, rate.Failures)
		g.State.Counts["backoff"]++
	} else if r.URL.Path != "/rate_limit" && resp.StatusCode >= 200 && resp.StatusCode < 400 {
		rate.Failures = 0
		rate.Blocked = 0
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			rate.Blocked = blockedUntil(resp.Header, now, 1)
		}
	}
	g.State.Rates[id] = rate

	if resp.StatusCode == 304 && e.At <= 0 && r.Header.Get("If-None-Match") == "" && r.Header.Get("If-Modified-Since") == "" {
		resp.Body.Close()
		return failure(503, "304 without a cached representation")
	}
	if resp.StatusCode == 304 && e.At > 0 {
		resp.Body.Close()
		e.At = now
		for name, values := range resp.Header {
			// 304 carries no representation: framing headers describe the empty
			// response, not the cached body (review: Content-Length: 0 poisoned
			// the stored entry).
			if name == "Content-Length" || name == "Transfer-Encoding" || name == "Content-Encoding" || name == "Content-Range" {
				continue
			}
			e.Header[name] = values
		}
		if err := save(path, e); err != nil {
			return failure(503, "cache save failed")
		}
		g.State.Counts["304"]++
		g.State.Calls["304:"+caller] = append(g.keep("304:"+caller, now-3600), now)
		g.State.Hours["304:"+caller+"|"+strconv.FormatInt(now-(now%3600), 10)]++
		// A revalidation leaves the box but costs no quota, and it does not
		// count against the caller: the cap measures the rest, the 304: series
		// is the table's own column for them. The stamp added before the
		// upstream call is the last one of the series — RoundTrip is
		// serialized — so it is the one removed here.
		if !freeMeasurement {
			if series := g.State.Calls[caller]; len(series) > 0 && series[len(series)-1] == now {
				g.State.Calls[caller] = series[:len(series)-1]
			}
			hourKey := caller + "|" + strconv.FormatInt(now-(now%3600), 10)
			if g.State.Hours[hourKey] > 0 {
				g.State.Hours[hourKey]--
			}
		}
		resp = &http.Response{StatusCode: 200, Header: e.Header.Clone(), Body: io.NopCloser(bytes.NewReader(e.Body)), ContentLength: int64(len(e.Body))}
	}
	// D1: the block gates FUTURE requests; the fresh response just received is
	// returned before cooling — never swap a real upstream answer for stale/403.
	if rate.Blocked > now && read && r.URL.Path != "/rate_limit" && !freshUpstream && resp.StatusCode != 403 && resp.StatusCode != 429 {
		resp.Body.Close()
		if v := stale("blocked"); v != nil {
			resp = v
		} else {
			resp = failure(403, "blocked until "+time.Unix(rate.Blocked, 0).UTC().Format(time.RFC3339))
		}
	}
	if cacheable && resp.StatusCode == 200 && resp.Header.Get("X-Ghgate-Stale") == "" {
		b, err := readAllDeadline(resp.Body, 8*1024*1024, bodyReadDeadline)
		if err != nil {
			resp.Body.Close()
			return failure(503, "upstream body unavailable")
		}
		if len(b) <= 8*1024*1024 {
			resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(b))
			resp.ContentLength = int64(len(b))
			if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") && resp.Header.Get("Vary") != "*" {
				if r.URL.Path != "/graphql" || cacheableQueryBody(b) {
					if err = g.storeEntry(path, Entry{At: now, URL: r.URL.Path, Header: resp.Header.Clone(), Body: b}); err != nil {
						return failure(503, "cache save failed")
					}
				}
			}
		} else {
			resp.Body = &joinedBody{Reader: io.MultiReader(bytes.NewReader(b), resp.Body), Closer: resp.Body}
		}
	}
	return resp
}

type joinedBody struct {
	io.Reader
	io.Closer
}

func (g *Gate) floor(category string) int {
	if v, ok := g.Policy.Floors[category]; ok && category != "core" && category != "graphql" {
		return v
	}
	if category == "search" || category == "code_search" {
		return 3
	}
	return g.Policy.Floor
}

// repoScope returns the "/repos/OWNER/NAME" prefix a request path belongs to,
// or "" when the request is not repo-scoped and a write must clear everything.
// GitHub ignores the casing of both names, so the scope is lower case.
func repoScope(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) >= 3 && parts[0] == "repos" {
		return "/repos/" + strings.ToLower(parts[1]) + "/" + strings.ToLower(parts[2])
	}
	return ""
}

// anyRepo is the mark for reads that can depend on a repository without
// naming it in a way the gate can match. No request path can produce it.
const anyRepo = "/repos/"

// readScope returns the mark that covers a stored read besides the global one.
// GraphQL reads and /repositories/ID paths carry no repository in the path.
func readScope(path string, body []byte) string {
	if path == "/graphql" {
		return queryScope(body)
	}
	if strings.HasPrefix(path, "/repositories/") {
		return anyRepo
	}
	return repoScope(path)
}

// queryScope returns the scope of a GraphQL read that selects exactly one
// repository, named by its variables, as the CLI's own queries do. Any other
// query can depend on every repository.
func queryScope(body []byte) string {
	var q struct {
		Query     string
		Variables map[string]any
	}
	if json.Unmarshal(body, &q) != nil || strings.Count(q.Query, "repository(") != 1 {
		return anyRepo
	}
	owner, _ := q.Variables["owner"].(string)
	name, _ := q.Variables["name"].(string)
	if repo, ok := q.Variables["repo"].(string); ok {
		if name != "" && name != repo {
			return anyRepo
		}
		name = repo
	}
	if owner == "" || name == "" || strings.Contains(owner+name, "/") {
		return anyRepo
	}
	return repoScope("/repos/" + owner + "/" + name)
}

// markWrite records a write's time — under its repo scope, or under the
// global key when the write names no repo — and nothing else. The store can
// hold thousands of entries, so opening or deleting files here would stop
// every other call for the length of a full scan, twice per write, under the
// gate's lock. The mark alone covers what the write can have changed: an
// entry stored at or before it is a recheck entry, never fresh and never a
// stale fallback, whether or not it carries a validator. Without a validator
// the revalidation is a plain read; with one it is a conditional request and
// a 304 costs nothing. Entries too old to matter are cleared by the store
// limits as before.
func (g *Gate) markWrite(scope string, now int64) {
	if g.State.WriteMarks == nil {
		g.State.WriteMarks = map[string]int64{}
	}
	if g.State.WriteMarks[scope] < now {
		g.State.WriteMarks[scope] = now
	}
}

func (g *Gate) keep(key string, after int64) []int64 {
	kept := g.State.Calls[key][:0]
	for _, t := range g.State.Calls[key] {
		if t > after {
			kept = append(kept, t)
		}
	}
	g.State.Calls[key] = kept
	return kept
}
