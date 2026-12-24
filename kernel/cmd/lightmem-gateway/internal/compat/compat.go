// Package compat implements the PostgreSQL schema/data-format compatibility
// gate that must pass before a blue/green traffic switch.
//
// The blue/green routine path is deliberately conservative: old and new
// kernels must see the exact same schema digest, the same applied migrations,
// the same data format version and rollback-safe compatibility. Any schema
// change, pending migration or incompatible data format is rejected and falls
// back to the first-layer maintenance window; nothing is auto-migrated.
package compat

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// PostgreSQL Family backends supported by the blue-green routine path.
const (
	BackendPgVector = "pgvector"
	BackendPgShard  = "pgvector+shard"

	FallbackMaintenanceWindow = "first_layer_maintenance_window"

	CodeOK                   = ""
	CodeBackendNotSupported  = "E_BACKEND_NOT_SUPPORTED"
	CodeMigrationPending     = "E_MIGRATION_PENDING"
	CodeMigrationMismatch    = "E_MIGRATION_STATE_MISMATCH"
	CodeSchemaDigestMismatch = "E_SCHEMA_DIGEST_MISMATCH"
	CodeDataFormatIncompat   = "E_DATA_FORMAT_INCOMPATIBLE"
	CodeRollbackUnsafe       = "E_ROLLBACK_UNSAFE"
	CodeKernelNotAllowed     = "E_KERNEL_VERSION_NOT_ALLOWED"
)

// Column is one normalized schema column used to compute a digest.
type Column struct {
	Table    string
	Name     string
	Type     string
	Nullable bool
}

// Snapshot is the read-only observation of one kernel slot's storage contract.
type Snapshot struct {
	Backend           string   `json:"backend"`
	SchemaDigest      string   `json:"schema_digest"`
	DataFormatVersion int      `json:"data_format_version"`
	AppliedMigrations []string `json:"applied_migrations,omitempty"`
	PendingMigrations []string `json:"pending_migrations,omitempty"`
	RequiresMigration bool     `json:"requires_migration,omitempty"`
	KernelVersion     string   `json:"kernel_version,omitempty"`
	// RollbackSafe is true only when the old binary can still read/write the
	// schema/data produced by the new binary (for rollback).
	RollbackSafe bool `json:"rollback_safe"`
}

// Policy carries operator-controlled allowlists.
type Policy struct {
	// AllowedKernelVersions, when non-empty, is the allowlist of new kernel
	// build versions permitted on the routine blue/green path.
	AllowedKernelVersions []string
}

// Decision is the gate result. When OK is false, Fallback tells the caller to
// fall back to the first-layer maintenance window instead of switching.
type Decision struct {
	OK       bool     `json:"ok"`
	Code     string   `json:"code,omitempty"`
	Reasons  []string `json:"reasons,omitempty"`
	Fallback string   `json:"fallback,omitempty"`
}

