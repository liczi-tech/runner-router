// runner-router keeps one GitHub organization variable (RUNS_ON) pointing at the runner pool
// new workflow runs should use: on every poll, the first pool of an ordered list with free
// slots. Workflows read it as
//
//	runs-on: ${{ fromJSON(vars.RUNS_ON || '"ubuntu-latest"') }}
//
// GitHub reads `vars` when a run, or a re-run attempt, is created: the router steers whole runs,
// and (REROUTE) moves a run still waiting on a full pool by cancelling and re-running it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var version = "dev"

// Variable scopes (VARIABLE_SCOPE): one organization variable, or one variable per repository.
const (
	scopeOrganization = "organization"
	scopeRepository   = "repository"
)

// banner is the logo, also at the top of README.md (TestReadmeBanner keeps them equal).
const banner = `             ██████╗ ██╗   ██╗███╗   ██╗███╗   ██╗███████╗██████╗
             ██╔══██╗██║   ██║████╗  ██║████╗  ██║██╔════╝██╔══██╗
      ┏━━━▶  ██████╔╝██║   ██║██╔██╗ ██║██╔██╗ ██║█████╗  ██████╔╝
      ┃      ██╔══██╗██║   ██║██║╚██╗██║██║╚██╗██║██╔══╝  ██╔══██╗
      ┃      ██║  ██║╚██████╔╝██║ ╚████║██║ ╚████║███████╗██║  ██║
      ┃      ╚═╝  ╚═╝ ╚═════╝ ╚═╝  ╚═══╝╚═╝  ╚═══╝╚══════╝╚═╝  ╚═╝
  ●━━━┫
      ┃      ██████╗  ██████╗ ██╗   ██╗████████╗███████╗██████╗
      ┃      ██╔══██╗██╔═══██╗██║   ██║╚══██╔══╝██╔════╝██╔══██╗
      ┃      ██████╔╝██║   ██║██║   ██║   ██║   █████╗  ██████╔╝
      ┗━━━▶  ██╔══██╗██║   ██║██║   ██║   ██║   ██╔══╝  ██╔══██╗
             ██║  ██║╚██████╔╝╚██████╔╝   ██║   ███████╗██║  ██║
             ╚═╝  ╚═╝ ╚═════╝  ╚═════╝    ╚═╝   ╚══════╝╚═╝  ╚═╝`

type Config struct {
	Org             string
	Variable        string
	Scope           string
	Pools           []Pool
	FailSafe        int // index into Pools
	Poll            time.Duration
	VariableRefresh time.Duration
	DryRun          bool
	ListenAddr      string
	API             string
	Decide          DecideConfig
	Reroute         RerouteConfig
	// WritesPerHour caps variable writes (VARIABLE_WRITES_PER_HOUR) and scales the switch hold;
	// ReadsPerMinute paces the load reads (READS_PER_MINUTE). 0, only in a Config built by
	// hand, turns the budget off.
	WritesPerHour  int
	ReadsPerMinute int
}

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok && v != "" {
		return v
	}
	return def
}

