package main

// Health checking without any tools in the image: the container's
// HEALTHCHECK runs this same binary with -health, which calls /health on the
// running exporter and exits 0 (healthy) or 1 (unhealthy).
//
// "Healthy" means the exporter is serving HTTP and its poll loop is still
// going. It does not depend on Octopus being reachable: restarting the
// container wouldn't fix an Octopus outage, and the exporter already keeps
// serving the last data it fetched. Octopus problems show in octopus_up and
// octopus_last_success_timestamp_seconds instead.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"octopus_iog_exporter/internal/version"
)

const healthPath = "/health"

type healthStatus struct {
	Status      string     `json:"status"` // "ok", "starting" or "stalled"
	Version     string     `json:"version"`
	LastPoll    *time.Time `json:"last_poll,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	OctopusUp   bool       `json:"octopus_up"`
}

// health reports whether the poll loop is alive. A poll finishes at least
// every interval plus its 2-minute timeout, so allowing twice the interval
// plus that timeout only fails if polling has genuinely stopped.
func (e *Exporter) health(now time.Time, interval time.Duration) (healthStatus, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	h := healthStatus{Version: version.String(), OctopusUp: e.up}
	if !e.lastPoll.IsZero() {
		t := e.lastPoll
		h.LastPoll = &t
	}
	if !e.lastSuccess.IsZero() {
		t := e.lastSuccess
		h.LastSuccess = &t
	}
	limit := 2*interval + 2*time.Minute
	switch {
	case e.lastPoll.IsZero() && now.Sub(e.started) <= limit:
		h.Status = "starting"
	case e.lastPoll.IsZero() || now.Sub(e.lastPoll) > limit:
		h.Status = "stalled"
		return h, false
	default:
		h.Status = "ok"
	}
	return h, true
}

func (e *Exporter) healthHandler(interval time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h, ok := e.health(e.now(), interval)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(h)
	}
}

// healthURL turns the listen address into a URL for /health on this host:
// ":9862" or "0.0.0.0:9862" become 127.0.0.1:9862.
func healthURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("listen address %q: %w", listen, err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + healthPath, nil
}

// runHealthCheck calls /health on the running exporter and returns the
// process exit code: 0 if healthy, 1 if not.
func runHealthCheck(listen string, timeout time.Duration) int {
	u, err := healthURL(listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	c := &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Get(u)
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "unhealthy: HTTP %d: %s", resp.StatusCode, body)
		return 1
	}
	fmt.Printf("%s", body)
	return 0
}
