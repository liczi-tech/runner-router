package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Variable writes per minute: GitHub allows 80 content-creating requests, all of which the
// reset on stop may use.
const (
	writesPerMinute     = 60
	stopWritesPerMinute = 80
)

// switchHold is how long a move back up the pool list waits after a switch: a switch costs one
// write per managed repository, so moves back up spend at most the hourly write budget. 0
// without a budget.
func switchHold(repos, writesPerHour int) time.Duration {
	if writesPerHour <= 0 {
		return 0
	}
	return time.Duration(repos) * time.Hour / time.Duration(writesPerHour)
}

// effectivePoll stretches the poll interval so a load pass, about 2 reads per repository and 1
// per active run, stays within readsPerMinute.
func effectivePoll(poll time.Duration, repos, runs, readsPerMinute int) time.Duration {
	if readsPerMinute <= 0 {
		return poll
	}
	return max(poll, time.Duration(2*repos+runs)*time.Minute/time.Duration(readsPerMinute))
}

// managedRepos is N, the writes one switch costs. Callers hold r.mu.
func (r *Router) managedRepos() int {
	if r.cfg.Scope == scopeRepository {
		return len(r.repoValues)
	}
	return 1
}

// takeWrite reserves one variable write at now, or reports that the budget has no room: 60 a
// minute and VARIABLE_WRITES_PER_HOUR, or on stop (hourly false) GitHub's 80 a minute. During a
// rate-limit pause nothing is reserved: the write could not go out.
func (r *Router) takeWrite(now time.Time, hourly bool) bool {
	if r.gh.Paused() {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cfg.WritesPerHour <= 0 {
		return true
	}
	r.writes = slices.DeleteFunc(r.writes, func(w time.Time) bool { return now.Sub(w) >= time.Hour })
	lastMinute := 0
	for _, w := range r.writes {
		if now.Sub(w) < time.Minute {
			lastMinute++
		}
	}
	if hourly && (lastMinute >= writesPerMinute || len(r.writes) >= r.cfg.WritesPerHour) ||
		!hourly && lastMinute >= stopWritesPerMinute {
		return false
	}
	r.writes = append(r.writes, now)
	return true
}

// managedRepositories reads the managed repositories, those that have the variable, with its value,
// and the refusals stored in them. While the current refusal lasts, a repository that holds it and
// can't be read keeps its last known value: that is no deletion.
func (r *Router) managedRepositories(ctx context.Context) (values, refusals map[string]string, err error) {
	all, err := r.gh.RepositoryVariables(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("managed repositories: %w", err)
	}
	r.mu.Lock()
	in, stored := r.refusedIn, r.refusals[r.refusedIn]
	r.mu.Unlock()
	values, refusals = map[string]string{}, map[string]string{}
	name := strings.ToUpper(r.cfg.Variable)
	for repo, vars := range all {
		v, managed := vars[name]
		if managed {
			values[repo] = v
		}
		if until, ok := vars[name+refusedSuffix]; ok && (managed || repo == in) {
			refusals[repo] = until
		}
	}
	if until, _ := time.Parse(time.RFC3339, stored); all[in] == nil && r.now().Before(until) {
		refusals[in] = stored
	}
	return values, refusals, nil
}

// adoptRepos reads every managed repository's value at start and starts on the pool most of
// them hold: a restart keeps charging that pool's budget. On a tie, or when none holds a pool's
// value, it starts on the fail-safe pool.
func (r *Router) adoptRepos(ctx context.Context) error {
	values, refusals, err := r.managedRepositories(ctx)
	if err != nil {
		return err
	}
	count := make([]int, len(r.cfg.Pools))
	for _, v := range values {
		if i := r.poolOf(v); i >= 0 {
			count[i]++
		}
	}
	start, best := r.cfg.FailSafe, 0
	for i, n := range count {
		switch {
		case n > best:
			start, best = i, n
		case n == best && n > 0:
			start = r.cfg.FailSafe // a tie
		}
	}
	r.mu.Lock()
	r.repoValues, r.knownAt, r.started = values, r.now(), true
	r.decider = NewDecider(r.cfg.Decide, start)
	r.mu.Unlock()
	r.readRefusals(r.now(), refusals)
	r.log.Info("adopted repository variables", "variable", r.cfg.Variable, "repos", strings.Join(slices.Sorted(maps.Keys(values)), ","),
		"pool", r.cfg.Pools[start].Name)
	return nil
}

// syncRepos re-reads the managed repositories every VARIABLE_REFRESH (opt-ins, opt-outs, hand
// edits) and writes the pick into every one that differs.
func (r *Router) syncRepos(ctx context.Context, now time.Time, pool, before int) {
	r.mu.Lock()
	knownAt := r.knownAt
	if pool != before {
		r.switches[r.cfg.Pools[pool].Name]++
	}
	r.mu.Unlock()
	if now.Sub(knownAt) >= r.cfg.VariableRefresh {
		if values, refusals, err := r.managedRepositories(ctx); err != nil {
			r.fail("variable", err)
		} else {
			r.readRefusals(now, refusals)
			r.mu.Lock()
			old := r.repoValues
			r.repoValues, r.knownAt = values, now
			r.mu.Unlock()
			for repo := range values {
				if _, ok := old[repo]; !ok {
					r.log.Info("repository opted in", "repo", repo)
				}
			}
			for repo := range old {
				if _, ok := values[repo]; !ok {
					r.log.Info("repository opted out", "repo", repo)
				}
			}
		}
	}
	r.syncRefusal(ctx, now) // before the switch, which can take the whole hour's write budget
	if left := r.writeRepos(ctx, now, r.cfg.Pools[pool], true); len(left) > 0 {
		r.log.Warn("repositories lag the pick", "pool", r.cfg.Pools[pool].Name, "repos", strings.Join(left, ","))
	}
}

// writeRepos writes p's value into every managed repository that holds another, repoParallelism
// at a time and within the write budget, and returns those it did not write. A failed or
// unbudgeted write is retried on the next call.
func (r *Router) writeRepos(ctx context.Context, now time.Time, p Pool, hourly bool) []string {
	r.mu.Lock()
	var todo []string
	for repo, v := range r.repoValues {
		if v != p.Value {
			todo = append(todo, repo)
		}
	}
	r.mu.Unlock()
	slices.Sort(todo)
	var (
		mu   sync.Mutex
		left []string
	)
	parallel(todo, func(repo string) {
		r.mu.Lock()
		from := r.repoValues[repo]
		r.mu.Unlock()
		switch {
		case r.cfg.DryRun:
			r.log.Info("dry run: would set variable", "repo", repo, "variable", r.cfg.Variable, "from", from, "to", p.Value)
		case !r.takeWrite(now, hourly):
			mu.Lock()
			left = append(left, repo)
			mu.Unlock()
			return
		default:
			if err := r.gh.SetRepoVariable(ctx, repo, r.cfg.Variable, p.Value); err != nil {
				r.fail("variable", fmt.Errorf("%s: %w", repo, err))
				mu.Lock()
				left = append(left, repo)
				mu.Unlock()
				return
			}
			r.log.Info("set variable", "repo", repo, "variable", r.cfg.Variable, "from", from, "to", p.Value, "pool", p.Name)
		}
		r.mu.Lock()
		r.repoValues[repo] = p.Value
		if !r.cfg.DryRun {
			r.nWrites++
		}
		r.mu.Unlock()
	})
	slices.Sort(left)
	return left
}

// releaseRepos sets every managed repository to the fail-safe pool on shutdown, within the
// grace period and GitHub's limits but not the hourly budget, and names those it could not.
func (r *Router) releaseRepos(ctx context.Context) {
	fs := r.failSafe()
	if left := r.writeRepos(ctx, r.now(), fs, false); len(left) > 0 {
		r.log.Error("shutdown: could not reset these repositories to the fail-safe pool: set them by hand",
			"variable", r.cfg.Variable, "value", fs.Value, "repos", strings.Join(left, ","))
		return
	}
	r.log.Info("shutdown: every managed repository reset to the fail-safe pool", "variable", r.cfg.Variable, "to", fs.Value)
}

// lagging counts the managed repositories whose value is not the pick's. Callers hold r.mu.
func (r *Router) lagging() int {
	want := r.cfg.Pools[r.decider.Current()].Value
	if r.cfg.Scope != scopeRepository {
		if r.started && r.known != want {
			return 1
		}
		return 0
	}
	n := 0
	for _, v := range r.repoValues {
		if v != want {
			n++
		}
	}
	return n
}