// Evaluate checks whether old and new kernel slots can safely share one PG
// schema for a zero-downtime switch and subsequent rollback.
func Evaluate(oldSnap, newSnap Snapshot, policy Policy) Decision {
	var reasons []string
	reject := func(cond bool, code, msg string) {
		if cond {
			reasons = append(reasons, code+": "+msg)
		}
	}
	pg := func(b string) bool {
		b = strings.ToLower(strings.TrimSpace(b))
		return b == BackendPgVector || b == BackendPgShard
	}
	reject(!pg(oldSnap.Backend), CodeBackendNotSupported, fmt.Sprintf("old backend %q is not PostgreSQL Family", oldSnap.Backend))
	reject(!pg(newSnap.Backend), CodeBackendNotSupported, fmt.Sprintf("new backend %q is not PostgreSQL Family", newSnap.Backend))
	reject(oldSnap.Backend != "" && newSnap.Backend != "" && !strings.EqualFold(oldSnap.Backend, newSnap.Backend), CodeBackendNotSupported, "old/new backends differ")
	reject(newSnap.RequiresMigration, CodeMigrationPending, "new kernel requires a schema/data migration")
	reject(len(newSnap.PendingMigrations) > 0, CodeMigrationPending, "pending migrations: "+strings.Join(newSnap.PendingMigrations, ","))
	reject(!equalStringSets(oldSnap.AppliedMigrations, newSnap.AppliedMigrations), CodeMigrationMismatch, "applied migrations differ between slots")
	reject(strings.TrimSpace(oldSnap.SchemaDigest) == "" || strings.TrimSpace(newSnap.SchemaDigest) == "", CodeSchemaDigestMismatch, "schema digest missing")
	reject(oldSnap.SchemaDigest != newSnap.SchemaDigest, CodeSchemaDigestMismatch, "schema digest differs; schema change requires maintenance window")
	reject(oldSnap.DataFormatVersion != newSnap.DataFormatVersion, CodeDataFormatIncompat, fmt.Sprintf("data format version old=%d new=%d", oldSnap.DataFormatVersion, newSnap.DataFormatVersion))
	reject(!newSnap.RollbackSafe, CodeRollbackUnsafe, "old binary cannot safely read data produced by new binary")

	if len(policy.AllowedKernelVersions) > 0 {
		allowed := false
		for _, v := range policy.AllowedKernelVersions {
			if strings.TrimSpace(v) != "" && v == newSnap.KernelVersion {
				allowed = true
				break
			}
		}
		reject(!allowed, CodeKernelNotAllowed, fmt.Sprintf("new kernel version %q is not in allowed list", newSnap.KernelVersion))
	}

	if len(reasons) == 0 {
		return Decision{OK: true}
	}
	code := reasons[0]
	if i := strings.Index(code, ":"); i > 0 {
		code = code[:i]
	}
	return Decision{OK: false, Code: code, Reasons: reasons, Fallback: FallbackMaintenanceWindow}
}

func equalStringSets(a, b []string) bool {
	norm := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, s := range in {
			s = strings.TrimSpace(s)
			if s != "" {
				out = append(out, s)
			}
		}
		sort.Strings(out)
		// Deduplicate.
		uniq := out[:0]
		for i, s := range out {
			if i == 0 || s != out[i-1] {
				uniq = append(uniq, s)
			}
		}
		return uniq
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return false
		}
	}
	return true
}

// DigestSchema computes a deterministic digest from normalized columns and
// applied migrations. Column order is irrelevant; case/whitespace are folded.
func DigestSchema(columns []Column, appliedMigrations []string) string {
	cols := make([]string, 0, len(columns))
	for _, c := range columns {
		cols = append(cols, strings.Join([]string{
			strings.ToLower(strings.TrimSpace(c.Table)),
			strings.ToLower(strings.TrimSpace(c.Name)),
			strings.ToLower(strings.TrimSpace(c.Type)),
			fmt.Sprintf("nullable=%v", c.Nullable),
		}, "|"))
	}
	sort.Strings(cols)
	migs := make([]string, 0, len(appliedMigrations))
	for _, m := range appliedMigrations {
		m = strings.TrimSpace(m)
		if m != "" {
			migs = append(migs, m)
		}
	}
	sort.Strings(migs)
	h := sha256.New()
	for _, c := range cols {
		_, _ = h.Write([]byte("col:" + c + "\n"))
	}
	for _, m := range migs {
		_, _ = h.Write([]byte("mig:" + m + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SchemaColumnsEqual is a helper for callers that want to compare two column
// lists before computing digests; returns differing normalized column keys.
func SchemaDiff(oldCols, newCols []Column) []string {
	key := func(c Column) string {
		return strings.ToLower(strings.TrimSpace(c.Table)) + "." + strings.ToLower(strings.TrimSpace(c.Name)) + ":" + strings.ToLower(strings.TrimSpace(c.Type))
	}
	oldSet := map[string]bool{}
	for _, c := range oldCols {
		oldSet[key(c)] = true
	}
	newSet := map[string]bool{}
	for _, c := range newCols {
		newSet[key(c)] = true
	}
	var diff []string
	for k := range oldSet {
		if !newSet[k] {
			diff = append(diff, "-"+k)
		}
	}
	for k := range newSet {
		if !oldSet[k] {
			diff = append(diff, "+"+k)
		}
	}
	sort.Strings(diff)
	return diff
}