func loadConfig() (Config, error) {
	var errs []string
	dur := func(name, def string) time.Duration {
		d, err := time.ParseDuration(env(name, def))
		if err != nil || d < 0 {
			errs = append(errs, fmt.Sprintf("%s: %q is not a duration", name, env(name, def)))
		}
		return d
	}
	num := func(name, def string) int {
		n, err := strconv.Atoi(env(name, def))
		if err != nil || n < 0 {
			errs = append(errs, fmt.Sprintf("%s: %q is not a non-negative integer", name, env(name, def)))
		}
		return n
	}
	boolean := func(name, def string) bool {
		switch v := env(name, def); v {
		case "true":
			return true
		case "false":
			return false
		default:
			errs = append(errs, fmt.Sprintf("%s: %q is neither true nor false", name, v))
			return false
		}
	}
	c := Config{
		Org:             env("GITHUB_ORG", ""),
		Variable:        env("VARIABLE_NAME", "RUNS_ON"),
		Poll:            dur("POLL_INTERVAL", "15s"),
		VariableRefresh: dur("VARIABLE_REFRESH", "5m"),
		DryRun:          env("DRY_RUN", "false") == "true",
		ListenAddr:      env("LISTEN_ADDR", ":8080"),
		API:             strings.TrimRight(env("GITHUB_API_URL", "https://api.github.com"), "/"),
		Decide: DecideConfig{
			StallAfter: dur("STALL_AFTER", "5m"),
		},
	}

	c.Scope = env("VARIABLE_SCOPE", scopeOrganization)
	if c.Scope != scopeOrganization && c.Scope != scopeRepository {
		errs = append(errs, fmt.Sprintf("VARIABLE_SCOPE: %q is neither organization nor repository", c.Scope))
	}
	c.WritesPerHour = num("VARIABLE_WRITES_PER_HOUR", "400")
	c.ReadsPerMinute = num("READS_PER_MINUTE", "600")
	if c.WritesPerHour < 1 {
		errs = append(errs, "VARIABLE_WRITES_PER_HOUR must be at least 1")
	}
	if c.ReadsPerMinute < 1 {
		errs = append(errs, "READS_PER_MINUTE must be at least 1")
	}

	c.Decide.MinFree = num("MIN_FREE", "2")
	c.Decide.BlindAfter = dur("BLIND_AFTER", "5m")
	if c.Decide.MinFree < 1 {
		errs = append(errs, "MIN_FREE must be at least 1")
	}

	c.Reroute = RerouteConfig{
		Enabled:    boolean("REROUTE", "false"),
		After:      dur("REROUTE_AFTER", "60s"),
		PerPoll:    num("REROUTE_PER_POLL", "3"),
		CancelWait: 30 * time.Second,
		CancelPoll: 2 * time.Second,
		RerunTries: 3,
	}
	for _, e := range strings.Split(env("REROUTE_EVENTS", "pull_request"), ",") {
		if e = strings.TrimSpace(e); e != "" {
			c.Reroute.Events = append(c.Reroute.Events, e)
		}
	}
	if c.Reroute.Enabled && len(c.Reroute.Events) == 0 {
		errs = append(errs, "REROUTE_EVENTS must name at least one event while REROUTE is true")
	}

	if c.Org == "" {
		errs = append(errs, "GITHUB_ORG is required")
	}
	poolsJSON := os.Getenv("POOLS")
	if f := os.Getenv("POOLS_FILE"); f != "" {
		if poolsJSON != "" {
			errs = append(errs, "set POOLS or POOLS_FILE, not both")
		}
		b, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, fmt.Sprintf("POOLS_FILE: %v", err))
		}
		poolsJSON = string(b)
	}
	pools, fs, err := parsePools(poolsJSON, os.Getenv("FAIL_SAFE_POOL"))
	if err != nil {
		errs = append(errs, err.Error())
	} else {
		c.Pools, c.FailSafe = pools, fs
		c.Decide.Pools, c.Decide.FailSafe = decideRules(pools), fs
	}
	if c.Poll < time.Second {
		errs = append(errs, "POLL_INTERVAL must be at least 1s")
	}
	if len(errs) > 0 {
		return c, errors.New(strings.Join(errs, "; "))
	}
	return c, nil
}

// runsOnLabels parses a variable value the way `fromJSON` in runs-on does: a JSON string or
// an array of strings.
func runsOnLabels(v string) ([]string, error) {
	var one string
	if err := json.Unmarshal([]byte(v), &one); err == nil {
		if one == "" {
			return nil, errors.New("empty label")
		}
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal([]byte(v), &many); err != nil || len(many) == 0 {
		return nil, fmt.Errorf("%q is neither a JSON string nor a JSON array of strings", v)
	}
	return many, nil
}

// needsGitHubLoad reports whether any pool is measured on GitHub (Actions: read).
func needsGitHubLoad(pools []Pool) bool {
	for _, p := range pools {
		if p.Source == sourceGitHub {
			return true
		}
	}
	return false
}

// tokenPermissions are the installation token's permissions: only what the configuration uses.
// Actions: write (cancel and re-run) only while REROUTE is on.
func tokenPermissions(c Config) map[string]string {
	perms := map[string]string{"organization_actions_variables": "write"}
	if c.Scope == scopeRepository {
		perms = map[string]string{"actions_variables": "write"}
	}
	if needsGitHubLoad(c.Pools) || c.Reroute.Enabled {
		perms["actions"] = "read"
	}
	if c.Reroute.Enabled {
		perms["actions"] = "write"
	}
	return perms
}

// optionalPermissions are asked for on top, and done without when the installation lacks them.
func optionalPermissions(c Config) map[string]string {
	if countsOnline(c.Pools) {
		return map[string]string{"organization_self_hosted_runners": "read"}
	}
	return nil
}

func tokenSource(c Config, h *http.Client) (TokenSource, error) {
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		return StaticToken(t), nil
	}
	if f := os.Getenv("GITHUB_TOKEN_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		t := strings.TrimSpace(string(b))
		if t == "" {
			return nil, errors.New("GITHUB_TOKEN_FILE is empty")
		}
		return StaticToken(t), nil
	}
	appID, inst := os.Getenv("GITHUB_APP_ID"), os.Getenv("GITHUB_APP_INSTALLATION_ID")
	keyPEM := []byte(os.Getenv("GITHUB_APP_PRIVATE_KEY"))
	if f := os.Getenv("GITHUB_APP_PRIVATE_KEY_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		keyPEM = b
	}
	if appID == "" || inst == "" || len(keyPEM) == 0 {
		return nil, errors.New("set GITHUB_APP_ID, GITHUB_APP_INSTALLATION_ID and GITHUB_APP_PRIVATE_KEY(_FILE), or GITHUB_TOKEN(_FILE)")
	}
	key, err := ParseRSAKey(keyPEM)
	if err != nil {
		return nil, err
	}
	return &AppToken{API: c.API, AppID: appID, InstallationID: inst, Key: key, Permissions: tokenPermissions(c), Optional: optionalPermissions(c),
		HTTP: h, Now: time.Now}, nil
}

