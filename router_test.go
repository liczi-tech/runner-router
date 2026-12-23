package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub serves the endpoints the router calls and records variable writes.
type fakeGitHub struct {
	mu       sync.Mutex
	value    string
	repos    []string
	runs     map[string][]int64 // repo -> in-progress run ids
	jobs     map[int64][]Job
	patches  []string
	gets     int
	notMod   int
	authSeen []string

	// Re-route: full runs per repository, served by their status.
	full        map[string][]*Run
	posts       []string         // "cancel 12", "rerun 12"
	rerunValue  map[int64]string // the variable's value when the re-run came in
	rerunFails  int              // re-runs that fail before one succeeds
	cancelPolls int              // GETs of a cancelled run before it reads completed
	statusGets  map[int64]int
	tokenPerms  map[string]string
	// beforeGuard changes a run when its single-run GET first comes in (the race guard's
	// re-read): what happened between the poll and the cancel.
	beforeGuard map[int64]func(*Run)
	runGetINM   []string // If-None-Match of single-run GETs, and of jobs GETs after one

	// Repository scope: the repositories the credentials see, their variable (absent: none).
	allRepos    []string
	archived    map[string]bool
	repoVars    map[string]string
	repoPatches []string       // "repo=value"
	patchFails  map[string]int // repo -> PATCHes that fail before one succeeds

	// RUNS_ON_REFUSED_UNTIL, by place: a repository, or "" for the organization.
	refusedVars       map[string]string
	refusedWrites     []string // "POST core", "PATCH core", "DELETE core"
	refusedWriteFails int      // writes that fail before one succeeds
	refusedReadFails  bool     // the organization variable can't be read

	runners         []map[string]any // the organization's self-hosted runners (runner)
	runnersFail     bool             // their list answers 403
	noRunnersAccess bool             // the installation lacks the runners permission
}

