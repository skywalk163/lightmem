package upgrade

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// realPreflight 做改动前的只读/低副作用前置检查（任一失败都在改动安装文件之前退出，exit 3）。
type realPreflight struct {
	PG           PGClient
	SQLite       SQLiteOps
	StatFS       StatFSFunc
	MinFreeBytes uint64
}

// NewRealPreflight 返回默认真实前置检查器。
func NewRealPreflight() Preflighter {
	return &realPreflight{
		PG:           NewExecPGClient(),
		SQLite:       NewModerncSQLiteOps(),
		StatFS:       defaultStatFS,
		MinFreeBytes: 1 << 30, // 1GiB 最低可用空间
	}
}

// probeWritable 在最近的已存在目录里创建并立即删除一个探测文件，确认真正可写。
func probeWritable(dir string) error {
	d := filepath.Clean(dir)
	for {
		if isDir(d) {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			return fmt.Errorf("no existing ancestor directory for %s", dir)
		}
		d = parent
	}
	f, err := os.CreateTemp(d, ".lm-upg-probe-*")
	if err != nil {
		return fmt.Errorf("directory %s not writable: %w", d, err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func (p *realPreflight) Preflight(ctx context.Context, t *Target, opts Options) (*PreflightResult, error) {
	if t == nil {
		return nil, fmt.Errorf("preflight: nil target")
	}
	res := &PreflightResult{OK: true}
	add := func(name string, ok bool, detail string) {
		res.Checks = append(res.Checks, VerifyCheck{Name: name, OK: ok, Detail: detail})
		if !ok {
			res.OK = false
		}
	}

	// 1) 布局完整性
	var missing []string
	for _, f := range []struct{ name, path string }{
		{"kernel binary", t.BinaryPath},
		{"profile", t.ProfilePath},
		{"rc.d script", t.RcScriptPath},
		{"rc.conf", t.RcConfPath},
	} {
		if !fileExists(f.path) {
			missing = append(missing, f.name+"="+f.path)
		}
	}
	if len(missing) == 0 {
		add("deployment_layout", true, "binary/profile/rc.d/rc.conf all present")
	} else {
		add("deployment_layout", false, "missing: "+strings.Join(missing, ", "))
	}

	// 1b) 默认安全策略：只升级「已安装且已运行」的 kernel（停止的部署拒绝升级，避免猜测启动窗口）。
	if t.Running {
		add("service_running", true, fmt.Sprintf("lightmem kernel is running (pid=%d)", t.PID))
	} else {
		add("service_running", false, "lightmem kernel is not running; default policy only upgrades an installed and running deployment")
	}

	// 2) 安装目录可写（不修改任何现有文件）
	dirs := []string{
		filepath.Dir(t.BinaryPath),
		filepath.Dir(t.ProfilePath),
		filepath.Dir(t.RcScriptPath),
		filepath.Dir(t.RcConfPath),
		DefaultBackupDir(t.Root),
		StateRoot(t.Root),
	}
	for _, d := range dirs {
		if err := probeWritable(d); err != nil {
			add("writable:"+d, false, err.Error())
		} else {
			add("writable:"+d, true, "ok")
		}
	}

	// 3) 磁盘空间
	statfs := p.StatFS
	if statfs == nil {
		statfs = defaultStatFS
	}
	minFree := p.MinFreeBytes
	if minFree == 0 {
		minFree = 1 << 30
	}
	if total, avail, err := statfs(t.Root); err != nil {
		add("disk_space", false, fmt.Sprintf("statfs %s: %v", t.Root, err))
	} else if avail < minFree {
		add("disk_space", false, fmt.Sprintf("available %s < required %s (total %s)", formatBytes(avail), formatBytes(minFree), formatBytes(total)))
	} else {
		add("disk_space", true, fmt.Sprintf("available %s (total %s)", formatBytes(avail), formatBytes(total)))
	}

	// 4) 数据源可达性与恢复演练前提
	switch {
	case t.PG != nil:
		cli := p.PG
		if cli == nil {
			cli = NewExecPGClient()
		}
		if vers, err := cli.ToolVersions(ctx); err != nil {
			add("pg_tools", false, err.Error())
		} else {
			add("pg_tools", true, vers)
		}
		if conn, err := PGConnFromTarget(t); err != nil {
			add("pg_connect", false, err.Error())
		} else if err := cli.Ping(ctx, conn); err != nil {
			add("pg_connect", false, err.Error())
		} else {
			add("pg_connect", true, conn.String()+" reachable (password via secrets file, not output)")
		}
		if _, err := PGAdminConnFromTarget(t); err != nil {
			add("pg_restore_drill_credentials", false, err.Error())
		} else {
			add("pg_restore_drill_credentials", true, "superuser secret present for isolated scratch DB drill")
		}
	case t.SQLite != nil:
		ops := p.SQLite
		if ops == nil {
			ops = NewModerncSQLiteOps()
		}
		if st, err := ops.Inspect(ctx, t.SQLite.Path); err != nil {
			add("sqlite_readable", false, err.Error())
		} else {
			add("sqlite_readable", true, fmt.Sprintf("tables=%d memories=%d", st.Tables, st.Memories))
		}
	default:
		add("data_source", false, "no pg or sqlite backend recognized")
	}

	// 5) 归档边界（非 local 明确阻塞但不阻断程序升级；wired 但路径异常则失败）
	switch {
	case t.Archive.Backend != "" && t.Archive.Backend != "local":
		add("archive_boundary", true, fmt.Sprintf("blocked: remote archive backend %q not implemented (no remote backup, no tar masquerade)", t.Archive.Backend))
	case t.Archive.Wired:
		if isDir(t.Archive.Path) {
			add("archive_boundary", true, "local archive directory present: will be tarred into backup")
		} else {
			add("archive_boundary", false, "local archive path "+t.Archive.Path+" is not a directory")
		}
	default:
		add("archive_boundary", true, "local archive not configured/wired: nothing to back up")
	}

	if !res.OK {
		if d := firstFailedCheck(res); d != "" {
			res.Detail = d
		}
	}
	return res, nil
}
