package governor

import (
	"bytes"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestRecordedGitObjectHasNoTTL(t *testing.T) {
	const commit = "/repos/chriscoveries/ghx/git/commits/a738f77e031ffd2fc26741d1d6ab86175f227376"
	body, err := os.ReadFile("../../../testdata/api-throttle/ghx-commit-a738f77.json")
	if err != nil {
		t.Fatal(err)
	}
	g := setup(t)
	g.Policy.RevalidateMutable = true
	g.Policy.PermanentPublicRepositories = []string{"chriscoveries/ghx"}
	publicRequest := func() *http.Request {
		r := req("GET", commit)
		r.Header.Del("Authorization")
		return r
	}
	// Policy control on the captured object. The authenticated capture itself
	// returned private, max-age=60; this replay selects the public branch.
	headers := http.Header{"Cache-Control": {"public, max-age=60"}}
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != commit {
			t.Fatal("unexpected object path")
		}
		return response(http.StatusOK, body, headers.Clone()), nil
	})
	first := g.RoundTrip(publicRequest(), caller)
	if !bytes.Equal(content(t, first), body) || calls != 1 {
		t.Fatal("initial object read failed")
	}

	restarted, err := New(g.Dir)
	if err != nil {
		t.Fatal(err)
	}
	future := g.Now().Add(30 * 24 * time.Hour)
	restarted.Now = func() time.Time { return future }
	restarted.Policy.RevalidateMutable = true
	restarted.Policy.PermanentPublicRepositories = g.Policy.PermanentPublicRepositories
	restarted.Transport = g.Transport
	second := restarted.RoundTrip(publicRequest(), caller)
	if !bytes.Equal(content(t, second), body) || calls != 1 || second.Header.Get("X-Ghgate-Cache") != "hit" {
		t.Fatal("content-addressed object did not survive the TTL and restart")
	}

	explicit := caller
	explicit.Revalidate = true
	content(t, restarted.RoundTrip(publicRequest(), explicit))
	if calls != 2 {
		t.Fatal("explicit revalidation did not reach upstream")
	}
	restarted.Policy.PermanentPublicRepositories = nil
	content(t, restarted.RoundTrip(publicRequest(), caller))
	if calls != 3 {
		t.Fatal("unenrollment left indefinite cache reuse active")
	}
}

func TestGitObjectWithoutPublicCustodyUsesBoundedRevalidation(t *testing.T) {
	const commit = "/repos/chriscoveries/ghx/git/commits/a738f77e031ffd2fc26741d1d6ab86175f227376"
	body, err := os.ReadFile("../../../testdata/api-throttle/ghx-commit-a738f77.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, control := range []struct {
		name        string
		cachePolicy string
		credential  bool
	}{
		{"authenticated", "public, max-age=60", true},
		{"private", "private, max-age=60", false},
	} {
		t.Run(control.name, func(t *testing.T) {
			g := setup(t)
			g.Policy.PermanentPublicRepositories = []string{"chriscoveries/ghx"}
			headers := http.Header{"Cache-Control": {control.cachePolicy}}
			calls := 0
			g.Transport = transport(func(r *http.Request) (*http.Response, error) {
				calls++
				return response(http.StatusOK, body, headers.Clone()), nil
			})
			for i := 0; i < 2; i++ {
				r := req("GET", commit)
				if !control.credential {
					r.Header.Del("Authorization")
				}
				content(t, g.RoundTrip(r, caller))
				later := g.Now().Add(61 * time.Second)
				g.Now = func() time.Time { return later }
			}
			if calls != 2 {
				t.Fatal("authorization-sensitive response exceeded its max-age")
			}
		})
	}
}

func TestOverlappingRecordedReadsShareOneValidation(t *testing.T) {
	runOverlappingRecordedReads(t, "", false)
}

func TestOverlappingFreshReadRevalidatesIndependently(t *testing.T) {
	for _, header := range []string{"", "Cache-Control", "Pragma"} {
		name := header
		if name == "" {
			name = "caller-revalidate"
		}
		t.Run(name, func(t *testing.T) {
			runOverlappingRecordedReads(t, header, true)
		})
	}
}