// refusedVariable serves RUNS_ON_REFUSED_UNTIL in one place, as GitHub does any variable.
func (f *fakeGitHub) refusedVariable(t *testing.T, w http.ResponseWriter, r *http.Request, place string) {
	_, exists := f.refusedVars[place]
	if r.Method == http.MethodGet {
		switch {
		case f.refusedReadFails:
			w.WriteHeader(http.StatusBadGateway)
		case !exists:
			w.WriteHeader(http.StatusNotFound)
		default:
			json.NewEncoder(w).Encode(map[string]string{"name": "RUNS_ON_REFUSED_UNTIL", "value": f.refusedVars[place]})
		}
		return
	}
	f.refusedWrites = append(f.refusedWrites, strings.TrimSpace(r.Method+" "+place))
	if f.refusedWriteFails > 0 {
		f.refusedWriteFails--
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	var body struct {
		Name       string   `json:"name"`
		Value      string   `json:"value"`
		Visibility string   `json:"visibility"`
		Repos      *[]int64 `json:"selected_repository_ids"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	switch {
	case r.Method == http.MethodPost && exists:
		w.WriteHeader(http.StatusConflict)
		return
	case r.Method != http.MethodPost && !exists:
		w.WriteHeader(http.StatusNotFound)
		return
	case r.Method == http.MethodDelete:
		delete(f.refusedVars, place)
		w.WriteHeader(http.StatusNoContent)
		return
	case body.Name != "RUNS_ON_REFUSED_UNTIL":
		t.Errorf("%s variable named %q", r.Method, body.Name)
	case r.Method == http.MethodPost && place == "" && (body.Visibility != "selected" || body.Repos == nil || len(*body.Repos) != 0):
		t.Errorf("the organization variable must be visible to no repository, got %+v", body)
	}
	if f.refusedVars == nil {
		f.refusedVars = map[string]string{}
	}
	f.refusedVars[place] = body.Value
	if r.Method == http.MethodPost {
		w.WriteHeader(http.StatusCreated)
	} else {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeGitHub) run(id int64) *Run {
	for _, rs := range f.full {
		for _, r := range rs {
			if r.ID == id {
				return r
			}
		}
	}
	return nil
}

func (f *fakeGitHub) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.authSeen = append(f.authSeen, r.Header.Get("Authorization"))
		etagged := func(body any) {
			b, _ := json.Marshal(body)
			etag := fmt.Sprintf(`"%x"`, len(b)*31+int(b[len(b)/2]))
			f.gets++
			if r.Header.Get("If-None-Match") == etag {
				f.notMod++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			w.Write(b)
		}
		p := r.URL.Path
		switch {
		case p == "/app/installations/42/access_tokens" && r.Method == http.MethodPost:
			var body struct {
				Permissions map[string]string `json:"permissions"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if f.noRunnersAccess && body.Permissions["organization_self_hosted_runners"] != "" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprint(w, `{"message":"The permissions requested are not granted to this installation."}`)
				return
			}
			f.tokenPerms = body.Permissions
			if body.Permissions["organization_actions_variables"] != "write" {
				t.Errorf("token request must narrow permissions, got %v", body.Permissions)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"inst-token","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		case p == "/orgs/Org/actions/runners":
			if f.runnersFail {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
				return
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			lo := min((page-1)*100, len(f.runners))
			etagged(map[string]any{"total_count": len(f.runners), "runners": f.runners[lo:min(lo+100, len(f.runners))]})
		case p == "/orgs/Org/actions/variables/RUNS_ON_REFUSED_UNTIL", p == "/orgs/Org/actions/variables" && r.Method == http.MethodPost:
			f.refusedVariable(t, w, r, "")
		case strings.HasSuffix(p, "/actions/variables/RUNS_ON_REFUSED_UNTIL"),
			strings.HasPrefix(p, "/repos/Org/") && strings.HasSuffix(p, "/actions/variables") && r.Method == http.MethodPost:
			f.refusedVariable(t, w, r, strings.Split(p, "/")[3])
		case p == "/orgs/Org/actions/variables/RUNS_ON" && r.Method == http.MethodGet:
			etagged(map[string]string{"name": "RUNS_ON", "value": f.value})
		case p == "/orgs/Org/actions/variables/RUNS_ON" && r.Method == http.MethodPatch:
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if len(body) != 2 || body["name"] != "RUNS_ON" {
				t.Errorf("PATCH must send name and value only, got %v", body)
			}
			f.value = body["value"]
			f.patches = append(f.patches, body["value"])
			w.WriteHeader(http.StatusNoContent)
		case p == "/orgs/Org/actions/variables/RUNS_ON/repositories":
			var rs []map[string]string
			for _, n := range f.repos {
				rs = append(rs, map[string]string{"name": n})
			}
			etagged(map[string]any{"total_count": len(rs), "repositories": rs})
		case p == "/orgs/Org/repos" || p == "/installation/repositories":
			rs := []map[string]any{}
			for _, n := range f.allRepos {
				rs = append(rs, map[string]any{"name": n, "archived": f.archived[n]})
			}
			if r.URL.Query().Get("page") != "1" {
				rs = []map[string]any{}
			}
			if p == "/orgs/Org/repos" {
				etagged(rs)
			} else {
				etagged(map[string]any{"total_count": len(f.allRepos), "repositories": rs})
			}
		case strings.HasPrefix(p, "/repos/Org/") && strings.HasSuffix(p, "/actions/variables"):
			vs := []map[string]string{{"name": "DEPLOY_ENABLED", "value": "true"}}
			if v, ok := f.repoVars[strings.Split(p, "/")[3]]; ok {
				vs = append(vs, map[string]string{"name": "RUNS_ON", "value": v})
			}
			if v, ok := f.refusedVars[strings.Split(p, "/")[3]]; ok {
				vs = append(vs, map[string]string{"name": "RUNS_ON_REFUSED_UNTIL", "value": v})
			}
			etagged(map[string]any{"total_count": len(vs), "variables": vs})
		case strings.HasPrefix(p, "/repos/Org/") && strings.HasSuffix(p, "/actions/variables/RUNS_ON") && r.Method == http.MethodPatch:
			repo := strings.Split(p, "/")[3]
			if f.patchFails[repo] > 0 {
				f.patchFails[repo]--
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			f.repoVars[repo] = body["value"]
			f.repoPatches = append(f.repoPatches, repo+"="+body["value"])
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(p, "/repos/Org/") && strings.HasSuffix(p, "/actions/runs"):
			repo := strings.Split(p, "/")[3]
			status := r.URL.Query().Get("status")
			runs := []map[string]any{}
			if status == "in_progress" {
				for _, id := range f.runs[repo] {
					runs = append(runs, map[string]any{"id": id, "status": "in_progress"})
				}
			}
			for _, run := range f.full[repo] {
				if run.Status == status {
					runs = append(runs, map[string]any{"id": run.ID, "status": run.Status, "event": run.Event,
						"run_attempt": run.RunAttempt, "head_branch": run.HeadBranch, "created_at": run.CreatedAt,
						"run_started_at": run.RunStartedAt})
				}
			}
			etagged(map[string]any{"workflow_runs": runs})
		case strings.HasPrefix(p, "/repos/Org/") && strings.HasSuffix(p, "/jobs"):
			var id int64
			fmt.Sscanf(strings.Split(p, "/")[6], "%d", &id)
			if run := f.run(id); run != nil {
				if f.statusGets[id] > 0 {
					f.runGetINM = append(f.runGetINM, r.Header.Get("If-None-Match"))
				}
				etagged(map[string]any{"jobs": run.Jobs})
				return
			}
			etagged(map[string]any{"jobs": f.jobs[id]})
		case strings.HasPrefix(p, "/repos/Org/") && r.Method == http.MethodPost &&
			(strings.HasSuffix(p, "/cancel") || strings.HasSuffix(p, "/rerun")):
			parts := strings.Split(p, "/")
			var id int64
			fmt.Sscanf(parts[6], "%d", &id)
			run := f.run(id)
			if run == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			f.posts = append(f.posts, parts[7]+" "+parts[6])
			if parts[7] == "cancel" {
				run.Status = "cancelling"
				w.WriteHeader(http.StatusAccepted)
				return
			}
			if f.rerunFails > 0 {
				f.rerunFails--
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"message":"boom"}`)
				return
			}
			if f.rerunValue == nil {
				f.rerunValue = map[int64]string{}
			}
			f.rerunValue[id] = f.value
			if f.repoVars != nil {
				f.rerunValue[id] = f.repoVars[parts[3]]
			}
			run.Status, run.RunAttempt = "queued", run.RunAttempt+1
			w.WriteHeader(http.StatusCreated)
		case strings.HasPrefix(p, "/repos/Org/") && r.Method == http.MethodGet && len(strings.Split(p, "/")) == 7:
			var id int64
			fmt.Sscanf(strings.Split(p, "/")[6], "%d", &id)
			run := f.run(id)
			if run == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if f.statusGets == nil {
				f.statusGets = map[int64]int{}
			}
			f.statusGets[id]++
			f.runGetINM = append(f.runGetINM, r.Header.Get("If-None-Match"))
			if hook := f.beforeGuard[id]; hook != nil {
				hook(run)
				delete(f.beforeGuard, id)
			}
			if run.Status == "cancelling" && f.statusGets[id] > f.cancelPolls {
				run.Status = "completed"
			}
			json.NewEncoder(w).Encode(map[string]any{"id": run.ID, "status": run.Status, "event": run.Event,
				"run_attempt": run.RunAttempt, "head_branch": run.HeadBranch, "created_at": run.CreatedAt,
				"run_started_at": run.RunStartedAt})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestVariableReadWriteAndETag(t *testing.T) {
	f := &fakeGitHub{value: `"onprem-ci"`}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	gh := &GitHub{API: srv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: srv.Client()}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		v, err := gh.Variable(ctx, "RUNS_ON")
		if err != nil || v != `"onprem-ci"` {
			t.Fatalf("read %d: %q %v", i, v, err)
		}
	}
	if f.notMod != 2 {
		t.Fatalf("repeated reads must be conditional (304), got %d of %d", f.notMod, f.gets)
	}
	if err := gh.SetVariable(ctx, "RUNS_ON", `"ubuntu-latest"`); err != nil {
		t.Fatal(err)
	}
	if v, _ := gh.Variable(ctx, "RUNS_ON"); v != `"ubuntu-latest"` {
		t.Fatalf("after PATCH the read must return the new value, got %q", v)
	}
}

func TestCountPools(t *testing.T) {
	labels := [][]string{{"borrowed-ci"}, {"onprem-ci"}, {"ubuntu-latest"}}
	jobs := []Job{
		{Status: "queued", Labels: []string{"onprem-ci"}},
		{Status: "in_progress", Labels: []string{"onprem-ci"}},
		{Status: "pending", Labels: []string{"self-hosted", "onprem-ci"}},
		{Status: "completed", Labels: []string{"onprem-ci"}},
		{Status: "waiting", Labels: []string{"onprem-ci"}},
		{Status: "in_progress", Labels: []string{"borrowed-ci"}},
		{Status: "queued", Labels: []string{"ubuntu-latest"}},
		{Status: "in_progress", Labels: []string{"ubuntu-24.04"}},
		{Status: "in_progress", Labels: []string{"self-hosted", "mikrus"}},
		{Status: "completed", Labels: []string{"ubuntu-latest"}},
		// Labels of two pools: counted once, in the more preferred pool.
		{Status: "queued", Labels: []string{"borrowed-ci", "onprem-ci"}},
	}
	got := CountPools(jobs, labels, 2)
	want := []PoolCount{{Queued: 1, Running: 1}, {Queued: 2, Running: 1}, {Queued: 1, Running: 1}}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pool %v: want %+v, got %+v (all %+v)", labels[i], want[i], got[i], got)
		}
	}
	// Without a GitHub-hosted pool, jobs no pool claims are not counted anywhere.
	if got := CountPools(jobs, labels[:2], -1); got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("without a GitHub-hosted pool: %+v", got)
	}
}

// A job matching two pools belongs to the one whose labels it matches most of.
func TestCountPoolsMostSpecificMatch(t *testing.T) {
	labels := [][]string{{"self-hosted"}, {"self-hosted", "gpu"}}
	got := CountPools([]Job{{Status: "queued", Labels: []string{"self-hosted", "GPU"}}, {Status: "queued", Labels: []string{"self-hosted"}}}, labels, -1)
	if got[0].Queued != 1 || got[1].Queued != 1 {
		t.Fatalf("want one job per pool, got %+v", got)
	}
}

func TestAppTokenNarrowsPermissionsAndCaches(t *testing.T) {
	f := &fakeGitHub{value: `"onprem-ci"`}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	parsed, err := ParseRSAKey(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	ts := &AppToken{API: srv.URL, AppID: "1", InstallationID: "42", Key: parsed, HTTP: srv.Client(), Now: time.Now,
		Permissions: map[string]string{"organization_actions_variables": "write"}}
	gh := &GitHub{API: srv.URL, Org: "Org", Tokens: ts, HTTP: srv.Client()}
	for i := 0; i < 3; i++ {
		if _, err := gh.Variable(context.Background(), "RUNS_ON"); err != nil {
			t.Fatal(err)
		}
	}
	mints := 0
	for _, a := range f.authSeen {
		if strings.Count(a, ".") == 2 { // a JWT
			mints++
		} else if a != "Bearer inst-token" {
			t.Fatalf("API call with unexpected auth %q", a)
		}
	}
	if mints != 1 {
		t.Fatalf("the installation token must be cached, minted %d times", mints)
	}
}

func TestParseListenerMetrics(t *testing.T) {
	in := `# HELP gha_assigned_jobs Number of jobs assigned to this scale set.
# TYPE gha_assigned_jobs gauge
gha_assigned_jobs{enterprise="",name="onprem-ci",namespace="arc-runners",organization="example-org",repository=""} 8
gha_running_jobs{name="onprem-ci"} 6
gha_busy_runners{name="onprem-ci"} 6
gha_max_runners{name="onprem-ci"} 6
gha_job_startup_duration_seconds_bucket{le="+Inf"} 3
`
	s, err := ParseListenerMetrics(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if s.AssignedJobs != 8 || s.MaxRunners != 6 || s.RunningJobs != 6 || s.BusyRunners != 6 {
		t.Fatalf("parsed %+v", s)
	}
	if _, err := ParseListenerMetrics(strings.NewReader("gha_busy_runners 1\n")); err == nil {
		t.Fatal("metrics without gha_assigned_jobs must be an error")
	}
}

func TestRunsOnLabels(t *testing.T) {
	for v, want := range map[string]string{`"onprem-ci"`: "onprem-ci", `["self-hosted","onprem-ci"]`: "self-hosted,onprem-ci"} {
		got, err := runsOnLabels(v)
		if err != nil || strings.Join(got, ",") != want {
			t.Fatalf("%s: %v %v", v, got, err)
		}
	}
	for _, bad := range []string{`onprem-ci`, `""`, `[]`, `{"a":1}`} {
		if _, err := runsOnLabels(bad); err == nil {
			t.Fatalf("%s must be refused", bad)
		}
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func (f *fakeGitHub) setJobs(runs map[string][]int64, jobs map[int64][]Job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs, f.jobs = runs, jobs
}

func (f *fakeGitHub) state() (string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.value, append([]string(nil), f.patches...)
}

// testRouterConfig builds a Config from POOLS JSON; each Tick of a test is one decision.
func testRouterConfig(t *testing.T, pools, failSafe string) Config {
	t.Helper()
	ps, fs, err := parsePools(pools, failSafe)
	if err != nil {
		t.Fatal(err)
	}
	return Config{Org: "Org", Variable: "RUNS_ON", Pools: ps, FailSafe: fs, Poll: time.Second, VariableRefresh: time.Hour,
		Decide: DecideConfig{Pools: decideRules(ps), FailSafe: fs, MinFree: 2,
			StallAfter: 5 * time.Minute, BlindAfter: time.Minute},
		Reroute: RerouteConfig{Events: []string{"pull_request"}, After: time.Minute, PerPoll: 3,
			CancelWait: 2 * time.Second, CancelPoll: 10 * time.Millisecond, RerunTries: 3}}
}

// A self-hosted-first setup as a list: onprem-ci measured on its listener, then
// GitHub-hosted. Runs go to GitHub-hosted while onprem-ci has fewer than 2 free slots, back as
// soon as it has 2, and the variable is reset on shutdown.
func TestRouterSelfHostedFirstEndToEnd(t *testing.T) {
	f := &fakeGitHub{value: `"onprem-ci"`}
	gsrv := httptest.NewServer(f.handler(t))
	defer gsrv.Close()
	var mu sync.Mutex
	assigned := 3
	lsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, "gha_assigned_jobs{name=\"onprem-ci\"} %d\ngha_running_jobs{name=\"onprem-ci\"} %d\ngha_max_runners{name=\"onprem-ci\"} 6\n", assigned, min(assigned, 6))
	}))
	defer lsrv.Close()
	setAssigned := func(n int) { mu.Lock(); assigned = n; mu.Unlock() }

	cfg := testRouterConfig(t, `[
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":0,"source":"listener","listenerMetricsUrl":"`+lsrv.URL+`"},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true,"dailyBudget":"1h"}]`, "onprem-ci")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, lsrv.Client(), quietLog())
	ctx := context.Background()

	r.Tick(ctx)
	if _, patches := f.state(); len(patches) != 0 {
		t.Fatalf("3/6 must not touch the variable, patched %v", patches)
	}
	setAssigned(7)
	r.Tick(ctx)
	if v, _ := f.state(); v != `"ubuntu-latest"` {
		t.Fatalf("7/6 must route new runs to GitHub-hosted, variable is %s", v)
	}
	r.Tick(ctx)
	if _, patches := f.state(); len(patches) != 1 {
		t.Fatalf("an unchanged decision must not patch again, patched %v", patches)
	}
	setAssigned(4)
	r.Tick(ctx)
	if v, _ := f.state(); v != `"onprem-ci"` {
		t.Fatalf("4/6 must route back to self-hosted, variable is %s", v)
	}
	setAssigned(9)
	r.Tick(ctx)
	r.Release(ctx)
	if v, _ := f.state(); v != `"onprem-ci"` {
		t.Fatalf("shutdown must reset the variable to the fail-safe pool, variable is %s", v)
	}

	rec := httptest.NewRecorder()
	r.metrics(rec, nil)
	body := rec.Body.String()
	for _, want := range []string{
		`runner_router_switches_total{to="ubuntu-latest"} 2`,
		`runner_router_info{variable="RUNS_ON",fail_safe="onprem-ci"`,
		`runner_router_pool_capacity{pool="onprem-ci"} 6`,
		`runner_router_pool_assigned_jobs{pool="onprem-ci"} 9`,
		`runner_router_pool_queued_jobs{pool="onprem-ci"} 3`,
		`runner_router_pool_running_jobs{pool="onprem-ci"} 6`,
		`runner_router_pool_free_slots{pool="onprem-ci"} -3`,
		`runner_router_reroute_enabled 0`,
		`runner_router_reroute_pending_reruns 0`,
		`runner_router_pool{pool="ubuntu-latest",github_hosted="true"} 1`,
		`runner_router_pool{pool="onprem-ci",github_hosted="false"} 0`,
		`runner_router_pool_eligible{pool="onprem-ci"} 1`,
		`runner_router_pool_budget_seconds{pool="ubuntu-latest"} 3600`,
		`runner_router_pool_budget_used_seconds{pool="ubuntu-latest"}`,
		`runner_router_last_success_timestamp_seconds`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics lack %q:\n%s", want, body)
		}
	}
}

// A router restarted on a later pool that is still the pick writes nothing.
func TestRouterAdoptsSpilledVariable(t *testing.T) {
	f := &fakeGitHub{value: `"ubuntu-latest"`}
	gsrv := httptest.NewServer(f.handler(t))
	defer gsrv.Close()
	lsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "gha_assigned_jobs 8\ngha_running_jobs 6\ngha_max_runners 6\n")
	}))
	defer lsrv.Close()
	cfg := testRouterConfig(t, `[
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":0,"source":"listener","listenerMetricsUrl":"`+lsrv.URL+`"},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true}]`, "onprem-ci")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, lsrv.Client(), quietLog())
	r.Tick(context.Background())
	if _, patches := f.state(); len(patches) != 0 || r.decider.Current() != 1 {
		t.Fatalf("must adopt the spilled state, patches %v pool %d", patches, r.decider.Current())
	}
}