// Router glues the decider to GitHub and the listeners.
type Router struct {
	cfg     Config
	gh      *GitHub
	http    *http.Client
	labels  [][]string
	hosted  int // index of the GitHub-hosted pool, -1 for none
	decider *Decider
	log     *slog.Logger

	mu         sync.Mutex
	known      string // the variable's value as last read or written
	knownAt    time.Time
	started    bool
	lastLoads  []*Load
	lastTick   time.Time
	lastOK     time.Time
	switches   map[string]int
	errorsByOp map[string]int
	rr         rerouteState

	now        func() time.Time
	repoValues map[string]string // repository scope: each managed repository's value as last read or written
	writes     []time.Time       // variable writes of the last hour, for the write budget
	nWrites    int
	passRepos  int // repositories and active runs of the last load pass, for read pacing
	passRuns   int
	lastRepos  []string // the managed repositories of the last load pass
	// refusedRuns: runs with a refused job already handled, by when; kept for refusedWindow.
	refusedRuns map[int64]time.Time
	hostedAt    time.Time // the last tick that left new runs on the GitHub-hosted pool
	// The refusal's copies on GitHub (refused.go), by place: a repository, or "" for the organization.
	refusals       map[string]string // place -> value, as last read or written
	refusedIn      string            // where the current refusal is, or is to be, stored
	refusalsAt     time.Time         // organization scope: the last read
	refusalCleared time.Time         // when the variable was found deleted
	effPoll        time.Duration
	firstTick      time.Time
	waits          []waitHistogram     // by pool
	waited         map[int64]time.Time // jobs already counted in waits, by when last listed
	online         map[int]int         // online runners of the pools with countOnline, as last read
}

func NewRouter(cfg Config, gh *GitHub, h *http.Client, log *slog.Logger) *Router {
	r := &Router{cfg: cfg, gh: gh, http: h, hosted: githubHostedIndex(cfg.Pools), log: log,
		switches: map[string]int{}, errorsByOp: map[string]int{}, rr: newRerouteState(),
		now: time.Now, effPoll: cfg.Poll, refusedRuns: map[int64]time.Time{}, online: map[int]int{},
		waits: make([]waitHistogram, len(cfg.Pools)), waited: map[int64]time.Time{}}
	for _, p := range cfg.Pools {
		r.labels = append(r.labels, p.Labels)
	}
	r.decider = NewDecider(cfg.Decide, cfg.FailSafe)
	return r
}

func (r *Router) failSafe() Pool { return r.cfg.Pools[r.cfg.FailSafe] }

func (r *Router) fail(op string, err error) {
	r.mu.Lock()
	r.errorsByOp[op]++
	r.mu.Unlock()
	r.log.Warn("router step failed", "op", op, "err", err)
}

