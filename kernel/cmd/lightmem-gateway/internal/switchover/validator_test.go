package switchover

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

const testAgentToken = "agent-token-0123456789"

type fakeKernel struct {
	mu           sync.Mutex
	version      string
	writeMode    string
	background   string
	writerRole   string
	leaseHeld    bool
	dataIdentity string
	authEnforced bool
	memories     []string
	healthzCode  int
	readyzCode   int
	livezCode    int
	versionText  string
}

func (f *fakeKernel) set(fn func(*fakeKernel)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeKernel) server(t *testing.T) (string, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		code := f.healthzCode
		if code == 0 {
			code = 200
		}
		w.Header().Set("Content-Type", "application/json")
		if code != 200 {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"status":"error"}`))
			return
		}
		body := map[string]any{
			"status":            "ok",
			"version":           f.pickVersion(),
			"write_mode":        f.writeMode,
			"background_tasks":  f.background,
			"writer_role":       f.writerRole,
			"writer_lease_held": f.leaseHeld,
			"data_identity":     f.dataIdentity,
		}
		_ = json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		code := f.livezCode
		f.mu.Unlock()
		if code == 0 {
			code = 200
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		code := f.readyzCode
		f.mu.Unlock()
		if code == 0 {
			code = 200
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/search", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		enforced := f.authEnforced
		memories := append([]string(nil), f.memories...)
		f.mu.Unlock()
		if enforced && r.Header.Get("Authorization") != "Bearer "+testAgentToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthorized"}`))
			return
		}
		if r.URL.Query().Get("tenant_id") == "" || r.URL.Query().Get("q") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rows := make([]map[string]any, 0, len(memories))
		for _, id := range memories {
			rows = append(rows, map[string]any{"memory_id": id})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rows)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), srv
}

func (f *fakeKernel) pickVersion() string {
	if f.versionText != "" {
		return f.versionText
	}
	return f.version
}

func newOldActive() *fakeKernel {
	return &fakeKernel{
		version: "v1", writeMode: "read_write", background: "enabled", writerRole: "active",
		leaseHeld: true, dataIdentity: "pgvector:12345678", authEnforced: true, memories: []string{"m1", "m2"},
	}
}

func newStandbyCandidate() *fakeKernel {
	return &fakeKernel{
		version: "v2", writeMode: "read_only", background: "disabled", writerRole: "standby_read_only",
		leaseHeld: false, dataIdentity: "pgvector:12345678", authEnforced: true, memories: []string{"m1", "m2", "m3"},
	}
}

func newPromotedCandidate() *fakeKernel {
	return &fakeKernel{
		version: "v2", writeMode: "read_write", background: "enabled", writerRole: "standby_promoted",
		leaseHeld: true, dataIdentity: "pgvector:12345678", authEnforced: true, memories: []string{"m1", "m2", "m3"},
	}
}

func newQuiescedOld() *fakeKernel {
	return &fakeKernel{
		version: "v1", writeMode: "read_only", background: "disabled", writerRole: "active",
		leaseHeld: false, dataIdentity: "pgvector:12345678", authEnforced: true, memories: []string{"m1", "m2"},
	}
}

func testValidator() *Validator {
	return &Validator{Token: testAgentToken, Tenant: "tenant-a", Query: "sentinel", Viewer: "u1", RequireOldMemory: true}
}

func hasFailedCheck(ev Evidence, name string) bool {
	for _, c := range ev.Checks {
		if c.Name == name && !c.OK {
			return true
		}
	}
	return false
}

func TestValidatorPreOKAndFailures(t *testing.T) {
	oldK, newK := newOldActive(), newStandbyCandidate()
	oldAddr, _ := oldK.server(t)
	newAddr, _ := newK.server(t)
	v := testValidator()
	ev := v.ValidatePre(context.Background(), oldAddr, newAddr, "v2", state.SlotGreen)
	if !ev.OK {
		t.Fatalf("expected pre validation OK: %+v", ev)
	}
	if ev.Version != "v2" || ev.DataIdentity != "pgvector:12345678" || len(ev.MemoryIDs) != 2 {
		t.Fatalf("evidence fields wrong: %+v", ev)
	}

	cases := []struct {
		name   string
		mutate func(*fakeKernel, *fakeKernel)
		expect string
	}{
		{"wrong version", func(o, n *fakeKernel) { n.version = "v3" }, "candidate_version"},
		{"candidate writable", func(o, n *fakeKernel) { n.writeMode = "read_write" }, "candidate_read_only"},
		{"candidate background", func(o, n *fakeKernel) { n.background = "enabled" }, "candidate_no_background"},
		{"candidate lease held", func(o, n *fakeKernel) { n.leaseHeld = true }, "candidate_no_writer_lease"},
		{"candidate wrong role", func(o, n *fakeKernel) { n.writerRole = "candidate_read_only" }, "candidate_standby_role"},
		{"candidate no identity", func(o, n *fakeKernel) { n.dataIdentity = "" }, "candidate_data_identity"},
		{"identity mismatch", func(o, n *fakeKernel) { n.dataIdentity = "pgvector:deadbeef" }, "data_identity_same"},
		{"old not writer", func(o, n *fakeKernel) { o.writeMode = "read_only"; o.leaseHeld = false }, "old_writer_ownership"},
		{"auth not enforced", func(o, n *fakeKernel) { n.authEnforced = false }, "candidate_auth_denied"},
		{"candidate unready", func(o, n *fakeKernel) { n.readyzCode = 503 }, "candidate_readyz"},
		{"candidate livez bad", func(o, n *fakeKernel) { n.livezCode = 500 }, "candidate_livez"},
		{"candidate missing old memory", func(o, n *fakeKernel) { n.memories = []string{"m1"} }, "old_memory_readable_on_candidate"},
		{"old memory empty required", func(o, n *fakeKernel) { o.memories = nil }, "old_memory_nonempty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o, n := newOldActive(), newStandbyCandidate()
			tc.mutate(o, n)
			oa, _ := o.server(t)
			na, _ := n.server(t)
			ev := testValidator().ValidatePre(context.Background(), oa, na, "v2", state.SlotGreen)
			if ev.OK || !hasFailedCheck(ev, tc.expect) {
				t.Fatalf("expected failure %s, got OK=%v error=%q checks=%+v", tc.expect, ev.OK, ev.Error, ev.Checks)
			}
		})
	}
}