// A value that is no pool's (a hand edit, a pool dropped from the list) is replaced by the
// fail-safe pool at the first tick, never adopted.
func TestRouterReplacesUnknownValueWithFailSafe(t *testing.T) {
	f := &fakeGitHub{value: `"borrowed-ci"`}
	gsrv := httptest.NewServer(f.handler(t))
	defer gsrv.Close()
	cfg := testRouterConfig(t, `[
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true}]`, "onprem-ci")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, gsrv.Client(), quietLog())
	r.Tick(context.Background())
	if v, patches := f.state(); v != `"onprem-ci"` || len(patches) != 1 {
		t.Fatalf("an unknown value must become the fail-safe pool, variable %s patches %v", v, patches)
	}
}

// A github-hosted-first setup as a list: GitHub-hosted first (capacity 3 here),
// onprem-ci behind it. Load from the REST API, with ETags.
func TestRouterGitHubHostedFirst(t *testing.T) {
	f := &fakeGitHub{value: `"ubuntu-latest"`, repos: []string{"core", "iaac"},
		runs: map[string][]int64{"core": {1, 2}, "iaac": {3}},
		jobs: map[int64][]Job{
			1: {{Status: "in_progress", Labels: []string{"ubuntu-latest"}}, {Status: "queued", Labels: []string{"ubuntu-latest"}}},
			2: {{Status: "queued", Labels: []string{"ubuntu-24.04"}}, {Status: "in_progress", Labels: []string{"onprem-ci"}}},
			3: {{Status: "queued", Labels: []string{"ubuntu-latest"}}, {Status: "completed", Labels: []string{"ubuntu-latest"}}},
		}}
	gsrv := httptest.NewServer(f.handler(t))
	defer gsrv.Close()
	cfg := testRouterConfig(t, `[
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":3,"githubHosted":true},
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6}]`, "ubuntu-latest")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, gsrv.Client(), quietLog())
	r.Tick(context.Background())
	if l := r.lastLoads[0]; l == nil || l.Assigned != 4 || l.Queued != 3 || l.Running != 1 || l.Capacity != 3 {
		t.Fatalf("want 4 hosted jobs (3 queued) of 3, got %+v", l)
	}
	if l := r.lastLoads[1]; l == nil || l.Assigned != 1 || l.Running != 1 {
		t.Fatalf("want 1 onprem-ci job running, got %+v", l)
	}
	if v, _ := f.state(); v != `"onprem-ci"` {
		t.Fatalf("4/3 hosted must spill to self-hosted, variable is %s", v)
	}
	before := f.notMod
	r.Tick(context.Background())
	if f.notMod <= before {
		t.Fatal("polling must reuse ETags")
	}
}