// loads measures every pool, in pool order; nil where a pool could not be read. One pass over
// the managed repositories' active runs serves every pool measured on GitHub, and re-routing;
// the runs are nil when that pass failed.
func (r *Router) loads(ctx context.Context) ([]*Load, []Run) {
	r.countOnline(ctx)
	out := make([]*Load, len(r.cfg.Pools))
	var runs []Run
	if needsGitHubLoad(r.cfg.Pools) || r.cfg.Reroute.Enabled {
		var err error
		if r.gh.Low() {
			err = fmt.Errorf("fewer than %d GitHub API calls left before the rate limit resets: load reads skipped, calls kept for writes", rateLimitReserve)
		} else {
			runs, err = r.activeRuns(ctx)
		}
		if err != nil {
			r.fail("load", err)
		} else {
			if runs == nil {
				runs = []Run{} // read, and none active: distinct from a failed read (nil)
			}
			counts := CountPools(allJobs(runs), r.labels, r.hosted)
			for i, p := range r.cfg.Pools {
				if p.Source == sourceGitHub {
					c, capacity := counts[i], p.Capacity
					if online, ok := r.online[i]; ok {
						capacity = min(capacity, online)
					}
					out[i] = &Load{Assigned: c.Queued + c.Running, Queued: c.Queued, Running: c.Running, Capacity: capacity}
				}
			}
		}
	}
	for i, p := range r.cfg.Pools {
		if p.Source != sourceListener {
			continue
		}
		s, err := ScrapeListener(ctx, r.http, p.ListenerMetricsURL)
		if err != nil {
			r.fail("load", fmt.Errorf("%s: %w", p.Name, err))
			continue
		}
		capacity := s.MaxRunners
		if p.Capacity > 0 {
			capacity = p.Capacity
		}
		running := min(s.RunningJobs, s.AssignedJobs)
		out[i] = &Load{Assigned: s.AssignedJobs, Queued: s.AssignedJobs - running, Running: running, Capacity: capacity}
	}
	return out, runs
}

