package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// limitServer answers each call with the next scripted response (then 200 {"value":"x"}) and
// counts the calls that reached it.
type limitServer struct {
	mu    sync.Mutex
	calls int
	next  []func(w http.ResponseWriter)
}

func (s *limitServer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if len(s.next) > 0 {
		f := s.next[0]
		s.next = s.next[1:]
		f(w)
		return
	}
	fmt.Fprint(w, `{"value":"x"}`)
}

func (s *limitServer) count() int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls }

func reply(status int, body string, headers ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

// fakeClock is a settable time source.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Set(t time.Time) { c.mu.Lock(); c.now = t; c.mu.Unlock() }

func limitClient(t *testing.T, s *limitServer, clock *fakeClock, log *bytes.Buffer) *GitHub {
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return &GitHub{API: srv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: srv.Client(), Now: clock.Now,
		Log: slog.New(slog.NewTextHandler(log, nil))}
}

// call reads the org variable at second s and reports whether it reached the server and its error.
func call(g *GitHub, s *limitServer, clock *fakeClock, sec int) (bool, error) {
	clock.Set(at(sec))
	before := s.count()
	_, err := g.Variable(context.Background(), "RUNS_ON")
	return s.count() > before, err
}

const secondaryLimit = `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`

func TestRateLimitRetryAfterPausesEveryCall(t *testing.T) {
	s := &limitServer{next: []func(http.ResponseWriter){reply(403, secondaryLimit, "Retry-After", "120")}}
	clock, log := &fakeClock{}, &bytes.Buffer{}
	g := limitClient(t, s, clock, log)
	if hit, err := call(g, s, clock, 0); !hit || !errors.Is(err, ErrRateLimited) {
		t.Fatalf("a secondary-limit 403 is a rate limit: hit %v err %v", hit, err)
	}
	for _, sec := range []int{1, 60, 119} {
		if hit, err := call(g, s, clock, sec); hit || !errors.Is(err, ErrRateLimited) {
			t.Fatalf("at %ds of a 120 s retry-after: no call may go out, hit %v err %v", sec, hit, err)
		}
	}
	if err := g.SetVariable(context.Background(), "RUNS_ON", `"x"`); !errors.Is(err, ErrRateLimited) || s.count() != 1 {
		t.Fatalf("writes pause too: err %v calls %d", err, s.count())
	}
	if hit, err := call(g, s, clock, 120); !hit || err != nil {
		t.Fatalf("after retry-after the call goes out: hit %v err %v", hit, err)
	}
	for _, want := range []string{"retry-after", "pause ended"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("the log must say %q:\n%s", want, log)
		}
	}
}

func TestRateLimitWaitsForReset(t *testing.T) {
	reset := strconv.FormatInt(at(300).Unix(), 10)
	s := &limitServer{next: []func(http.ResponseWriter){
		reply(403, `{"message":"API rate limit exceeded for installation ID 1."}`, "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", reset)}}
	clock := &fakeClock{}
	g := limitClient(t, s, clock, &bytes.Buffer{})
	call(g, s, clock, 0)
	if hit, _ := call(g, s, clock, 299); hit {
		t.Fatal("no call before x-ratelimit-reset")
	}
	if hit, err := call(g, s, clock, 300); !hit || err != nil {
		t.Fatalf("at x-ratelimit-reset the call goes out: hit %v err %v", hit, err)
	}
}

// Without retry-after or an exhausted limit: at least 60 s, doubling while the limit repeats,
// back to 60 s after a call goes through.
func TestRateLimitBackoffDoubles(t *testing.T) {
	limited := reply(429, `{"message":"slow down"}`)
	s := &limitServer{next: []func(http.ResponseWriter){limited, limited, func(w http.ResponseWriter) { fmt.Fprint(w, `{"value":"x"}`) }, limited}}
	clock := &fakeClock{}
	g := limitClient(t, s, clock, &bytes.Buffer{})
	steps := []struct {
		sec  int
		hit  bool
		what string
	}{
		{0, true, "429 starts a 60 s pause"},
		{59, false, "inside the first 60 s"},
		{60, true, "after 60 s; 429 again: 120 s"},
		{179, false, "inside the doubled pause"},
		{180, true, "after 120 s; goes through"},
		{181, true, "429 again: back to 60 s"},
		{240, false, "inside the fresh 60 s"},
		{241, true, "after the fresh 60 s"},
	}
	for _, st := range steps {
		if hit, _ := call(g, s, clock, st.sec); hit != st.hit {
			t.Fatalf("%ds (%s): call went out %v, want %v", st.sec, st.what, hit, st.hit)
		}
	}
}