// The chain end to end, every pool measured in one REST pass: borrowed-ci -> onprem-ci ->
// ubuntu-latest as free slots run out, straight back to borrowed-ci, and the fail-safe pool on
// shutdown.
func TestRouterChainEndToEnd(t *testing.T) {
	f := &fakeGitHub{value: `"borrowed-ci"`, repos: []string{"core", "iaac"}}
	gsrv := httptest.NewServer(f.handler(t))
	defer gsrv.Close()
	cfg := testRouterConfig(t, `[
		{"name":"borrowed-ci","value":"\"borrowed-ci\"","capacity":4,"until":"2999-01-01"},
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":3},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true,"dailyBudget":"4h"}]`, "onprem-ci")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, gsrv.Client(), quietLog())
	ctx := context.Background()
	jobs := func(borrowed, onprem int) map[int64][]Job {
		var js []Job
		for i := 0; i < borrowed; i++ {
			js = append(js, Job{Status: "in_progress", Labels: []string{"borrowed-ci"}})
		}
		for i := 0; i < onprem; i++ {
			js = append(js, Job{Status: "in_progress", Labels: []string{"self-hosted", "onprem-ci"}})
		}
		js = append(js, Job{Status: "in_progress", Labels: []string{"ubuntu-latest"}})
		return map[int64][]Job{7: js}
	}
	runs := map[string][]int64{"core": {7}}

	f.setJobs(runs, jobs(1, 0))
	r.Tick(ctx)
	if v, patches := f.state(); v != `"borrowed-ci"` || len(patches) != 0 {
		t.Fatalf("borrowed-ci 1/4 must keep the runs, variable %s", v)
	}
	f.setJobs(runs, jobs(3, 0))
	r.Tick(ctx)
	if v, _ := f.state(); v != `"onprem-ci"` {
		t.Fatalf("borrowed-ci 3/4 (1 free) must move runs to onprem-ci, variable %s", v)
	}
	f.setJobs(runs, jobs(3, 2))
	r.Tick(ctx)
	if v, _ := f.state(); v != `"ubuntu-latest"` {
		t.Fatalf("onprem-ci 2/3 (1 free) must move runs to ubuntu-latest, variable %s", v)
	}
	if l := r.lastLoads[2]; l == nil || l.Running != 1 {
		t.Fatalf("ubuntu-latest must count the one hosted job, got %+v", l)
	}
	f.setJobs(runs, jobs(2, 2))
	r.Tick(ctx)
	if v, _ := f.state(); v != `"borrowed-ci"` {
		t.Fatalf("borrowed-ci 2/4 must take the runs back at once, variable %s", v)
	}
	r.Tick(ctx)
	r.Release(ctx)
	if v, patches := f.state(); v != `"onprem-ci"` || len(patches) != 4 {
		t.Fatalf("SIGTERM must leave the fail-safe pool, never borrowed-ci: variable %s patches %v", v, patches)
	}
}