// countOnline counts the online runners of the pools that ask for it. A failed read keeps the
// last count, or without one the configured capacity: it never takes a pool out.
func (r *Router) countOnline(ctx context.Context) {
	if !countsOnline(r.cfg.Pools) || r.gh.Low() {
		return
	}
	runners, err := r.gh.OnlineRunners(ctx)
	if err != nil {
		r.fail("load", fmt.Errorf("online runners: %w", err))
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, p := range r.cfg.Pools {
		if p.CountOnline {
			r.online[i] = 0
			for _, labels := range runners {
				if hasAll(labels, p.Labels) {
					r.online[i]++
				}
			}
		}
	}
}

func (r *Router) activeRuns(ctx context.Context) ([]Run, error) {
	var repos []string
	if r.cfg.Scope == scopeRepository {
		r.mu.Lock()
		repos = slices.Sorted(maps.Keys(r.repoValues))
		r.mu.Unlock()
	} else {
		var err error
		if repos, err = r.gh.VariableRepositories(ctx, r.cfg.Variable); err != nil {
			return nil, fmt.Errorf("managed repositories: %w", err)
		}
	}
	runs, err := r.gh.ActiveRuns(ctx, repos)
	r.gh.PruneCache()
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.passRepos, r.passRuns, r.lastRepos = len(repos), len(runs), repos
	r.mu.Unlock()
	return runs, nil
}

// poolOf is the index of the pool whose value v is, -1 for none.
func (r *Router) poolOf(v string) int {
	for i, p := range r.cfg.Pools {
		if p.Value == v {
			return i
		}
	}
	return -1
}

// adopt reads the variable once at start: the first tick then writes only when its pick
// differs, and a router restarted on a later pool keeps charging that pool's budget. A value
// that is no pool's (a hand edit, a pool removed from the list) starts on the fail-safe pool,
// and the first tick writes it.
func (r *Router) adopt(ctx context.Context) error {
	if r.cfg.Scope == scopeRepository {
		return r.adoptRepos(ctx)
	}
	v, err := r.gh.Variable(ctx, r.cfg.Variable)
	if err != nil {
		return err
	}
	refusals, err := r.orgRefusal(ctx)
	if err != nil {
		return err
	}
	start := r.poolOf(v)
	if start < 0 {
		start = r.cfg.FailSafe
		r.log.Warn("variable holds no pool's value, starting on the fail-safe pool", "variable", r.cfg.Variable, "value", v, "pool", r.failSafe().Name)
	}
	r.mu.Lock()
	r.known, r.knownAt, r.started = v, time.Now(), true
	r.refusalsAt = r.now()
	r.decider = NewDecider(r.cfg.Decide, start)
	r.mu.Unlock()
	r.readRefusals(r.now(), refusals)
	r.log.Info("adopted variable", "variable", r.cfg.Variable, "value", v, "pool", r.cfg.Pools[start].Name)
	return nil
}

func (r *Router) Tick(ctx context.Context) {
	now := r.now()
	r.mu.Lock()
	if r.lastTick.IsZero() {
		r.firstTick = now
	}
	r.lastTick = now
	started := r.started
	r.mu.Unlock()
	if !started {
		if err := r.adopt(ctx); err != nil {
			r.fail("variable", err)
			return
		}
	}

	loads, runs := r.loads(ctx)
	r.observeWaits(now, runs)
	r.addReservations(now, runs, loads)
	r.mu.Lock()
	// Look for refused hosted jobs while runs go there and for refusedWindow after: a run can
	// fail minutes after its refused job (its other jobs settle first).
	check := r.hosted >= 0 && (r.decider.Current() == r.hosted || now.Sub(r.hostedAt) < refusedWindow || r.lagging() > 0)
	repos := r.lastRepos
	r.mu.Unlock()
	if check && !r.gh.Low() {
		r.checkRefused(ctx, now, repos)
	}
	r.mu.Lock()
	r.decider.Hold = switchHold(r.managedRepos(), r.cfg.WritesPerHour)
	before := r.decider.Current()
	pool, reason := r.decider.Tick(now, loads)
	r.lastLoads = loads
	if before == r.hosted || pool == r.hosted {
		r.hostedAt = now
	}
	r.effPoll = effectivePoll(r.cfg.Poll, r.passRepos, r.passRuns, r.cfg.ReadsPerMinute)
	known, knownAt := r.known, r.knownAt
	r.mu.Unlock()
	if pool != before {
		r.log.Info("switching pool", "from", r.cfg.Pools[before].Name, "to", r.cfg.Pools[pool].Name, "reason", reason, "dry_run", r.cfg.DryRun)
	}
	synced := true
	if r.cfg.Scope == scopeRepository {
		r.syncRepos(ctx, now, pool, before)
	} else {
		synced = r.syncOrg(ctx, now, pool, known, knownAt)
	}
	r.syncRefusal(ctx, now)
	if !synced {
		return
	}
	r.finishTick(ctx, now, runs, loads, pool)
}

// syncOrg puts the organization variable at the pick: re-read now and then (a hand edit is put
// back), written when it differs. false when the write failed.
func (r *Router) syncOrg(ctx context.Context, now time.Time, pool int, known string, knownAt time.Time) bool {
	if now.Sub(knownAt) >= r.cfg.VariableRefresh {
		if v, err := r.gh.Variable(ctx, r.cfg.Variable); err != nil {
			r.fail("variable", err)
		} else {
			known = v
			r.mu.Lock()
			r.known, r.knownAt = v, now
			r.mu.Unlock()
		}
	}

	want := r.cfg.Pools[pool].Value
	if known != want {
		if r.cfg.DryRun {
			r.log.Info("dry run: would set variable", "variable", r.cfg.Variable, "from", known, "to", want)
		} else if !r.takeWrite(now, true) {
			r.log.Warn("variable write budget spent: the variable lags the pick", "variable", r.cfg.Variable, "to", want)
			return false
		} else if err := r.gh.SetVariable(ctx, r.cfg.Variable, want); err != nil {
			r.fail("variable", err)
			return false
		} else {
			r.log.Info("set variable", "variable", r.cfg.Variable, "from", known, "to", want, "pool", r.cfg.Pools[pool].Name)
		}
		r.mu.Lock()
		r.known, r.knownAt = want, now
		r.switches[r.cfg.Pools[pool].Name]++
		if !r.cfg.DryRun {
			r.nWrites++
		}
		r.mu.Unlock()
	}
	return true
}

func (r *Router) finishTick(ctx context.Context, now time.Time, runs []Run, loads []*Load, pool int) {
	all := true
	for _, l := range loads {
		all = all && l != nil
	}
	if all {
		r.mu.Lock()
		r.lastOK = now
		r.mu.Unlock()
	}
	// Re-route only once the variable holds the target's value: a re-run reads it at once.
	// Without this poll's runs (a failed read) only earlier pending re-runs are retried.
	if r.cfg.Reroute.Enabled {
		r.reroute(ctx, now, runs, loads, pool)
	}
}

// Release points the variable at the fail-safe pool on shutdown, so a stopped router never
// leaves runs on a pool that ends or spends GitHub minutes unattended.
func (r *Router) Release(ctx context.Context) {
	r.mu.Lock()
	known, started := r.known, r.started
	r.mu.Unlock()
	if ids := r.pendingIDs(); ids != "" {
		r.log.Error("shutdown with re-routed runs cancelled and not re-run: re-run them by hand (gh run rerun)", "runs", ids)
	}
	want := r.failSafe().Value
	if started && !r.cfg.DryRun && r.cfg.Scope == scopeRepository {
		r.releaseRepos(ctx)
		return
	}
	if !started || known == want || r.cfg.DryRun {
		return
	}
	if err := r.gh.SetVariable(ctx, r.cfg.Variable, want); err != nil {
		r.log.Error("could not reset the variable to the fail-safe pool on shutdown", "err", err)
		return
	}
	r.log.Info("shutdown: variable reset to the fail-safe pool", "variable", r.cfg.Variable, "to", want)
}

func (r *Router) metrics(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	gauge := func(name, help string) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	}
	gauge("runner_router_info", "Static configuration.")
	fmt.Fprintf(w, "runner_router_info{variable=%q,fail_safe=%q,version=%q} 1\n", r.cfg.Variable, r.failSafe().Name, version)
	gauge("runner_router_scope", "1 for the variable scope (VARIABLE_SCOPE).")
	fmt.Fprintf(w, "runner_router_scope{scope=%q} 1\n", r.cfg.Scope)
	managed := r.passRepos
	if r.cfg.Scope == scopeRepository {
		managed = len(r.repoValues)
	}
	gauge("runner_router_managed_repositories", "Repositories the router steers.")
	fmt.Fprintf(w, "runner_router_managed_repositories %d\n", managed)
	gauge("runner_router_repositories_lagging", "Managed repositories whose variable does not hold the pick yet (organization scope: the variable).")
	fmt.Fprintf(w, "runner_router_repositories_lagging %d\n", r.lagging())
	fmt.Fprintf(w, "# HELP runner_router_variable_writes_total Variable writes.\n# TYPE runner_router_variable_writes_total counter\nrunner_router_variable_writes_total %d\n", r.nWrites)
	gauge("runner_router_effective_poll_seconds", "The poll interval, stretched so a load pass stays within READS_PER_MINUTE.")
	fmt.Fprintf(w, "runner_router_effective_poll_seconds %g\n", r.effPoll.Seconds())
	gauge("runner_router_switch_hold_seconds", "How long a move back up the pool list waits after a switch.")
	fmt.Fprintf(w, "runner_router_switch_hold_seconds %g\n", r.decider.Hold.Seconds())
	gauge("runner_router_dry_run", "1 when the router only logs what it would set.")
	fmt.Fprintf(w, "runner_router_dry_run %d\n", b(r.cfg.DryRun))
	cur := r.decider.Current()
	gauge("runner_router_pool", "1 for the pool new runs are routed to.")
	for i, p := range r.cfg.Pools {
		fmt.Fprintf(w, "runner_router_pool{pool=%q,github_hosted=\"%t\"} %d\n", p.Name, p.GitHubHosted, b(i == cur))
	}
	gauge("runner_router_pool_eligible", "1 while the pool may take new runs (not past its end, not stalled, budget left).")
	for i, p := range r.cfg.Pools {
		fmt.Fprintf(w, "runner_router_pool_eligible{pool=%q} %d\n", p.Name, b(r.decider.Eligible(i)))
	}
	gauge("runner_router_pool_stalled", "1 while the pool had jobs queued and none running for STALL_AFTER, until it runs a job.")
	for i, p := range r.cfg.Pools {
		fmt.Fprintf(w, "runner_router_pool_stalled{pool=%q} %d\n", p.Name, b(r.decider.Stalled(i)))
	}
	for _, m := range []struct {
		name, help string
		val        func(*Load) int
	}{
		{"runner_router_pool_assigned_jobs", "Jobs queued, running or reserved on the pool.", func(l *Load) int { return l.Assigned }},
		{"runner_router_pool_queued_jobs", "Jobs waiting for a runner of the pool.", func(l *Load) int { return l.Queued }},
		{"runner_router_pool_running_jobs", "Jobs running on the pool.", func(l *Load) int { return l.Running }},
		{"runner_router_pool_reserved_jobs", "Jobs of re-run runs that GitHub doesn't list on the pool yet.", func(l *Load) int { return l.Reserved }},
		{"runner_router_pool_capacity", "Jobs the pool runs at once.", func(l *Load) int { return l.Capacity }},
	} {
		gauge(m.name, m.help+" Absent while the pool's load cannot be read.")
		for i, p := range r.cfg.Pools {
			if i < len(r.lastLoads) && r.lastLoads[i] != nil {
				fmt.Fprintf(w, "%s{pool=%q} %d\n", m.name, p.Name, m.val(r.lastLoads[i]))
			}
		}
	}
	gauge("runner_router_pool_online_runners", "Online runners with the pool's labels, for pools with countOnline. Absent until read once.")
	for i, p := range r.cfg.Pools {
		if n, ok := r.online[i]; ok {
			fmt.Fprintf(w, "runner_router_pool_online_runners{pool=%q} %d\n", p.Name, n)
		}
	}
	gauge("runner_router_pool_free_slots", "Capacity minus queued, running and reserved jobs (negative while jobs queue). Absent while the pool's load cannot be read.")
	for i, p := range r.cfg.Pools {
		if i < len(r.lastLoads) && r.lastLoads[i] != nil {
			fmt.Fprintf(w, "runner_router_pool_free_slots{pool=%q} %d\n", p.Name, r.lastLoads[i].Free())
		}
	}
	r.writeWaits(w)
	gauge("runner_router_pool_refused", "1 while GitHub refuses the pool's jobs (no minutes left, a billing problem): skipped until the next UTC month or until its variable is deleted.")
	for i, p := range r.cfg.Pools {
		fmt.Fprintf(w, "runner_router_pool_refused{pool=%q} %d\n", p.Name, b(r.decider.Refused(i)))
	}
	gauge("runner_router_min_free", "Free slots a pool needs to be picked.")
	fmt.Fprintf(w, "runner_router_min_free %d\n", r.cfg.Decide.MinFree)
	gauge("runner_router_pool_budget_used_seconds", "Budget spent today (this month with budgetCarryOver), for pools with a daily budget.")
	for i, p := range r.cfg.Pools {
		if p.DailyBudget > 0 {
			fmt.Fprintf(w, "runner_router_pool_budget_used_seconds{pool=%q} %.0f\n", p.Name, r.decider.BudgetUsed(i).Seconds())
		}
	}
	gauge("runner_router_pool_budget_seconds", "The pool's budget: daily, or with budgetCarryOver what the month allows up to today.")
	for i, p := range r.cfg.Pools {
		if p.DailyBudget > 0 {
			fmt.Fprintf(w, "runner_router_pool_budget_seconds{pool=%q} %.0f\n", p.Name, r.decider.BudgetLimit(i, r.lastTick).Seconds())
		}
	}
	fmt.Fprintf(w, "# HELP runner_router_switches_total Variable changes (repository scope: pick changes), by the pool switched to.\n# TYPE runner_router_switches_total counter\n")
	for _, p := range r.cfg.Pools {
		fmt.Fprintf(w, "runner_router_switches_total{to=%q} %d\n", p.Name, r.switches[p.Name])
	}
	fmt.Fprintf(w, "# HELP runner_router_errors_total Failed steps, by operation.\n# TYPE runner_router_errors_total counter\n")
	for _, op := range []string{"load", "variable", "reroute"} {
		fmt.Fprintf(w, "runner_router_errors_total{op=%q} %d\n", op, r.errorsByOp[op])
	}
	gauge("runner_router_reroute_enabled", "1 while stuck runs are re-routed (REROUTE).")
	fmt.Fprintf(w, "runner_router_reroute_enabled %d\n", b(r.cfg.Reroute.Enabled))
	for _, m := range []struct {
		name, help string
		val        int
	}{
		{"runner_router_reroute_decided_total", "Runs chosen for a re-route (dry runs included).", r.rr.nDecided},
		{"runner_router_reroute_cancelled_total", "Re-routed runs cancelled.", r.rr.nCancelled},
		{"runner_router_reroute_rerun_ok_total", "Re-routed runs re-run.", r.rr.nRerunOK},
		{"runner_router_reroute_rerun_failed_total", "Re-routed runs left cancelled after every re-run try failed.", r.rr.nRerunError},
		{"runner_router_reroute_skipped_started_total", "Re-routes dropped because the fresh re-read before the cancel showed the run started.", r.rr.nSkipped},
	} {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", m.name, m.help, m.name, m.name, m.val)
	}
	gauge("runner_router_reroute_pending_reruns", "Re-routed runs cancelled and not re-run yet.")
	fmt.Fprintf(w, "runner_router_reroute_pending_reruns %d\n", len(r.rr.pending))
	remaining, known, limited := r.gh.RateLimit()
	if known {
		gauge("runner_router_rate_limit_remaining", "GitHub API calls left before the rate limit resets (x-ratelimit-remaining of the last response).")
		fmt.Fprintf(w, "runner_router_rate_limit_remaining %d\n", remaining)
	}
	fmt.Fprintf(w, "# HELP runner_router_rate_limited_total GitHub rate-limit responses; each pauses every GitHub call.\n# TYPE runner_router_rate_limited_total counter\nrunner_router_rate_limited_total %d\n", limited)
	if !r.lastOK.IsZero() {
		gauge("runner_router_last_success_timestamp_seconds", "Last tick that read every pool's load.")
		fmt.Fprintf(w, "runner_router_last_success_timestamp_seconds %d\n", r.lastOK.Unix())
	}
}

