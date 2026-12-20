package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthURL(t *testing.T) {
	for in, want := range map[string]string{
		":9862":          "http://127.0.0.1:9862/health",
		"0.0.0.0:9862":   "http://127.0.0.1:9862/health",
		"[::]:9862":      "http://[::1]:9862/health",
		"10.1.2.3:9000":  "http://10.1.2.3:9000/health",
		"localhost:9862": "http://localhost:9862/health",
	} {
		got, err := healthURL(in)
		if err != nil || got != want {
			t.Errorf("healthURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := healthURL("9862"); err == nil {
		t.Error("healthURL without a port separator should fail")
	}
}

func TestHealthStates(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	defer f.Close()
	exp := newTestExporter(f, false)
	now := at(17, 14, 30)
	exp.now = func() time.Time { return now }
	exp.started = now
	const interval = 5 * time.Minute

	if h, ok := exp.health(now.Add(time.Minute), interval); !ok || h.Status != "starting" {
		t.Errorf("before first poll: %+v %v, want starting/healthy", h, ok)
	}
	if h, ok := exp.health(now.Add(13*time.Minute), interval); ok || h.Status != "stalled" {
		t.Errorf("no poll after 13m: %+v %v, want stalled/unhealthy", h, ok)
	}

	exp.Poll(context.Background())
	if h, ok := exp.health(now.Add(11*time.Minute), interval); !ok || h.Status != "ok" || !h.OctopusUp {
		t.Errorf("after poll: %+v %v, want ok/healthy", h, ok)
	}
	if _, ok := exp.health(now.Add(13*time.Minute), interval); ok {
		t.Error("13m after the last poll should be unhealthy")
	}

	// Octopus failing doesn't make the container unhealthy.
	f.Close()
	exp.Poll(context.Background())
	if h, ok := exp.health(now.Add(time.Minute), interval); !ok || h.OctopusUp {
		t.Errorf("Octopus down: %+v %v, want healthy with octopus_up false", h, ok)
	}
}

func TestRunHealthCheck(t *testing.T) {
	f := newFakeOctopus(t, iogTariff)
	defer f.Close()
	exp := newTestExporter(f, false)
	exp.Poll(context.Background())

	mux := http.NewServeMux()
	stalled := false
	mux.HandleFunc(healthPath, func(w http.ResponseWriter, r *http.Request) {
		if stalled {
			exp.mu.Lock()
			exp.lastPoll = time.Now().Add(-time.Hour)
			exp.mu.Unlock()
		}
		exp.healthHandler(5*time.Minute)(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	listen := strings.TrimPrefix(srv.URL, "http://")

	if code := runHealthCheck(listen, 2*time.Second); code != 0 {
		t.Errorf("healthy server: exit %d, want 0", code)
	}
	stalled = true
	if code := runHealthCheck(listen, 2*time.Second); code != 1 {
		t.Errorf("stalled: exit %d, want 1", code)
	}

	// Nothing listening.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	if code := runHealthCheck(addr, 2*time.Second); code != 1 {
		t.Errorf("nothing listening: exit %d, want 1", code)
	}
}
