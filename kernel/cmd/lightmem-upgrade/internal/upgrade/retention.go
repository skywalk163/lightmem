package upgrade

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// PrunedOperation 描述一次由本工具明确删除的旧操作（状态目录 + 备份目录）。
type PrunedOperation struct {
	OperationID string `json:"operation_id"`
	Status      string `json:"status"`
	RemovedDir  string `json:"removed_state_dir"`
	RemovedBak  string `json:"removed_backup_dir,omitempty"`
}

// PruneOperations 只清理「本工具产生的、明确可删」的旧操作目录与备份目录：
//   - 只看 <root>/var/upgrade 下名字严格匹配 operation id 的目录，且必须能严格解析 manifest.json；
//   - 只清理终态操作（succeeded/noop/rejected/failed/rolled_back/rollback_failed），
//     永远不动 in_progress/plan_ok（可能仍可回滚或正在运行）；
//   - 最近 keep 个终态操作（按 operation id 时间序）及其备份永远保留；
//   - 非本工具命名、manifest 损坏/未知版本的目录/文件一律不碰。
func PruneOperations(root, backupDir string, keep int) ([]PrunedOperation, error) {
	if keep < 1 {
		return nil, fmt.Errorf("prune: keep must be >= 1 (refusing to prune every operation)")
	}
	if root == "" {
		return nil, fmt.Errorf("prune: empty root")
	}
	if backupDir == "" {
		backupDir = DefaultBackupDir(root)
	}
	stateRoot := StateRoot(root)
	entries, err := os.ReadDir(stateRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type candidate struct {
		id     string
		status string
		dir    string
	}
	var terminal []candidate
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !ValidOperationID(name) {
			continue
		}
		dir := filepath.Join(stateRoot, name)
		m, lerr := LoadManifest(dir, name)
		if lerr != nil {
			continue // 损坏/非本工具 manifest：不删，交给人工
		}
		st := Status(m.Status)
		switch st {
		case StatusInProgress, StatusPlanOK:
			continue // 仍可能可回滚/进行中：永不自动清理
		case StatusSucceeded, StatusNoop, StatusRejected, StatusFailed, StatusRolledBack, StatusRollbackFailed:
			terminal = append(terminal, candidate{id: name, status: string(st), dir: dir})
		default:
			continue
		}
	}
	if len(terminal) <= keep {
		return nil, nil
	}
	sort.Slice(terminal, func(i, j int) bool { return terminal[i].id < terminal[j].id })
	prunable := terminal[:len(terminal)-keep]
	stateRootClean := filepath.Clean(stateRoot)
	bakRootClean := filepath.Clean(backupDir)
	var out []PrunedOperation
	for _, c := range prunable {
		rec := PrunedOperation{OperationID: c.id, Status: c.status}
		// 删除状态目录（必须在 stateRoot 之下且名字合法）。
		rel, rerr := filepath.Rel(stateRootClean, c.dir)
		if rerr != nil || rel == ".." || filepath.IsAbs(rel) || rel != c.id {
			return out, fmt.Errorf("prune: refusing unsafe state dir %q", c.dir)
		}
		if err := os.RemoveAll(c.dir); err != nil {
			return out, fmt.Errorf("prune: remove %s: %w", c.dir, err)
		}
		rec.RemovedDir = c.dir
		// 删除对应备份目录（只可能是 <backupDir>/<id>）。
		bak := filepath.Join(bakRootClean, c.id)
		brel, berr := filepath.Rel(bakRootClean, bak)
		if berr != nil || brel != c.id {
			return out, fmt.Errorf("prune: refusing unsafe backup dir %q", bak)
		}
		if isDir(bak) {
			if err := os.RemoveAll(bak); err != nil {
				return out, fmt.Errorf("prune: remove %s: %w", bak, err)
			}
			rec.RemovedBak = bak
		}
		out = append(out, rec)
	}
	return out, nil
}
