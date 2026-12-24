package compat

import (
	"strings"
	"testing"
)

func pgSnap() Snapshot {
	return Snapshot{
		Backend:           BackendPgVector,
		SchemaDigest:      "abc123",
		DataFormatVersion: 3,
		AppliedMigrations: []string{"0001_init", "0002_pgvector"},
		KernelVersion:     "v2",
		RollbackSafe:      true,
	}
}

func TestEvaluateCompatiblePGSchemaOK(t *testing.T) {
	oldS, newS := pgSnap(), pgSnap()
	newS.KernelVersion = "v3"
	d := Evaluate(oldS, newS, Policy{AllowedKernelVersions: []string{"v2", "v3"}})
	if !d.OK || d.Code != "" || d.Fallback != "" {
		t.Fatalf("expected OK, got %+v", d)
	}
	// Migration order differences must not matter.
	newS.AppliedMigrations = []string{"0002_pgvector", "0001_init"}
	if d := Evaluate(oldS, newS, Policy{}); !d.OK {
		t.Fatalf("migration order should not matter: %+v", d)
	}
}

func TestEvaluateRejectsSchemaChangeAndFallsBackToMaintenance(t *testing.T) {
	oldS, newS := pgSnap(), pgSnap()
	newS.SchemaDigest = "different"
	d := Evaluate(oldS, newS, Policy{})
	if d.OK || d.Code != CodeSchemaDigestMismatch || d.Fallback != FallbackMaintenanceWindow {
		t.Fatalf("schema change must reject: %+v", d)
	}
	if len(d.Reasons) == 0 || !strings.Contains(d.Reasons[0], CodeSchemaDigestMismatch) {
		t.Fatalf("reasons missing: %+v", d)
	}
}

func TestEvaluateRejectsMigrations(t *testing.T) {
	oldS, newS := pgSnap(), pgSnap()
	newS.RequiresMigration = true
	d := Evaluate(oldS, newS, Policy{})
	if d.OK || d.Code != CodeMigrationPending {
		t.Fatalf("requires_migration must reject: %+v", d)
	}
	oldS, newS = pgSnap(), pgSnap()
	newS.PendingMigrations = []string{"0003_new"}
	d = Evaluate(oldS, newS, Policy{})
	if d.OK || d.Code != CodeMigrationPending {
		t.Fatalf("pending migration must reject: %+v", d)
	}
	oldS, newS = pgSnap(), pgSnap()
	newS.AppliedMigrations = []string{"0001_init", "0002_pgvector", "0003_new"}
	d = Evaluate(oldS, newS, Policy{})
	if d.OK || d.Code != CodeMigrationMismatch {
		t.Fatalf("applied migration mismatch must reject: %+v", d)
	}
}

func TestEvaluateRejectsDataFormatAndRollbackUnsafe(t *testing.T) {
	oldS, newS := pgSnap(), pgSnap()
	newS.DataFormatVersion = 4
	d := Evaluate(oldS, newS, Policy{})
	if d.OK || d.Code != CodeDataFormatIncompat {
		t.Fatalf("data format change must reject: %+v", d)
	}
	oldS, newS = pgSnap(), pgSnap()
	newS.RollbackSafe = false
	d = Evaluate(oldS, newS, Policy{})
	if d.OK || d.Code != CodeRollbackUnsafe {
		t.Fatalf("rollback unsafe must reject: %+v", d)
	}
}

func TestEvaluateRejectsSoloSQLiteAndNonPGFamily(t *testing.T) {
	for _, backend := range []string{"sqlite", "qdrant", ""} {
		s := pgSnap()
		s.Backend = backend
		d := Evaluate(pgSnap(), s, Policy{})
		if d.OK || d.Code != CodeBackendNotSupported || d.Fallback != FallbackMaintenanceWindow {
			t.Fatalf("backend %q must reject: %+v", backend, d)
		}
	}
	// pgvector+shard is in the PG family and allowed when both slots agree.
	oldShard := pgSnap()
	oldShard.Backend = BackendPgShard
	newShard := pgSnap()
	newShard.Backend = BackendPgShard
	if d := Evaluate(oldShard, newShard, Policy{}); !d.OK {
		t.Fatalf("pgvector+shard should be allowed: %+v", d)
	}
	// Mixing backend variants (pgvector vs pgvector+shard) is rejected.
	mixed := pgSnap()
	mixed.Backend = BackendPgShard
	if d := Evaluate(pgSnap(), mixed, Policy{}); d.OK || d.Code != CodeBackendNotSupported {
		t.Fatalf("mixed backend variants must reject: %+v", d)
	}
}

func TestEvaluateKernelAllowlist(t *testing.T) {
	oldS, newS := pgSnap(), pgSnap()
	newS.KernelVersion = "v9"
	d := Evaluate(oldS, newS, Policy{AllowedKernelVersions: []string{"v2", "v3"}})
	if d.OK || d.Code != CodeKernelNotAllowed {
		t.Fatalf("disallowed version must reject: %+v", d)
	}
	// Empty allowlist means no version restriction (still schema-gated).
	if d := Evaluate(oldS, newS, Policy{}); !d.OK {
		t.Fatalf("empty allowlist should pass: %+v", d)
	}
}

func TestDigestSchemaDeterministicAndOrderInsensitive(t *testing.T) {
	colsA := []Column{
		{Table: "memories", Name: "memory_id", Type: "TEXT", Nullable: false},
		{Table: "Memories", Name: "Fact ", Type: "text", Nullable: true},
	}
	colsB := []Column{
		{Table: "memories", Name: "fact", Type: "TEXT", Nullable: true},
		{Table: "memories", Name: "memory_id", Type: "text", Nullable: false},
	}
	migs := []string{"0002_pgvector", "0001_init"}
	dA := DigestSchema(colsA, migs)
	dB := DigestSchema(colsB, []string{"0001_init", "0002_pgvector"})
	if dA != dB || len(dA) != 64 {
		t.Fatalf("digest not deterministic: %s vs %s", dA, dB)
	}
	colsC := append([]Column{}, colsB...)
	colsC[0].Type = "INTEGER"
	if DigestSchema(colsC, migs) == dA {
		t.Fatal("column type change must change digest")
	}
	if DigestSchema(colsB, append([]string{}, migs...)) != dA {
		t.Fatal("same input must give same digest")
	}
	diff := SchemaDiff(colsB, colsC)
	if len(diff) != 2 {
		t.Fatalf("SchemaDiff = %v", diff)
	}
}