// A router that adopted borrowed-ci and wrote nothing still leaves the fail-safe pool on shutdown
// , even with one pool's listener unreachable.
func TestRouterReleaseFromAdoptedPool(t *testing.T) {
	f := &fakeGitHub{value: `"borrowed-ci"`}
	gsrv := httptest.NewServer(f.handler(t))
	defer gsrv.Close()
	cfg := testRouterConfig(t, `[
		{"name":"borrowed-ci","value":"\"borrowed-ci\"","capacity":10,"until":"2999-01-01"},
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6,"source":"listener","listenerMetricsUrl":"http://127.0.0.1:1/metrics"}]`, "onprem-ci")
	gh := &GitHub{API: gsrv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv.Client()}
	r := NewRouter(cfg, gh, gsrv.Client(), quietLog())
	r.Tick(context.Background())
	if v, patches := f.state(); v != `"borrowed-ci"` || len(patches) != 0 {
		t.Fatalf("one tick must keep the adopted pool, variable %s patches %v", v, patches)
	}
	r.Release(context.Background())
	if v, _ := f.state(); v != `"onprem-ci"` {
		t.Fatalf("shutdown must set the fail-safe pool, variable %s", v)
	}
	// Dry run never writes, not even on shutdown.
	f2 := &fakeGitHub{value: `"borrowed-ci"`}
	gsrv2 := httptest.NewServer(f2.handler(t))
	defer gsrv2.Close()
	cfg.DryRun = true
	r2 := NewRouter(cfg, &GitHub{API: gsrv2.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: gsrv2.Client()}, gsrv2.Client(), quietLog())
	r2.Tick(context.Background())
	r2.Release(context.Background())
	if _, patches := f2.state(); len(patches) != 0 {
		t.Fatalf("dry run must not write, patched %v", patches)
	}
}
