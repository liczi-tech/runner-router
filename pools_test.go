package main

import (
	"strings"
	"testing"
	"time"
)

// A three-pool chain: a borrowed host until its end date, an on-prem pool, GitHub-hosted.
const chainPools = `[
	{"name":"borrowed-ci","value":"\"borrowed-ci\"","capacity":10,"source":"github","until":"2027-01-31T00:00:00Z"},
	{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6},
	{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true,"dailyBudget":"4h"}
]`

func TestParsePoolsChain(t *testing.T) {
	pools, fs, err := parsePools(chainPools, "onprem-ci")
	if err != nil {
		t.Fatal(err)
	}
	if len(pools) != 3 || fs != 1 || githubHostedIndex(pools) != 2 {
		t.Fatalf("pools %+v fail-safe %d", pools, fs)
	}
	if !pools[0].Until.Equal(loanEnd) || pools[2].DailyBudget != 4*time.Hour || pools[1].Source != sourceGitHub {
		t.Fatalf("parsed %+v", pools)
	}
	if strings.Join(pools[1].Labels, ",") != "onprem-ci" {
		t.Fatalf("labels %v", pools[1].Labels)
	}
	// A bare date is 00:00 UTC that day.
	pools, _, err = parsePools(strings.Replace(chainPools, "2027-01-31T00:00:00Z", "2027-01-31", 1), "onprem-ci")
	if err != nil || !pools[0].Until.Equal(loanEnd) {
		t.Fatalf("bare date: %v %v", pools, err)
	}
	// How a budget counts: routing time by default, or running jobs; carry-over off by default.
	pools, _, err = parsePools(`[{"name":"a","value":"\"a\"","capacity":1},
		{"name":"b","value":"\"b\"","capacity":2,"githubHosted":true,"dailyBudget":"1h","budgetCounts":"jobs","budgetCarryOver":true}]`, "a")
	if err != nil || !pools[1].BudgetJobs || !pools[1].BudgetCarryOver {
		t.Fatalf("budgetCounts/budgetCarryOver: %+v %v", pools, err)
	}
	if r := decideRules(pools)[1]; !r.BudgetJobs || !r.BudgetCarryOver {
		t.Fatalf("the decider must get them: %+v", r)
	}
	if pools[0].BudgetJobs || pools[0].BudgetCarryOver {
		t.Fatalf("defaults: %+v", pools[0])
	}
	// The listener source with capacity 0 takes maxRunners.
	if _, _, err := parsePools(`[{"name":"a","value":"\"a\"","capacity":0,"source":"listener","listenerMetricsUrl":"http://x/metrics"},
		{"name":"b","value":"\"b\"","capacity":1}]`, "a"); err != nil {
		t.Fatal(err)
	}
}

