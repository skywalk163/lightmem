package jepaplugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func vecMain(idx int, val float32) []float32 {
	v := make([]float32, EmbeddingDim)
	v[idx] = val
	return v
}

func vecSeq() []float32 {
	v := make([]float32, EmbeddingDim)
	for i := 0; i < 8; i++ {
		v[i] = float32(i + 1)
	}
	return v
}

func embedResponse(t *testing.T, vec []float32) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"object": "list",
		"data": []any{map[string]any{
			"object":    "embedding",
			"index":     0,
			"dim":       len(vec),
			"embedding": vec,
		}},
		"model": "lejepa-vits16-pretrain-in1k-f16",
	})
	if err != nil {
		t.Fatalf("marshal embed response: %v", err)
	}
	return raw
}

type fakeJEPA struct {
	healthStatus int
	healthBody   string
	embedStatus  int
	embedBody    []byte
	lastB64      string
	lastHealth   string
	lastEmbed    string
}

func (f *fakeJEPA) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		f.lastHealth = r.Method + " " + r.URL.Path
		status := f.healthStatus
		if status == 0 {
			status = http.StatusOK
		}
		body := f.healthBody
		if body == "" {
			body = `{"status":"ok","model":"lejepa-vits16-pretrain-in1k-f16","embed_dim":384,"backend":"CPU"}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		f.lastEmbed = r.Method + " " + r.URL.Path
		var req struct {
			Input struct {
				B64 string `json:"b64"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode embed request: %v", err)
		}
		f.lastB64 = req.Input.B64
		status := f.embedStatus
		if status == 0 {
			status = http.StatusOK
		}
		body := f.embedBody
		if body == nil {
			body = embedResponse(t, vecSeq())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
	return mux
}

func TestHealthOK(t *testing.T) {
	f := &fakeJEPA{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: srv.URL + "/", Timeout: 2 * time.Second})
	h, err := c.Health(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if h.Status != "ok" || h.Model != "lejepa-vits16-pretrain-in1k-f16" || h.EmbedDim != 384 || h.Backend != "CPU" {
		t.Fatalf("unexpected health: %+v", h)
	}
	if f.lastHealth != "GET /health" {
		t.Fatalf("request=%q", f.lastHealth)
	}
}

