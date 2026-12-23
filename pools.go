package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	sourceGitHub   = "github"
	sourceListener = "listener"
)

// Pool is one entry of the ordered pool list (POOLS), most preferred first.
type Pool struct {
	// Name labels the pool in logs and metrics (borrowed-ci, onprem-ci, ubuntu-latest).
	Name string
	// Value is the variable's exact value for this pool, JSON as fromJSON reads it.
	Value  string
	Labels []string
	// Capacity is how many jobs the pool runs at once. With the listener source, 0 takes the
	// listener's maxRunners.
	Capacity int
	// CountOnline caps Capacity at the organization's online runners that carry all of Labels.
	CountOnline bool
	// Source of the load: github (the managed repositories' active jobs, REST) or listener
	// (one ARC listener's metrics).
	Source             string
	ListenerMetricsURL string
	// GitHubHosted pools count every active job that targets no self-hosted pool.
	GitHubHosted bool
	Until        time.Time
	DailyBudget  time.Duration
	// BudgetJobs: the budget counts running jobs x time (budgetCounts jobs), not routing time.
	BudgetJobs      bool
	BudgetCarryOver bool
}

// poolJSON is one POOLS entry as written in the configuration.
type poolJSON struct {
	Name               string `json:"name"`
	Value              string `json:"value"`
	Capacity           *int   `json:"capacity"`
	CountOnline        bool   `json:"countOnline"`
	Source             string `json:"source"`
	ListenerMetricsURL string `json:"listenerMetricsUrl"`
	GitHubHosted       bool   `json:"githubHosted"`
	Until              string `json:"until"`
	DailyBudget        string `json:"dailyBudget"`
	BudgetCounts       string `json:"budgetCounts"`
	BudgetCarryOver    bool   `json:"budgetCarryOver"`
}

// parseUntil reads an RFC 3339 date-time, or a bare date meaning 00:00 UTC that day.
func parseUntil(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is neither an RFC 3339 date-time nor a date (2006-01-02)", s)
}