func TestValidatorPreFailClosedWithoutProbeConfig(t *testing.T) {
	oldK, newK := newOldActive(), newStandbyCandidate()
	oa, _ := oldK.server(t)
	na, _ := newK.server(t)
	for _, v := range []*Validator{
		{Token: "", Tenant: "t", Query: "q"},
		{Token: testAgentToken, Tenant: "", Query: "q"},
		{Token: testAgentToken, Tenant: "t", Query: ""},
	} {
		ev := v.ValidatePre(context.Background(), oa, na, "v2", state.SlotGreen)
		if ev.OK || !hasFailedCheck(ev, "probe_configured") {
			t.Fatalf("must fail closed without probe config: %+v", ev)
		}
	}
}

func TestValidatorPostHandoff(t *testing.T) {
	oldK, newK := newQuiescedOld(), newPromotedCandidate()
	oa, _ := oldK.server(t)
	na, _ := newK.server(t)
	v := testValidator()
	ev := v.ValidatePostHandoff(context.Background(), oa, na, "v2", state.SlotGreen)
	if !ev.OK {
		t.Fatalf("expected post handoff OK: %+v", ev)
	}
	// Old still holds lease / candidate not promoted must fail.
	oldK.set(func(f *fakeKernel) { f.leaseHeld = true })
	if ev := v.ValidatePostHandoff(context.Background(), oa, na, "v2", state.SlotGreen); ev.OK || !hasFailedCheck(ev, "old_lease_released") {
		t.Fatalf("old lease still held must fail: %+v", ev)
	}
	oldK.set(func(f *fakeKernel) { f.leaseHeld = false })
	newK.set(func(f *fakeKernel) {
		f.writeMode = "read_only"
		f.leaseHeld = false
		f.writerRole = "standby_read_only"
	})
	if ev := v.ValidatePostHandoff(context.Background(), oa, na, "v2", state.SlotGreen); ev.OK || !hasFailedCheck(ev, "candidate_writable") {
		t.Fatalf("candidate not writable must fail: %+v", ev)
	}
}

func TestValidatorTakeoverAndRollback(t *testing.T) {
	k := newPromotedCandidate()
	k.writerRole = "active"
	addr, _ := k.server(t)
	v := testValidator()
	if ev := v.ValidateTakeover(context.Background(), addr, "v2", state.SlotBlue); !ev.OK {
		t.Fatalf("takeover validation failed: %+v", ev)
	}
	if ev := v.ValidateTakeover(context.Background(), addr, "v9", state.SlotBlue); ev.OK || !hasFailedCheck(ev, "candidate_version") {
		t.Fatalf("wrong version takeover must fail: %+v", ev)
	}

	rb := newQuiescedOld()
	rbAddr, _ := rb.server(t)
	if ev := v.ValidateRollback(context.Background(), rbAddr, "pgvector:12345678", state.SlotBlue); !ev.OK {
		t.Fatalf("rollback read_only target should validate: %+v", ev)
	}
	if ev := v.ValidateRollback(context.Background(), rbAddr, "pgvector:other", state.SlotBlue); ev.OK || !hasFailedCheck(ev, "target_data_identity_same") {
		t.Fatalf("identity mismatch rollback must fail: %+v", ev)
	}
	rb.set(func(f *fakeKernel) { f.writeMode = "read_write"; f.leaseHeld = false; f.background = "enabled" })
	if ev := v.ValidateRollback(context.Background(), rbAddr, "pgvector:12345678", state.SlotBlue); ev.OK || !hasFailedCheck(ev, "target_ownership_consistent") {
		t.Fatalf("inconsistent rollback ownership must fail: %+v", ev)
	}
}
