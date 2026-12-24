package upgrade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrManifestInvalid 表示 manifest 缺失、损坏、版本未知或违反状态机不变量。
var ErrManifestInvalid = fmt.Errorf("manifest invalid")

func newManifest(opts Options, id string, now time.Time, backupDir string) *Manifest {
	return &Manifest{
		ManifestVersion: ManifestVersion,
		OperationID:     id,
		Command:         CommandApply,
		CreatedAt:       now.UTC().Format(time.RFC3339),
		UpdatedAt:       now.UTC().Format(time.RFC3339),
		Root:            opts.Root,
		Source:          opts.Source,
		Ref:             opts.Ref,
		Enable:          append([]string(nil), opts.Enable...),
		BackupDir:       backupDir,
		Phase:           string(PhasePreflight),
		Status:          string(StatusInProgress),
	}
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func validRelPath(p string) bool {
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(p))
	if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || strings.Contains(clean, "/../") {
		return false
	}
	return true
}

// ValidateManifest 严格校验 manifest 的版本、状态机不变量、备份校验和与路径安全。
func ValidateManifest(m *Manifest) error {
	if m == nil {
		return fmt.Errorf("%w: nil manifest", ErrManifestInvalid)
	}
	if m.ManifestVersion != ManifestVersion {
		return fmt.Errorf("%w: unsupported manifest_version %d", ErrManifestInvalid, m.ManifestVersion)
	}
	if !ValidOperationID(m.OperationID) {
		return fmt.Errorf("%w: invalid operation_id %q", ErrManifestInvalid, m.OperationID)
	}
	if m.Command != CommandApply && m.Command != CommandRollback {
		return fmt.Errorf("%w: unknown command %q", ErrManifestInvalid, m.Command)
	}
	if !validStatusString(m.Status) {
		return fmt.Errorf("%w: unknown status %q", ErrManifestInvalid, m.Status)
	}
	if m.Phase == "" || !validPhase(Phase(m.Phase)) {
		return fmt.Errorf("%w: unknown phase %q", ErrManifestInvalid, m.Phase)
	}
	if err := ValidatePhaseSequence(m.Phases); err != nil {
		return fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	if m.Backups != nil {
		for i, e := range m.Backups.Entries {
			if strings.TrimSpace(e.Name) == "" {
				return fmt.Errorf("%w: backups.entries[%d]: empty name", ErrManifestInvalid, i)
			}
			if !validRelPath(e.Path) {
				return fmt.Errorf("%w: backups.entries[%d]: unsafe path %q", ErrManifestInvalid, i, e.Path)
			}
			if !isHexSHA256(e.SHA256) {
				return fmt.Errorf("%w: backups.entries[%d]: invalid sha256", ErrManifestInvalid, i)
			}
			if e.Size < 0 {
				return fmt.Errorf("%w: backups.entries[%d]: negative size", ErrManifestInvalid, i)
			}
		}
	}
	if m.Changes != nil {
		for i, c := range m.Changes.Changes {
			if strings.TrimSpace(c.Path) == "" {
				return fmt.Errorf("%w: changes[%d]: empty path", ErrManifestInvalid, i)
			}
			switch c.Kind {
			case "binary", "rc.d", "rc.conf", "config":
			default:
				return fmt.Errorf("%w: changes[%d]: unknown kind %q", ErrManifestInvalid, i, c.Kind)
			}
		}
	}
	switch Status(m.Status) {
	case StatusSucceeded:
		if err := VerifyApplySuccess(m); err != nil {
			return fmt.Errorf("%w: %v", ErrManifestInvalid, err)
		}
	case StatusNoop:
		if err := VerifyNoop(m); err != nil {
			return fmt.Errorf("%w: %v", ErrManifestInvalid, err)
		}
	case StatusRolledBack, StatusRollbackFailed:
		if m.Rollback == nil || !m.Rollback.Triggered {
			return fmt.Errorf("%w: status %s requires rollback.triggered", ErrManifestInvalid, m.Status)
		}
		if m.Rollback.DataRestored {
			return fmt.Errorf("%w: rollback must not restore data", ErrManifestInvalid)
		}
	case StatusFailed, StatusRejected, StatusInProgress, StatusPlanOK:
		// 无额外不变量
	}
	if m.Rollback != nil && m.Rollback.DataRestored {
		return fmt.Errorf("%w: rollback.data_restored must stay false", ErrManifestInvalid)
	}
	return nil
}

// SaveManifest 原子写入 <dir>/manifest.json（0600）。
func SaveManifest(dir string, m *Manifest) error {
	if dir == "" {
		return fmt.Errorf("empty operation dir")
	}
	return WriteJSONAtomic(filepath.Join(dir, ManifestFileName), m)
}

// LoadManifest 严格读取并校验 <dir>/manifest.json：未知字段、版本不符、畸形 JSON 一律拒绝。
func LoadManifest(dir, wantID string) (*Manifest, error) {
	path := filepath.Join(dir, ManifestFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: manifest not found", ErrManifestInvalid)
		}
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%w: decode: %v", ErrManifestInvalid, err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: trailing data", ErrManifestInvalid)
	}
	if err := ValidateManifest(&m); err != nil {
		return nil, err
	}
	if wantID != "" && m.OperationID != wantID {
		return nil, fmt.Errorf("%w: operation_id mismatch (manifest=%s want=%s)", ErrManifestInvalid, m.OperationID, wantID)
	}
	return &m, nil
}

// WriteReport 原子写入 <dir>/report.json（0600）。
func WriteReport(dir string, rep *Report) error {
	if dir == "" {
		return fmt.Errorf("empty operation dir")
	}
	return WriteJSONAtomic(filepath.Join(dir, ReportFileName), rep)
}

// LoadReport 读取 <dir>/report.json（宽松读取，仅用于验收/排障）。
func LoadReport(dir string) (*Report, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ReportFileName))
	if err != nil {
		return nil, err
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}

// Operation 表示一次升级操作在磁盘上的落点。
type Operation struct {
	ID        string
	Root      string
	Dir       string
	BackupDir string
	Manifest  *Manifest
	Redactor  *Redactor
	Log       *RedactingLogger

	closeLog func()
}

// Logf 写一行脱敏日志（未挂载日志时为空操作）。
func (o *Operation) Logf(format string, args ...any) {
	if o.Log != nil {
		o.Log.Printf(format, args...)
	}
}

// BackupRoot 返回本次操作的数据备份目录 <backup_dir>/<operation_id>/。
func (o *Operation) BackupRoot() string {
	return filepath.Join(o.BackupDir, o.ID)
}

// BackupPath 返回本次操作备份目录下的文件路径（rel 必须是安全相对路径）。
func (o *Operation) BackupPath(rel string) (string, error) {
	if !validRelPath(rel) {
		return "", fmt.Errorf("unsafe backup path %q", rel)
	}
	return filepath.Join(o.BackupRoot(), filepath.FromSlash(rel)), nil
}

// Save 原子保存当前 manifest。
func (o *Operation) Save() error { return SaveManifest(o.Dir, o.Manifest) }
