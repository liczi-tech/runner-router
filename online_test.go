package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http/httptest"
	"strings"
	"testing"
)

// runner is one entry of GitHub's runner list.
func runner(status string, labels ...string) map[string]any {
	ls := []map[string]string{}
	for _, l := range labels {
		ls = append(ls, map[string]string{"name": l})
	}
	return map[string]any{"status": status, "labels": ls}
}

func (f *fakeGitHub) setRunners(fail bool, rs ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runners, f.runnersFail = rs, fail
}

// onlineRouter: two static runners in `servers`, counted online, then GitHub-hosted.
func onlineRouter(t *testing.T, f *fakeGitHub) *Router {
	t.Helper()
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	cfg := testRouterConfig(t, `[
		{"name":"servers","value":"[\"self-hosted\",\"linux\"]","capacity":2,"countOnline":true},
		{"name":"onprem-ci","value":"\"onprem-ci\"","capacity":6},
		{"name":"ubuntu-latest","value":"\"ubuntu-latest\"","capacity":20,"githubHosted":true}]`, "onprem-ci")
	cfg.Decide.MinFree = 1
	return NewRouter(cfg, &GitHub{API: srv.URL, Org: "Org", Tokens: StaticToken("x"), HTTP: srv.Client()}, srv.Client(), quietLog())
}

func TestCountOnlineRunners(t *testing.T) {
	f := &fakeGitHub{value: `"onprem-ci"`}
	r := onlineRouter(t, f)
	on, off := runner("online", "self-hosted", "Linux", "X64"), runner("offline", "self-hosted", "Linux", "X64")
	for _, s := range []struct {
		what     string
		fail     bool
		runners  []map[string]any
		capacity string
		pick     string
	}{
		{"the first read fails: the configured capacity", true, nil, "2", "servers"},
		{"both online", false, []map[string]any{on, on}, "2", "servers"},
		{"one offline", false, []map[string]any{on, off}, "1", "servers"},
		{"a failed read keeps the last count", true, nil, "1", "servers"},
		{"back online", false, []map[string]any{on, on}, "2", "servers"},
		{"more than capacity", false, []map[string]any{on, on, on}, "2", "servers"},
		{"not all of the pool's labels", false, []map[string]any{on, runner("online", "self-hosted", "macOS")}, "1", "servers"},
		{"none online", false, []map[string]any{off, off}, "0", "onprem-ci"},
	} {
		f.setRunners(s.fail, s.runners...)
		r.Tick(context.Background())
		wantMetrics(t, metricsBody(r), `runner_router_pool_capacity{pool="servers"} `+s.capacity, `runner_router_pool_capacity{pool="onprem-ci"} 6`)
		if pick(r) != s.pick {
			t.Fatalf("%s: want %s, got %s", s.what, s.pick, pick(r))
		}
	}
	body := metricsBody(r)
	wantMetrics(t, body, `runner_router_pool_online_runners{pool="servers"} 0`, `runner_router_errors_total{op="load"} 2`)
	if strings.Contains(body, `runner_router_pool_online_runners{pool="onprem-ci"}`) {
		t.Fatal("only pools with countOnline have the online metric")
	}
}

// 100 runners a page; a runner with the labels of two pools counts in both.
func TestCountOnlineReadsEveryPage(t *testing.T) {
	f := &fakeGitHub{value: `"onprem-ci"`}
	r := onlineRouter(t, f)
	r.cfg.Pools[1].CountOnline = true
	rs := make([]map[string]any, 100, 101)
	for i := range rs {
		rs[i] = runner("offline", "self-hosted", "linux")
	}
	f.setRunners(false, append(rs, runner("online", "self-hosted", "linux", "onprem-ci"))...)
	r.Tick(context.Background())
	wantMetrics(t, metricsBody(r), `runner_router_pool_online_runners{pool="servers"} 1`, `runner_router_pool_online_runners{pool="onprem-ci"} 1`)
}

// Without countOnline the router neither reads the runners nor asks for the permission. With it,
// an installation that hasn't granted the permission still gets a token for everything else.
func TestCountOnlineTokenPermission(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITHUB_APP_ID", "1")
	t.Setenv("GITHUB_APP_INSTALLATION_ID", "42")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	for _, c := range []struct {
		what                 string
		countOnline, granted bool
		want                 string
	}{
		{"off", false, true, ""},
		{"on", true, true, "read"},
		{"on, not granted", true, false, ""},
	} {
		f := &fakeGitHub{noRunnersAccess: !c.granted}
		srv := httptest.NewServer(f.handler(t))
		cfg := testRouterConfig(t, chainPools, "onprem-ci")
		cfg.API, cfg.Pools[1].CountOnline = srv.URL, c.countOnline
		ts, err := tokenSource(cfg, srv.Client())
		if err != nil {
			t.Fatal(err)
		}
		if tok, err := ts.Token(context.Background()); tok != "inst-token" || err != nil {
			t.Fatalf("%s: want a token, got %q %v", c.what, tok, err)
		}
		if got := f.tokenPerms["organization_self_hosted_runners"]; got != c.want || f.tokenPerms["actions"] != "read" {
			t.Errorf("%s: want the runners permission %q next to the others, got %v", c.what, c.want, f.tokenPerms)
		}
		srv.Close()
	}
}
