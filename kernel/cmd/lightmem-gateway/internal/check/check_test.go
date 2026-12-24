package check

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func baseServer(t *testing.T, healthStatus string, readyCode int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if healthStatus == "degraded" {
			w.WriteHeader(503)
		}
		_, _ = w.Write([]byte(`{"status":"` + healthStatus + `","version":"v1","write_mode":"read_only","background_tasks":"disabled","data_identity":"pg:abc"}`))
	})
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"alive"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(readyCode)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return httptest.NewServer(mux)
}

func TestProbeReadOnlyHappyPath(t *testing.T) {
	up := baseServer(t, "ok", 200)
	defer up.Close()
	var methods []string
	// Ensure the probe only uses GET.
	up.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("probe used %s", r.Method)
		}
		methods = append(methods, r.Method)
		baseServerHandler(t, r, w)
	})
	res := Probe(context.Background(), strings.TrimPrefix(up.URL, "http://"), Options{})
	if !res.OK() {
		t.Fatalf("probe not OK: %+v", res)
	}
	if res.Version != "v1" || res.WriteMode != "read_only" || res.BackgroundTasks != "disabled" || res.DataIdentity != "pg:abc" {
		t.Fatalf("health fields not parsed: %+v", res)
	}
	if len(methods) != 3 {
		t.Fatalf("expected 3 GET probes, got %v", methods)
	}
}

func baseServerHandler(t *testing.T, r *http.Request, w http.ResponseWriter) {
	switch r.URL.Path {
	case "/healthz":
		_, _ = w.Write([]byte(`{"status":"ok","version":"v1","write_mode":"read_only","background_tasks":"disabled","data_identity":"pg:abc"}`))
	case "/livez":
		_, _ = w.Write([]byte(`{"status":"alive"}`))
	case "/readyz":
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	default:
		w.WriteHeader(404)
	}
}

func TestProbeNotReadyAndDegraded(t *testing.T) {
	up := baseServer(t, "ok", 503)
	defer up.Close()
	res := Probe(context.Background(), strings.TrimPrefix(up.URL, "http://"), Options{})
	if res.OK() {
		t.Fatalf("not-ready upstream must not be OK: %+v", res)
	}
	res.ReadyzOK = true // isolate healthz check
	up2 := baseServer(t, "degraded", 200)
	defer up2.Close()
	res2 := Probe(context.Background(), strings.TrimPrefix(up2.URL, "http://"), Options{})
	if res2.OK() || res2.HealthzOK {
		t.Fatalf("degraded healthz must not be OK: %+v", res2)
	}
}

func TestProbeRejectsRedirectWithoutFollowing(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
	}))
	defer target.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/x", http.StatusFound)
	}))
	defer up.Close()
	res := Probe(context.Background(), strings.TrimPrefix(up.URL, "http://"), Options{Timeout: time.Second})
	if res.OK() {
		t.Fatalf("redirect must not count as OK: %+v", res)
	}
	if !res.RedirectBlocked {
		t.Fatalf("expected RedirectBlocked: %+v", res)
	}
	if targetHits.Load() != 0 {
		t.Fatal("probe followed a redirect")
	}
}

func TestProbeRejectsNonLoopback(t *testing.T) {
	res := Probe(context.Background(), "10.0.0.8:8080", Options{})
	if res.OK() || res.Error == "" {
		t.Fatalf("non-loopback upstream must be rejected: %+v", res)
	}
}

func TestProbeSlowUpstreamTimesOut(t *testing.T) {
	block := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer func() { close(block); up.Close() }()
	start := time.Now()
	res := Probe(context.Background(), strings.TrimPrefix(up.URL, "http://"), Options{Timeout: 100 * time.Millisecond})
	if res.OK() {
		t.Fatalf("slow upstream must fail precheck: %+v", res)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("probe timeout not bounded: %s", time.Since(start))
	}
}