func TestHealthErrors(t *testing.T) {
	t.Run("non-2xx", func(t *testing.T) {
		f := &fakeJEPA{healthStatus: 503, healthBody: "unavailable"}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrNon2xx {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
		var je *Error
		if !errors.As(err, &je) || je.Status != 503 {
			t.Fatalf("status not preserved: %+v", err)
		}
		if !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("message=%q", err.Error())
		}
	})
	t.Run("bad json", func(t *testing.T) {
		f := &fakeJEPA{healthBody: "not-json"}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrBadResponse || !strings.Contains(err.Error(), "合法 JSON") {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
	t.Run("missing status", func(t *testing.T) {
		f := &fakeJEPA{healthBody: `{"model":"x"}`}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrBadResponse || !strings.Contains(err.Error(), "status") {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
	t.Run("top-level array", func(t *testing.T) {
		f := &fakeJEPA{healthBody: `[1,2]`}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrBadResponse {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
}

func TestEmbedFileAndBase64(t *testing.T) {
	f := &fakeJEPA{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: 2 * time.Second})

	img := filepath.Join(t.TempDir(), "a.png")
	data := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0xfe, 0xff}
	if err := os.WriteFile(img, data, 0o600); err != nil {
		t.Fatalf("write img: %v", err)
	}
	res, err := c.EmbedFile(context.Background(), img)
	if err != nil {
		t.Fatalf("EmbedFile: %v", err)
	}
	if res.Dimension != 384 || len(res.Vector) != 384 {
		t.Fatalf("dimension=%d len=%d", res.Dimension, len(res.Vector))
	}
	for i := 0; i < 8; i++ {
		if res.Vector[i] != float32(i+1) {
			t.Fatalf("vec[%d]=%v want %d", i, res.Vector[i], i+1)
		}
	}
	wantB64 := base64.StdEncoding.EncodeToString(data)
	if f.lastB64 != wantB64 {
		t.Fatalf("b64 mismatch: got %q want %q", f.lastB64, wantB64)
	}
	if f.lastEmbed != "POST /v1/embeddings" {
		t.Fatalf("request=%q", f.lastEmbed)
	}

	res2, err := c.EmbedBase64(context.Background(), " "+wantB64+"\n")
	if err != nil {
		t.Fatalf("EmbedBase64: %v", err)
	}
	if res2.Dimension != 384 {
		t.Fatalf("dimension=%d", res2.Dimension)
	}
}

func TestEmbedDimensionMismatch(t *testing.T) {
	f := &fakeJEPA{embedBody: embedResponse(t, []float32{1, 2, 3})}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
	_, err := c.EmbedBase64(context.Background(), "AAAA")
	if KindOf(err) != ErrDimension {
		t.Fatalf("kind=%q err=%v", KindOf(err), err)
	}
	if !strings.Contains(err.Error(), "期望 384") || !strings.Contains(err.Error(), "实际 3") {
		t.Fatalf("message=%q", err.Error())
	}
}

func TestEmbedBadShapeAndNon2xx(t *testing.T) {
	t.Run("missing data", func(t *testing.T) {
		f := &fakeJEPA{embedBody: []byte(`{"data":[]}`)}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		_, err := c.EmbedBase64(context.Background(), "AAAA")
		if KindOf(err) != ErrBadResponse || !strings.Contains(err.Error(), "data[0].embedding") {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
	t.Run("upstream 500", func(t *testing.T) {
		f := &fakeJEPA{embedStatus: 500, embedBody: []byte("boom")}
		srv := httptest.NewServer(f.handler(t))
		defer srv.Close()
		c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: time.Second})
		_, err := c.EmbedBase64(context.Background(), "AAAA")
		if KindOf(err) != ErrNon2xx || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
	t.Run("empty base64", func(t *testing.T) {
		c := NewClient(Config{Enabled: true, Endpoint: "http://127.0.0.1:1", Timeout: time.Second})
		_, err := c.EmbedBase64(context.Background(), "   ")
		if KindOf(err) != ErrValidation {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
}

func TestEmbedFileValidation(t *testing.T) {
	c := NewClient(Config{Enabled: true, Endpoint: "http://127.0.0.1:1", Timeout: time.Second})
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.png")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
		want string
	}{
		{"empty path", "   ", "不能为空"},
		{"missing", filepath.Join(dir, "nope.png"), "不存在"},
		{"directory", dir, "不是普通文件"},
		{"empty file", empty, "为空"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.EmbedFile(context.Background(), tc.path)
			if KindOf(err) != ErrValidation {
				t.Fatalf("kind=%q err=%v", KindOf(err), err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("message=%q want contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestNormalizeBase64(t *testing.T) {
	clean, err := NormalizeBase64(" QUJD \n\t")
	if err != nil || clean != "QUJD" {
		t.Fatalf("clean=%q err=%v", clean, err)
	}
	if _, err := NormalizeBase64("  "); KindOf(err) != ErrValidation {
		t.Fatalf("empty kind=%q err=%v", KindOf(err), err)
	}
	if _, err := NormalizeBase64("not-base64!!!"); KindOf(err) != ErrValidation || !strings.Contains(err.Error(), "非法") {
		t.Fatalf("invalid kind=%q err=%v", KindOf(err), err)
	}
}

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestErrorClassificationWithInjectedDoer(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		c := NewClientWithDoer(Config{Enabled: true, Endpoint: "http://jepa.test", Timeout: time.Second},
			doerFunc(func(*http.Request) (*http.Response, error) { return nil, timeoutErr{} }))
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrTimeout || !strings.Contains(err.Error(), "超时") {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
	t.Run("context deadline", func(t *testing.T) {
		c := NewClientWithDoer(Config{Enabled: true, Endpoint: "http://jepa.test", Timeout: time.Second},
			doerFunc(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }))
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrTimeout {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		c := NewClientWithDoer(Config{Enabled: true, Endpoint: "http://jepa.test", Timeout: time.Second},
			doerFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("dial tcp: connection refused") }))
		_, err := c.Health(context.Background())
		if KindOf(err) != ErrUnreachable || !strings.Contains(err.Error(), "不可达") {
			t.Fatalf("kind=%q err=%v", KindOf(err), err)
		}
	})
}

func TestTimeoutAgainstSlowServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: 25 * time.Millisecond})
	_, err := c.Health(context.Background())
	if KindOf(err) != ErrTimeout {
		t.Fatalf("kind=%q err=%v", KindOf(err), err)
	}
}

func TestUnreachableClosedServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: url, Timeout: 500 * time.Millisecond})
	_, err := c.Health(context.Background())
	if KindOf(err) != ErrUnreachable {
		t.Fatalf("kind=%q err=%v", KindOf(err), err)
	}
}

func TestOversizedResponseRejected(t *testing.T) {
	f := &fakeJEPA{healthBody: `{"status":"` + strings.Repeat("a", maxResponseBytes+10) + `"}`}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: 5 * time.Second})
	_, err := c.Health(context.Background())
	if KindOf(err) != ErrBadResponse || !strings.Contains(err.Error(), "过大") {
		t.Fatalf("kind=%q err=%v", KindOf(err), err)
	}
}

func TestSimilarity(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	b := filepath.Join(dir, "b.bin")
	// 首字节 1 → vecA；首字节 2 → vecB；其他 → 顺序向量
	if err := os.WriteFile(a, []byte{1, 0, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte{2, 0, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input struct {
				B64 string `json:"b64"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		raw, _ := base64.StdEncoding.DecodeString(req.Input.B64)
		var vec []float32
		switch {
		case len(raw) > 0 && raw[0] == 1:
			vec = vecMain(0, 1)
		case len(raw) > 0 && raw[0] == 2:
			vec = vecMain(1, 1)
		default:
			vec = vecSeq()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(embedResponse(t, vec))
	}))
	defer srv.Close()
	c := NewClient(Config{Enabled: true, Endpoint: srv.URL, Timeout: 2 * time.Second})

	same, err := c.Similarity(context.Background(), a, a)
	if err != nil {
		t.Fatalf("same similarity: %v", err)
	}
	if math.Abs(same-1.0) > 1e-6 {
		t.Fatalf("same=%v want 1", same)
	}
	orth, err := c.Similarity(context.Background(), a, b)
	if err != nil {
		t.Fatalf("orth similarity: %v", err)
	}
	if orth != 0 {
		t.Fatalf("orth=%v want 0", orth)
	}
	_, err = c.Similarity(context.Background(), filepath.Join(dir, "missing.png"), b)
	if KindOf(err) != ErrValidation || !strings.Contains(err.Error(), "图A") {
		t.Fatalf("missing A kind=%q err=%v", KindOf(err), err)
	}
	_, err = c.Similarity(context.Background(), a, filepath.Join(dir, "missing.png"))
	if KindOf(err) != ErrValidation || !strings.Contains(err.Error(), "图B") {
		t.Fatalf("missing B kind=%q err=%v", KindOf(err), err)
	}
}

func TestCosine(t *testing.T) {
	a := []float32{1, 0}
	b := []float32{1, 0}
	v, err := Cosine(a, b)
	if err != nil || v != 1 {
		t.Fatalf("same v=%v err=%v", v, err)
	}
	v, _ = Cosine([]float32{1, 0}, []float32{-1, 0})
	if v != 0 {
		t.Fatalf("negative dot should clamp to 0, got %v", v)
	}
	v, _ = Cosine([]float32{0, 0}, []float32{1, 0})
	if v != 0 {
		t.Fatalf("zero vector should give 0, got %v", v)
	}
	v, _ = Cosine([]float32{1, 1}, []float32{1, 0})
	if math.Abs(v-0.707107) > 1e-9 {
		t.Fatalf("rounded cosine=%v want 0.707107", v)
	}
	if _, err := Cosine([]float32{1, 0}, []float32{1, 0, 0}); KindOf(err) != ErrDimension {
		t.Fatalf("mismatch kind=%q err=%v", KindOf(err), err)
	}
	if _, err := Cosine(nil, []float32{1}); KindOf(err) != ErrValidation {
		t.Fatalf("empty kind=%q err=%v", KindOf(err), err)
	}
}

func TestFormatError(t *testing.T) {
	if got := FormatError(nil); got != "" {
		t.Fatalf("nil format=%q", got)
	}
	err := fmt.Errorf("wrap: %w", newErr(ErrTimeout, "超时了"))
	if got := FormatError(err); !strings.Contains(got, "jepa_timeout") || !strings.Contains(got, "超时了") {
		t.Fatalf("format=%q", got)
	}
}