func TestParsePoolsRefuses(t *testing.T) {
	ok := `{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6}`
	cases := map[string]struct{ pools, failSafe, want string }{
		"empty":                {``, "onprem-ci", "POOLS is required"},
		"not JSON":             {`{`, "onprem-ci", "POOLS:"},
		"one pool":             {`[` + ok + `]`, "onprem-ci", "at least two"},
		"unknown field":        {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"capcity":2}]`, "onprem-ci", "unknown field"},
		"trailing data":        {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1}] []`, "onprem-ci", "after the array"},
		"no name":              {`[` + ok + `,{"value":"\"b\"","capacity":1}]`, "onprem-ci", "name is required"},
		"duplicate name":       {`[` + ok + `,{"name":"onprem-ci","value":"\"b\"","capacity":1}]`, "onprem-ci", "name is used twice"},
		"duplicate value":      {`[` + ok + `,{"name":"b","value":"\"onprem-ci\"","capacity":1}]`, "onprem-ci", "used twice"},
		"same labels":          {`[` + ok + `,{"name":"b","value":"[\"ONPREM-ci\"]","capacity":1}]`, "onprem-ci", "used twice"},
		"bad value":            {`[` + ok + `,{"name":"b","value":"b","capacity":1}]`, "onprem-ci", "neither a JSON string"},
		"no capacity":          {`[` + ok + `,{"name":"b","value":"\"b\""}]`, "onprem-ci", "capacity is required"},
		"zero capacity":        {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":0}]`, "onprem-ci", "capacity must be above 0"},
		"negative capacity":    {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":-1,"source":"listener","listenerMetricsUrl":"u"}]`, "onprem-ci", "capacity must be above 0"},
		"bad source":           {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"source":"arc"}]`, "onprem-ci", "source must be"},
		"listener without url": {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"source":"listener"}]`, "onprem-ci", "listenerMetricsUrl is required"},
		"url without listener": {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"listenerMetricsUrl":"u"}]`, "onprem-ci", "only read with source listener"},
		"hosted on listener":   {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"githubHosted":true,"source":"listener","listenerMetricsUrl":"u"}]`, "onprem-ci", "measured on GitHub"},
		"two hosted": {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"githubHosted":true},{"name":"c","value":"\"c\"","capacity":1,"githubHosted":true}]`,
			"onprem-ci", "at most one pool may be githubHosted"},
		"bad until":          {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"until":"17.01.2027"}]`, "onprem-ci", "until:"},
		"bad budget":         {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"dailyBudget":"4 hours"}]`, "onprem-ci", "dailyBudget"},
		"zero budget":        {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"dailyBudget":"0s"}]`, "onprem-ci", "dailyBudget"},
		"bad budgetCounts":   {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"dailyBudget":"1h","budgetCounts":"minutes"}]`, "onprem-ci", "budgetCounts must be routing or jobs"},
		"counts no budget":   {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"budgetCounts":"jobs"}]`, "onprem-ci", "budgetCounts needs dailyBudget"},
		"carry no budget":    {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"budgetCarryOver":true}]`, "onprem-ci", "budgetCarryOver needs dailyBudget"},
		"countOnline hosted": {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"githubHosted":true,"countOnline":true}]`, "onprem-ci", "countOnline is for self-hosted runners"},
		"countOnline listener": {`[` + ok + `,{"name":"b","value":"\"b\"","capacity":1,"source":"listener","listenerMetricsUrl":"u","countOnline":true}]`, "onprem-ci",
			"countOnline needs source github"},
		"no fail-safe":      {chainPools, "", "FAIL_SAFE_POOL is required"},
		"unknown fail-safe": {chainPools, "onprem", "not a pool"},
		"fail-safe ends":    {chainPools, "borrowed-ci", "must not have until"},
		"fail-safe budget":  {chainPools, "ubuntu-latest", "must not have dailyBudget"},
		"quote in name":     {`[` + ok + `,{"name":"b\"","value":"\"b\"","capacity":1}]`, "onprem-ci", "must not contain quotes"},
	}
	for name, c := range cases {
		_, _, err := parsePools(c.pools, c.failSafe)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want an error containing %q, got %v", name, c.want, err)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("GITHUB_ORG", "Org")
	t.Setenv("POOLS", chainPools)
	t.Setenv("FAIL_SAFE_POOL", "onprem-ci")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.FailSafe != 1 || c.Decide.FailSafe != 1 || len(c.Decide.Pools) != 3 || c.Decide.StallAfter != 5*time.Minute ||
		c.Decide.BlindAfter != 5*time.Minute || c.Decide.MinFree != 2 || !c.Decide.Pools[0].Until.Equal(loanEnd) ||
		c.Poll != 15*time.Second {
		t.Fatalf("config %+v poll %s", c.Decide, c.Poll)
	}
	rr := c.Reroute
	if rr.Enabled || strings.Join(rr.Events, ",") != "pull_request" || rr.After != time.Minute || rr.PerPoll != 3 || rr.RerunTries != 3 {
		t.Fatalf("reroute defaults %+v", rr)
	}
}

func TestLoadConfigReroute(t *testing.T) {
	t.Setenv("GITHUB_ORG", "Org")
	t.Setenv("POOLS", chainPools)
	t.Setenv("FAIL_SAFE_POOL", "onprem-ci")
	t.Setenv("REROUTE", "true")
	t.Setenv("REROUTE_EVENTS", "pull_request, merge_group")
	t.Setenv("REROUTE_AFTER", "90s")
	t.Setenv("REROUTE_PER_POLL", "1")
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if rr := c.Reroute; !rr.Enabled || strings.Join(rr.Events, ",") != "pull_request,merge_group" || rr.After != 90*time.Second || rr.PerPoll != 1 {
		t.Fatalf("reroute %+v", rr)
	}
	if p := tokenPermissions(c); p["actions"] != "write" || p["organization_actions_variables"] != "write" || len(p) != 2 {
		t.Fatalf("REROUTE needs actions: write, got %v", p)
	}
	t.Setenv("REROUTE", "yes")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "REROUTE") {
		t.Fatalf("a bad REROUTE must be refused, got %v", err)
	}
	t.Setenv("REROUTE", "false")
	if c, err = loadConfig(); err != nil {
		t.Fatal(err)
	}
	if p := tokenPermissions(c); p["actions"] != "read" {
		t.Fatalf("without REROUTE the token must not ask for actions: write, got %v", p)
	}
	t.Setenv("MIN_FREE", "0")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "MIN_FREE") {
		t.Fatalf("MIN_FREE 0 must be refused, got %v", err)
	}
}