// A 403 for a missing permission is an ordinary error: no pause.
func TestPermission403IsNotARateLimit(t *testing.T) {
	s := &limitServer{next: []func(http.ResponseWriter){
		reply(403, `{"message":"Resource not accessible by integration"}`, "X-RateLimit-Remaining", "4990")}}
	clock := &fakeClock{}
	g := limitClient(t, s, clock, &bytes.Buffer{})
	if _, err := call(g, s, clock, 0); err == nil || errors.Is(err, ErrRateLimited) {
		t.Fatalf("permission 403: want an ordinary error, got %v", err)
	}
	if hit, err := call(g, s, clock, 1); !hit || err != nil {
		t.Fatalf("the next call goes out at once: hit %v err %v", hit, err)
	}
}

// Below the reserve the router skips its load reads (a failed read) and still writes.
func TestBelowReserveSkipsLoadReadsKeepsWrites(t *testing.T) {
	f := &fakeGitHub{value: `"borrowed-ci"`, repos: []string{"core"}}
	var runsGets int
	var mu sync.Mutex
	reset := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	inner := f.handler(t)
	gsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/actions/runs") || strings.HasSuffix(r.URL.Path, "/repositories") {
			mu.Lock()
			runsGets++
			mu.Unlock()
		}
		w.Header().Set("X-RateLimit-Remaining", "50")
		w.Header().Set("X-RateLimit-Reset", reset)
		inner.ServeHTTP(w, r)
	}))
	defer gsrv.Close()
	cfg := testRouterConfig(t, `[
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true}]`, "onprem-ci")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, gsrv.Client(), quietLog())
	r.Tick(context.Background())
	if v, _ := f.state(); v != `"onprem-ci"` {
		t.Fatalf("writes still go out below the reserve, variable %s", v)
	}
	if runsGets != 0 {
		t.Fatalf("below the reserve no load read may go out, got %d", runsGets)
	}
	wantMetrics(t, metricsBody(r), `runner_router_errors_total{op="load"} 1`, `runner_router_rate_limit_remaining 50`)
}

func TestRateLimitedMetric(t *testing.T) {
	s := &limitServer{next: []func(http.ResponseWriter){reply(429, `{}`, "X-RateLimit-Remaining", "4000")}}
	clock := &fakeClock{}
	g := limitClient(t, s, clock, &bytes.Buffer{})
	call(g, s, clock, 0)
	r := NewRouter(testRouterConfig(t, `[{"name":"a","value":"\"a\"","capacity":1},{"name":"b","value":"\"b\"","capacity":1}]`, "a"), g, nil, quietLog())
	wantMetrics(t, metricsBody(r), `runner_router_rate_limited_total 1`, `runner_router_rate_limit_remaining 4000`)
}

// Requests in flight together that all hit a secondary limit start one pause, not one each.
func TestRateLimitBurstCountsOnce(t *testing.T) {
	clock := &fakeClock{now: at(0)}
	g := &GitHub{Now: clock.Now, Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	limited := func() *http.Response {
		rec := httptest.NewRecorder()
		reply(403, secondaryLimit)(rec)
		return rec.Result()
	}
	for range 8 {
		_ = g.observe(limited())
	}
	if want := at(60); !g.pausedUntil.Equal(want) {
		t.Fatalf("8 answers of one burst: want a 60 s pause, until %v, got %v", want, g.pausedUntil)
	}
	clock.Set(at(60))
	_ = g.observe(limited())
	if want := at(180); !g.pausedUntil.Equal(want) {
		t.Fatalf("the next limit after the pause doubles it: want until %v, got %v", want, g.pausedUntil)
	}
}