func runOverlappingRecordedReads(t *testing.T, header string, fresh bool) {
	t.Helper()
	const issue = "/repos/chriscoveries/cifast/issues/140"
	g := setup(t)
	g.Policy.RevalidateMutable = true
	waiter := make(chan *http.Response, 1)
	owner := Caller{Lane: "lab-sol-b", Class: "owner"}
	follower := Caller{Lane: "lab-devin-rt", Class: "owner", Revalidate: fresh && header == ""}
	followerRequest := req("GET", issue)
	if header != "" {
		followerRequest.Header.Set(header, "no-cache")
	}
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return capturedHTTP(t, "issue140.http"), nil
		case 2:
			if r.Header.Get("If-None-Match") == "" {
				t.Fatal("overlapping validation leader missed the retained ETag")
			}
			go func() { waiter <- g.RoundTrip(followerRequest, follower) }()
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			deadline := time.After(5 * time.Second)
			for g.requests.Load() < 3 {
				select {
				case <-ticker.C:
				case <-deadline:
					t.Fatal("follower did not start while the first read was in flight")
				}
			}
			return capturedHTTP(t, "issue140-conditional.http"), nil
		case 3, 4:
			if r.Header.Get("If-None-Match") == "" {
				t.Fatal("mutable read did not revalidate with the retained ETag")
			}
			return capturedHTTP(t, "issue140-conditional.http"), nil
		default:
			t.Fatal("unexpected extra upstream read")
			return nil, nil
		}
	})
	first := content(t, g.RoundTrip(req("GET", issue), owner))
	leader := content(t, g.RoundTrip(req("GET", issue), owner))
	if !bytes.Equal(leader, first) {
		t.Fatal("304 did not restore the recorded representation")
	}
	select {
	case second := <-waiter:
		if !bytes.Equal(content(t, second), first) || (second.Header.Get("X-Ghgate-Cache") == "coalesced") != !fresh {
			t.Fatal("unexpected response to the overlapping read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("coalesced read did not return")
	}
	coalesced, upstream := int64(1), int64(1)
	if fresh {
		coalesced, upstream = 0, 2
	}
	if calls != 1+int(upstream) {
		t.Fatalf("unexpected upstream count after overlap: %d", calls)
	}
	if next := content(t, g.RoundTrip(req("GET", issue), follower)); !bytes.Equal(next, first) || calls != 2+int(upstream) {
		t.Fatal("later mutable read did not revalidate")
	}
	rates := g.CallerHitRates()
	if g.CoalescedCalls()[follower.Lane] != coalesced || g.RevalidatedCalls()[follower.Lane] != upstream ||
		g.RevalidatedCalls()[owner.Lane] != 1 || g.HourCalls()[owner.Lane] != 2 || g.HourCalls()[follower.Lane] != upstream ||
		rates[owner.Lane] != 0 || rates[follower.Lane] != float64(coalesced)/2 {
		t.Fatal("coalesced and conditional requests were not attributed to their callers")
	}
}

func TestUnkeyedVaryInvalidatesRecordedRepresentation(t *testing.T) {
	const issue = "/repos/chriscoveries/cifast/issues/140"
	g := setup(t)
	g.Policy.RevalidateMutable = true
	calls := 0
	g.Transport = transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			if r.Header.Get("If-None-Match") == "" {
				t.Fatal("missing validator for the recorded response")
			}
			changed := capturedHTTP(t, "issue140-conditional.http")
			// Named Vary fault over the recorded 304. User-Agent is normalized
			// out of the key, even when Vary names it on a second header line.
			changed.Header.Add("Vary", "user-agent")
			return changed, nil
		}
		if r.Header.Get("If-None-Match") != "" {
			t.Fatal("incompatible cached representation supplied a validator")
		}
		return capturedHTTP(t, "issue140.http"), nil
	})
	first := content(t, g.RoundTrip(req("GET", issue), caller))
	next := req("GET", issue)
	next.Header.Set("User-Agent", "cifast-scale-set")
	refused := g.RoundTrip(next, caller)
	content(t, refused)
	if refused.StatusCode != http.StatusServiceUnavailable {
		t.Fatal("304 reused a representation under an unkeyed Vary")
	}
	if body := content(t, g.RoundTrip(next, caller)); calls != 3 || !bytes.Equal(body, first) {
		t.Fatal("read after Vary change did not fetch a new representation")
	}
}