// healthz is liveness: the loop is ticking. Failing reads show in the metrics, not here: a
// restart would not fix GitHub or the listener being unreachable.
func (r *Router) healthz(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	last := r.lastTick
	r.mu.Unlock()
	if last.IsZero() || time.Since(last) > 3*r.cfg.Poll+30*time.Second {
		http.Error(w, "loop stalled", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

// healthcheckURL is /healthz on the address LISTEN_ADDR binds, reached over loopback.
func healthcheckURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("LISTEN_ADDR %q: %w", listen, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

// healthcheck probes a running router's /healthz and exits 0 when it is healthy. The image has
// no shell or curl, so Docker and Swarm health checks run the binary itself.
func healthcheck() int {
	u, err := healthcheckURL(env("LISTEN_ADDR", ":8080"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(u)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, u, resp.Status)
		return 1
	}
	return 0
}

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	check := flag.Bool("healthcheck", false, "probe a running router's /healthz on LISTEN_ADDR and exit 0 when healthy")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *check {
		os.Exit(healthcheck())
	}
	// stderr keeps stdout pure JSON for log shippers.
	fmt.Fprintf(os.Stderr, "%s\n%s\n\n", banner, version)
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig()
	if err != nil {
		log.Error("configuration", "err", err)
		os.Exit(2)
	}
	h := &http.Client{Timeout: 15 * time.Second}
	ts, err := tokenSource(cfg, h)
	if err != nil {
		log.Error("credentials", "err", err)
		os.Exit(2)
	}
	gh := &GitHub{API: cfg.API, Org: cfg.Org, Tokens: ts, HTTP: h, Log: log}
	r := NewRouter(cfg, gh, h, log)

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", r.metrics)
	mux.HandleFunc("/healthz", r.healthz)
	srv := &http.Server{Addr: cfg.ListenAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
			os.Exit(1)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	names := make([]string, len(cfg.Pools))
	for i, p := range cfg.Pools {
		names[i] = p.Name
	}
	log.Info("runner-router started", "version", version, "org", cfg.Org, "variable", cfg.Variable, "scope", cfg.Scope,
		"pools", strings.Join(names, " -> "), "fail_safe", r.failSafe().Name, "min_free", cfg.Decide.MinFree,
		"reroute", cfg.Reroute.Enabled, "reroute_events", strings.Join(cfg.Reroute.Events, ","), "dry_run", cfg.DryRun)

	ticker := time.NewTicker(cfg.Poll)
	defer ticker.Stop()
	for {
		// The next tick starts a poll interval after this one ends; the timeout grows with the
		// stretched interval (many repositories).
		r.mu.Lock()
		tickTimeout := max(r.effPoll, 30*time.Second)
		r.mu.Unlock()
		if cfg.Reroute.Enabled {
			tickTimeout += cfg.Reroute.CancelWait
		}
		tickCtx, cancel := context.WithTimeout(ctx, tickTimeout)
		r.Tick(tickCtx)
		cancel()
		r.mu.Lock()
		ticker.Reset(r.effPoll)
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			r.Release(shutdown)
			_ = srv.Shutdown(shutdown)
			cancel()
			log.Info("runner-router stopped")
			return
		case <-ticker.C:
		}
	}
}
