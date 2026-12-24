package jepaplugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newPluginTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	RegisterRoutes(mux)
	return mux
}

func doReq(t *testing.T, mux http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		switch v := body.(type) {
		case string:
			reader = bytes.NewReader([]byte(v))
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			reader = bytes.NewReader(raw)
		}
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestHandlersDisabled(t *testing.T) {
	Disable()
	mux := newPluginTestMux()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/plugins/jepa/health"},
		{http.MethodPost, "/plugins/jepa/embed"},
		{http.MethodPost, "/plugins/jepa/similarity"},
	} {
		rec := doReq(t, mux, tc.method, tc.path, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s disabled should be 404, got %d", tc.method, tc.path, rec.Code)
		}
		body := decodeBody(t, rec)
		if body["code"] != "jepa_disabled" {
			t.Fatalf("%s %s code=%v", tc.method, tc.path, body["code"])
		}
	}
}

func TestEnableRejectsInvalidConfig(t *testing.T) {
	Disable()
	if err := Enable(Config{Enabled: true, Endpoint: "ftp://bad", Timeout: time.Second}); err == nil {
		t.Fatalf("expected validation error")
	}
	if Enabled() {
		t.Fatalf("invalid config must not enable runtime")
	}
	if err := Enable(Config{Enabled: true, Endpoint: "http://127.0.0.1:1", Timeout: 0}); err == nil {
		t.Fatalf("expected timeout validation error")
	}
}

func TestHandlersHappyPath(t *testing.T) {
	f := &fakeJEPA{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	if err := Enable(Config{Enabled: true, Endpoint: srv.URL, Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer Disable()
	if !Enabled() {
		t.Fatalf("Enabled() should be true")
	}
	mux := newPluginTestMux()

	// health
	rec := doReq(t, mux, http.MethodGet, "/plugins/jepa/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health code=%d body=%s", rec.Code, rec.Body.String())
	}
	health := decodeBody(t, rec)
	if health["status"] != "ok" || health["embed_dim"].(float64) != 384 || health["model"] != "lejepa-vits16-pretrain-in1k-f16" || health["backend"] != "CPU" {
		t.Fatalf("health body=%v", health)
	}

	// embed by path
	img := filepath.Join(t.TempDir(), "a.png")
	data := []byte{0x89, 'P', 'N', 'G', 0x00, 0xfe}
	if err := os.WriteFile(img, data, 0o600); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"path": img})
	if rec.Code != http.StatusOK {
		t.Fatalf("embed path code=%d body=%s", rec.Code, rec.Body.String())
	}
	emb := decodeBody(t, rec)
	if emb["dimension"].(float64) != 384 || emb["encoding"] != "array" {
		t.Fatalf("embed body=%v", emb)
	}
	vec, ok := emb["embedding"].([]any)
	if !ok || len(vec) != 384 {
		t.Fatalf("embedding should be 384-array, got %T len=%v", emb["embedding"], len(vec))
	}
	if f.lastB64 != base64.StdEncoding.EncodeToString(data) {
		t.Fatalf("upstream b64 mismatch")
	}

	// embed by base64
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"base64": " " + base64.StdEncoding.EncodeToString(data) + "\n"})
	if rec.Code != http.StatusOK {
		t.Fatalf("embed base64 code=%d body=%s", rec.Code, rec.Body.String())
	}

	// similarity (same file → same vector → 1.0)
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/similarity", map[string]any{"path_a": img, "path_b": img})
	if rec.Code != http.StatusOK {
		t.Fatalf("similarity code=%d body=%s", rec.Code, rec.Body.String())
	}
	sim := decodeBody(t, rec)
	if sim["similarity"].(float64) != 1 || sim["range"] != "0..1" || sim["metric"] != "cosine" {
		t.Fatalf("similarity body=%v", sim)
	}
}

func TestHandlersValidationErrors(t *testing.T) {
	f := &fakeJEPA{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	if err := Enable(Config{Enabled: true, Endpoint: srv.URL, Timeout: 2 * time.Second}); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	defer Disable()
	mux := newPluginTestMux()

	rec := doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", "{not-json")
	if rec.Code != http.StatusBadRequest || decodeBody(t, rec)["code"] != "jepa_bad_request" {
		t.Fatalf("bad json code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{})
	if rec.Code != http.StatusUnprocessableEntity || decodeBody(t, rec)["code"] != string(ErrValidation) {
		t.Fatalf("neither code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"path": "a", "base64": "AAAA"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("both code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"path": "/tmp/definitely-not-exists-jepa.png"})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "不存在") {
		t.Fatalf("missing file code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"base64": "!!!"})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "base64 非法") {
		t.Fatalf("bad base64 code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/similarity", map[string]any{"path_a": "a", "path_b": ""})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "path_b") {
		t.Fatalf("similarity missing b code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/similarity", "{")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("similarity bad json code=%d", rec.Code)
	}
	rec = doReq(t, mux, http.MethodGet, "/plugins/jepa/embed", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method code=%d want 405", rec.Code)
	}
	rec = doReq(t, mux, http.MethodGet, "/plugins/jepa/nope", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route code=%d want 404", rec.Code)
	}
}

func TestHandlersUpstreamErrorMapping(t *testing.T) {
	t.Run("upstream non-2xx", func(t *testing.T) {
		f := &fakeJEPA{healthStatus: 500, healthBody: "boom", embedStatus: 500, embedBody: []byte("boom")}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		_ = Enable(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		defer Disable()
		mux := newPluginTestMux()
		rec := doReq(t, mux, http.MethodGet, "/plugins/jepa/health", nil)
		if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["code"] != string(ErrNon2xx) {
			t.Fatalf("health non2xx code=%d body=%s", rec.Code, rec.Body.String())
		}
		img := filepath.Join(t.TempDir(), "a.png")
		_ = os.WriteFile(img, []byte{1, 2, 3}, 0o600)
		rec = doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"path": img})
		if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["code"] != string(ErrNon2xx) {
			t.Fatalf("embed non2xx code=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("dimension mismatch", func(t *testing.T) {
		f := &fakeJEPA{embedBody: embedResponse(t, []float32{1, 2})}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		_ = Enable(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		defer Disable()
		mux := newPluginTestMux()
		img := filepath.Join(t.TempDir(), "a.png")
		_ = os.WriteFile(img, []byte{1, 2, 3}, 0o600)
		rec := doReq(t, mux, http.MethodPost, "/plugins/jepa/embed", map[string]any{"path": img})
		if rec.Code != http.StatusBadGateway || decodeBody(t, rec)["code"] != string(ErrDimension) {
			t.Fatalf("dimension code=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := dead.URL
		dead.Close()
		_ = Enable(Config{Enabled: true, Endpoint: url, Timeout: 500 * time.Millisecond})
		defer Disable()
		mux := newPluginTestMux()
		rec := doReq(t, mux, http.MethodGet, "/plugins/jepa/health", nil)
		if rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["code"] != string(ErrUnreachable) {
			t.Fatalf("unreachable code=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("timeout", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		defer slow.Close()
		_ = Enable(Config{Enabled: true, Endpoint: slow.URL, Timeout: 25 * time.Millisecond})
		defer Disable()
		mux := newPluginTestMux()
		rec := doReq(t, mux, http.MethodGet, "/plugins/jepa/health", nil)
		if rec.Code != http.StatusGatewayTimeout || decodeBody(t, rec)["code"] != string(ErrTimeout) {
			t.Fatalf("timeout code=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}
