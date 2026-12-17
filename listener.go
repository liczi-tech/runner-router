package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// ListenerStats are the ARC listener gauges the router reads (cmd/ghalistener/metrics in
// actions-runner-controller): jobs assigned to the scale set, and its maxRunners.
type ListenerStats struct {
	AssignedJobs int
	RunningJobs  int
	BusyRunners  int
	MaxRunners   int
}

// ParseListenerMetrics reads the Prometheus text exposition of one listener. Each gauge is
// summed over its series; a listener serves one scale set, so in practice there is one.
func ParseListenerMetrics(r io.Reader) (ListenerStats, error) {
	want := map[string]*int{}
	var s ListenerStats
	want["gha_assigned_jobs"] = &s.AssignedJobs
	want["gha_running_jobs"] = &s.RunningJobs
	want["gha_busy_runners"] = &s.BusyRunners
	want["gha_max_runners"] = &s.MaxRunners
	seen := map[string]bool{}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name := line
		if i := strings.IndexAny(line, "{ "); i >= 0 {
			name = line[:i]
		}
		dst, ok := want[name]
		if !ok {
			continue
		}
		rest := line[len(name):]
		if strings.HasPrefix(rest, "{") {
			end := strings.LastIndex(rest, "}")
			if end < 0 {
				return s, fmt.Errorf("malformed line %q", line)
			}
			rest = rest[end+1:]
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return s, fmt.Errorf("no value in %q", line)
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			return s, fmt.Errorf("value in %q: %w", line, err)
		}
		*dst += int(v)
		seen[name] = true
	}
	if err := sc.Err(); err != nil {
		return s, err
	}
	for _, n := range []string{"gha_assigned_jobs", "gha_max_runners"} {
		if !seen[n] {
			return s, fmt.Errorf("listener metrics lack %s (listener metrics enabled on the controller?)", n)
		}
	}
	return s, nil
}

func ScrapeListener(ctx context.Context, c *http.Client, url string) (ListenerStats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ListenerStats{}, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return ListenerStats{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ListenerStats{}, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return ParseListenerMetrics(io.LimitReader(resp.Body, 4<<20))
}
