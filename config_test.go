package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// POOLS_FILE carries the same JSON as POOLS, for Docker/Swarm configs and Kubernetes ConfigMaps.
func TestLoadConfigPoolsFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pools.json")
	if err := os.WriteFile(f, []byte(chainPools), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_ORG", "Org")
	t.Setenv("FAIL_SAFE_POOL", "onprem-ci")
	t.Setenv("POOLS_FILE", f)
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Pools) != 3 || c.Pools[c.FailSafe].Name != "onprem-ci" {
		t.Fatalf("pools from file: %+v", c.Pools)
	}

	t.Setenv("POOLS", chainPools)
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("POOLS and POOLS_FILE together must be refused, got %v", err)
	}

	t.Setenv("POOLS", "")
	t.Setenv("POOLS_FILE", filepath.Join(t.TempDir(), "missing.json"))
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "POOLS_FILE") {
		t.Fatalf("a missing POOLS_FILE must be refused, got %v", err)
	}
}

func TestTokenFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("ghp_example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITHUB_TOKEN_FILE", f)
	ts, err := tokenSource(Config{}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := ts.(StaticToken); !ok || string(st) != "ghp_example" {
		t.Fatalf("want the trimmed token from the file, got %#v", ts)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_TOKEN_FILE", empty)
	if _, err := tokenSource(Config{}, http.DefaultClient); err == nil {
		t.Fatal("an empty GITHUB_TOKEN_FILE must be refused")
	}
}

func TestHealthcheckURL(t *testing.T) {
	for listen, want := range map[string]string{
		":8080":          "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/healthz",
		"[::]:8080":      "http://127.0.0.1:8080/healthz",
		"127.0.0.1:1808": "http://127.0.0.1:1808/healthz",
		"10.0.0.5:8080":  "http://10.0.0.5:8080/healthz",
	} {
		got, err := healthcheckURL(listen)
		if err != nil || got != want {
			t.Errorf("%s: want %s, got %s %v", listen, want, got, err)
		}
	}
	if _, err := healthcheckURL("8080"); err == nil {
		t.Error("a LISTEN_ADDR without a port separator must be refused")
	}
}

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	t.Setenv("LISTEN_ADDR", strings.TrimPrefix(srv.URL, "http://"))
	if rc := healthcheck(); rc != 0 {
		t.Fatalf("healthy router: want 0, got %d", rc)
	}
	status = http.StatusServiceUnavailable
	if rc := healthcheck(); rc != 1 {
		t.Fatalf("stalled router: want 1, got %d", rc)
	}
}
