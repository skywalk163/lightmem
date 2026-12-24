package jepaplugin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lightmem/kernel"
)

func TestJEPAMCPToolsAbsentByDefault(t *testing.T) {
	mcp := kernel.NewMCPServer("http://127.0.0.1:1")
	tools := mcp.Tools()
	if len(tools) != 19 {
		t.Fatalf("default MCP tools count=%d want 19 (JEPA must not appear when disabled)", len(tools))
	}
	for _, tool := range tools {
		if strings.HasPrefix(tool.Name, "lightmem_jepa_") {
			t.Fatalf("JEPA tool %q must not appear in default MCP tool list", tool.Name)
		}
	}
}

func TestRegisterJEPAMCPTools(t *testing.T) {
	mcp := kernel.NewMCPServer("http://127.0.0.1:1")
	added := kernel.RegisterJEPAMCPTools(mcp)
	want := []string{"lightmem_jepa_health", "lightmem_jepa_embed_image", "lightmem_jepa_similarity"}
	if len(added) != len(want) {
		t.Fatalf("added=%v want %v", added, want)
	}
	for i, name := range want {
		if added[i] != name {
			t.Fatalf("added[%d]=%q want %q", i, added[i], name)
		}
	}
	tools := mcp.Tools()
	if len(tools) != 22 {
		t.Fatalf("enabled MCP tools count=%d want 22", len(tools))
	}
	got := map[string]bool{}
	for _, tool := range tools {
		got[tool.Name] = true
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("enabled MCP tools missing %q", name)
		}
	}
	// 幂等：再次注册不重复追加
	if again := kernel.RegisterJEPAMCPTools(mcp); len(again) != 0 {
		t.Fatalf("second register should be no-op, got %v", again)
	}
	if len(mcp.Tools()) != 22 {
		t.Fatalf("duplicate registration changed tool count to %d", len(mcp.Tools()))
	}
}

func TestJEPAMCPToolsCallREST(t *testing.T) {
	vec := make([]float32, 384)
	for i := 0; i < 8; i++ {
		vec[i] = float32(i + 1)
	}
	var lastPath, lastMethod string
	rest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath, lastMethod = r.URL.Path, r.Method
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/plugins/jepa/health":
			_, _ = w.Write([]byte(`{"status":"ok","model":"lejepa-vits16-pretrain-in1k-f16","embed_dim":384,"backend":"CPU"}`))
		case "/plugins/jepa/embed":
			_ = json.NewEncoder(w).Encode(map[string]any{"dimension": 384, "encoding": "array", "embedding": vec})
		case "/plugins/jepa/similarity":
			_, _ = w.Write([]byte(`{"similarity":0.5,"range":"0..1","metric":"cosine"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer rest.Close()

	mcp := kernel.NewMCPServer(rest.URL)
	kernel.RegisterJEPAMCPTools(mcp)

	call := func(name string, args map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		respRaw := mcp.HandleJSON(context.Background(), raw)
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(respRaw, &resp); err != nil {
			t.Fatalf("decode mcp response: %v raw=%s", err, string(respRaw))
		}
		if resp.Result.IsError {
			t.Fatalf("tool %s returned isError: %s", name, string(respRaw))
		}
		if len(resp.Result.Content) == 0 {
			t.Fatalf("tool %s returned empty content", name)
		}
		return resp.Result.Content[0].Text
	}

	healthText := call("lightmem_jepa_health", map[string]any{})
	if lastMethod != http.MethodGet || lastPath != "/plugins/jepa/health" || !strings.Contains(healthText, `"status":"ok"`) {
		t.Fatalf("health call method=%s path=%s text=%s", lastMethod, lastPath, healthText)
	}
	embedText := call("lightmem_jepa_embed_image", map[string]any{"base64": "AAAA"})
	if lastPath != "/plugins/jepa/embed" || !strings.Contains(embedText, `"dimension":384`) || !strings.Contains(embedText, `"first8":[1,2,3,4,5,6,7,8]`) {
		t.Fatalf("embed path=%s text=%s", lastPath, embedText)
	}
	simText := call("lightmem_jepa_similarity", map[string]any{"path_a": "a.png", "path_b": "b.png"})
	if lastPath != "/plugins/jepa/similarity" || !strings.Contains(simText, `"similarity":0.5`) {
		t.Fatalf("similarity path=%s text=%s", lastPath, simText)
	}

	// 参数校验：两个都传 / 两个都不传都返回工具错误
	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "lightmem_jepa_embed_image", "arguments": map[string]any{"path": "a", "base64": "AAAA"}},
	})
	if out := string(mcp.HandleJSON(context.Background(), raw)); !strings.Contains(out, `"isError":true`) {
		t.Fatalf("both path and base64 should be tool error, got %s", out)
	}
}