// parsePools reads POOLS and FAIL_SAFE_POOL and refuses anything ambiguous: the router writes
// an org-wide setting, so a typo must stop it at start, not route runs somewhere odd.
func parsePools(raw, failSafe string) ([]Pool, int, error) {
	var errs []string
	if strings.TrimSpace(raw) == "" {
		return nil, -1, errors.New("POOLS is required: a JSON array of pools, most preferred first")
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var in []poolJSON
	if err := dec.Decode(&in); err != nil {
		return nil, -1, fmt.Errorf("POOLS: %w", err)
	}
	if dec.More() {
		return nil, -1, errors.New("POOLS: data after the array")
	}
	if len(in) < 2 {
		errs = append(errs, "POOLS needs at least two pools")
	}
	names, values, labelSets := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var pools []Pool
	githubHosted := 0
	for n, pj := range in {
		where := fmt.Sprintf("POOLS[%d]", n)
		if pj.Name != "" {
			where = fmt.Sprintf("POOLS[%d] (%s)", n, pj.Name)
		}
		bad := func(format string, a ...any) { errs = append(errs, where+": "+fmt.Sprintf(format, a...)) }
		p := Pool{Name: pj.Name, Value: pj.Value, Source: pj.Source, ListenerMetricsURL: pj.ListenerMetricsURL, GitHubHosted: pj.GitHubHosted,
			CountOnline: pj.CountOnline}
		if p.Source == "" {
			p.Source = sourceGitHub
		}
		switch {
		case p.Name == "":
			bad("name is required")
		case strings.ContainsAny(p.Name, "\"\\\n"):
			bad("name must not contain quotes, backslashes or newlines (it is a metrics label)")
		case names[p.Name]:
			bad("name is used twice")
		}
		names[p.Name] = true
		labels, err := runsOnLabels(p.Value)
		if err != nil {
			bad("value: %v", err)
		}
		p.Labels = labels
		// `"onprem-ci"` and `["onprem-ci"]` differ as text but send runs to the same runners.
		set := labelSet(labels)
		if values[p.Value] || (labels != nil && labelSets[set]) {
			bad("value %s is used twice", p.Value)
		}
		values[p.Value], labelSets[set] = true, true
		switch p.Source {
		case sourceGitHub:
			if p.ListenerMetricsURL != "" {
				bad("listenerMetricsUrl is only read with source listener")
			}
		case sourceListener:
			if p.ListenerMetricsURL == "" {
				bad("listenerMetricsUrl is required with source listener")
			}
			if p.GitHubHosted {
				bad("a githubHosted pool is measured on GitHub (source github)")
			}
		default:
			bad("source must be github or listener, got %q", p.Source)
		}
		switch {
		case pj.Capacity == nil:
			bad("capacity is required")
		case *pj.Capacity < 0, *pj.Capacity == 0 && p.Source != sourceListener:
			bad("capacity must be above 0 (0 = maxRunners only with source listener)")
		default:
			p.Capacity = *pj.Capacity
		}
		if p.CountOnline && p.GitHubHosted {
			bad("countOnline is for self-hosted runners, not a githubHosted pool")
		}
		if p.CountOnline && p.Source == sourceListener {
			bad("countOnline needs source github")
		}
		if p.GitHubHosted {
			githubHosted++
		}
		if pj.Until != "" {
			if p.Until, err = parseUntil(pj.Until); err != nil {
				bad("until: %v", err)
			}
		}
		if pj.DailyBudget != "" {
			if p.DailyBudget, err = time.ParseDuration(pj.DailyBudget); err != nil || p.DailyBudget <= 0 {
				bad("dailyBudget: %q is not a positive duration", pj.DailyBudget)
			}
		}
		switch {
		case pj.BudgetCounts != "" && pj.BudgetCounts != "routing" && pj.BudgetCounts != "jobs":
			bad("budgetCounts must be routing or jobs, got %q", pj.BudgetCounts)
		case pj.BudgetCounts != "" && pj.DailyBudget == "":
			bad("budgetCounts needs dailyBudget")
		case pj.BudgetCarryOver && pj.DailyBudget == "":
			bad("budgetCarryOver needs dailyBudget")
		}
		p.BudgetJobs, p.BudgetCarryOver = pj.BudgetCounts == "jobs", pj.BudgetCarryOver
		pools = append(pools, p)
	}
	// Two GitHub-hosted pools would both claim every job that targets no self-hosted pool.
	if githubHosted > 1 {
		errs = append(errs, "POOLS: at most one pool may be githubHosted")
	}
	fs := -1
	for i, p := range pools {
		if p.Name == failSafe {
			fs = i
		}
	}
	switch {
	case failSafe == "":
		errs = append(errs, "FAIL_SAFE_POOL is required: the pool's name")
	case fs < 0:
		errs = append(errs, fmt.Sprintf("FAIL_SAFE_POOL %q is not a pool in POOLS", failSafe))
	case !pools[fs].Until.IsZero():
		// a stopped or blind router must never leave runs on a pool that ends.
		errs = append(errs, fmt.Sprintf("FAIL_SAFE_POOL %q must not have until", failSafe))
	case pools[fs].DailyBudget > 0:
		errs = append(errs, fmt.Sprintf("FAIL_SAFE_POOL %q must not have dailyBudget: the router falls back to it when a budget is spent", failSafe))
	}
	if len(errs) > 0 {
		return nil, -1, errors.New(strings.Join(errs, "; "))
	}
	return pools, fs, nil
}

// labelSet is a label list's identity: order and case do not matter to GitHub.
func labelSet(labels []string) string {
	l := make([]string, len(labels))
	for i, s := range labels {
		l[i] = strings.ToLower(s)
	}
	slices.Sort(l)
	return strings.Join(slices.Compact(l), "\x00")
}

// githubHostedIndex is the GitHub-hosted pool's index, -1 when there is none.
func githubHostedIndex(pools []Pool) int {
	for i, p := range pools {
		if p.GitHubHosted {
			return i
		}
	}
	return -1
}

// countsOnline reports whether any pool counts its online runners.
func countsOnline(pools []Pool) bool {
	return slices.ContainsFunc(pools, func(p Pool) bool { return p.CountOnline })
}

func decideRules(pools []Pool) []PoolRule {
	rules := make([]PoolRule, len(pools))
	for i, p := range pools {
		rules[i] = PoolRule{Name: p.Name, Until: p.Until, DailyBudget: p.DailyBudget, BudgetJobs: p.BudgetJobs, BudgetCarryOver: p.BudgetCarryOver}
	}
	return rules
}
