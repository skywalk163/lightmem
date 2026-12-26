// T-1343：/readyz 高负载可用性回归测试（真实 sqliteBackend + 12 worker 持续混合读写）。
//
// 背景（T-1325 0.88 真机 soak）：sqliteBackend 用 MaxOpenConns(1) + 全局 b.mu 串行
// 所有 DB 访问；业务 Query（loadAll 全表 JSON 反序列化）与 Upsert（synchronous=full
// 落盘提交）长时间持锁。修复前数据库探针（Ping + readProbe）同样要抢 b.mu / 那一条
// 连接，在 2s readyzBudget 内间歇超时 → /readyz 503（T-1325 48/120 次切换被 precheck
// 拦下）。修复后探针对 sqlite 使用独立只读连接（WAL 并发读），不再与业务抢锁。
//
// 本文件同时是反证：把探针还原成抢 b.mu 的旧实现时，高负载下 Check 会超过 2s 预算
// 失败，本测试变红（见 .hive/summary.md 的修复前复现数据）。
package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	loadSeedRows        = 20000
	loadWorkers         = 12
	loadDuration        = 5 * time.Second
	loadProbeBudget     = readyzBudget           // 2s，与生产 /readyz 同口径
	loadProbeMaxElapsed = 500 * time.Millisecond // 修复后探针应远低于预算
)

// newLoadSQLiteBackend 构造与 soak 生产档位同口径的文件型 sqliteBackend
// （WAL + synchronous=full + busy_timeout=5000ms + FK），并预置 seedRows 行记忆。
func newLoadSQLiteBackend(t *testing.T, seedRows int) *sqliteBackend {
	t.Helper()
	dir := t.TempDir()
	cfg := &StorageConfig{SQLite: &SQLiteConfig{
		Path:              filepath.Join(dir, "load.sqlite"),
		WALMode:           true,
		FKEnabled:         true,
		Synchronous:       "full",
		BusyTimeoutMS:     5000,
		WALAutocheckpoint: 1000,
		CheckpointOnClose: true,
	}}
	raw, err := newSQLiteBackend(context.Background(), cfg)
	if err != nil {
		t.Fatalf("newSQLiteBackend(file): %v", err)
	}
	b, ok := raw.(*sqliteBackend)
	if !ok {
		t.Fatalf("backend 应为 *sqliteBackend，got %T", raw)
	}
	t.Cleanup(func() { _ = b.Close() })
	if seedRows > 0 {
		seedLoadMemories(t, b, seedRows)
	}
	return b
}

// seedLoadMemories 单事务批量灌入 seedRows 行（模拟 soak 长跑后期的数据规模）。
func seedLoadMemories(t *testing.T, b *sqliteBackend, n int) {
	t.Helper()
	tx, err := b.DB().Begin()
	if err != nil {
		t.Fatalf("seed begin: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO memories (memory_id, data) VALUES (?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("seed prepare: %v", err)
	}
	now := time.Now().UTC()
	payload := strings.Repeat("soak-payload-", 40)
	for i := 0; i < n; i++ {
		m := &Memory{
			MemoryID:   fmt.Sprintf("seed-%06d", i),
			TenantID:   "tenant-a",
			UserID:     "u1",
			Visibility: VisTenant,
			MemoryKind: KindFact,
			Fact:       fmt.Sprintf("seed-%06d soak 混合读写压测记忆 %s", i, payload),
			RecordedAt: now,
		}
		data, err := json.Marshal(m)
		if err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("seed marshal %d: %v", i, err)
		}
		if _, err := stmt.Exec(m.MemoryID, string(data)); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("seed insert %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		t.Fatalf("seed stmt close: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
}

// loadProbeStat 汇总负载期间探针结果。
type loadProbeStat struct {
	total     atomic.Int64
	ok        int64
	failed    int64
	maxElapse time.Duration
	sumElapse time.Duration
	failures  []string
	mu        sync.Mutex
}

func (s *loadProbeStat) record(elapsed time.Duration, err error) {
	s.total.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if elapsed > s.maxElapse {
		s.maxElapse = elapsed
	}
	s.sumElapse += elapsed
	if err != nil {
		s.failed++
		if len(s.failures) < 5 {
			s.failures = append(s.failures, fmt.Sprintf("after %dms: %v", elapsed.Milliseconds(), err))
		}
		return
	}
	s.ok++
}

// runLoadWorkers 起 12 个 worker 持续混合读写，直到 stop 关闭。
// 周期比例对齐 soak：5/8 全表 Query（search/recall）、3/8 写（Upsert）。
func runLoadWorkers(b *sqliteBackend, stop <-chan struct{}) *sync.WaitGroup {
	var wg sync.WaitGroup
	cycle := []string{"query", "upsert", "query", "query", "upsert", "query", "upsert", "query"}
	for wid := 0; wid < loadWorkers; wid++ {
		wid := wid
		wg.Add(1)
		go func() {
			defer wg.Done()
			seq := 0
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				op := cycle[i%len(cycle)]
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				switch op {
				case "query":
					needle := "soak"
					if i%3 == 0 {
						needle = fmt.Sprintf("seed-%06d", (wid*997+i)%loadSeedRows)
					}
					_, _ = b.Query(ctx, QueryParams{
						TenantID: "tenant-a", Viewer: "u1", Text: needle, TopK: 5,
					})
				case "upsert":
					seq++
					m := &Memory{
						MemoryID:   fmt.Sprintf("live-w%02d-%06d", wid, seq),
						TenantID:   "tenant-a",
						UserID:     "u1",
						Visibility: VisTenant,
						MemoryKind: KindFact,
						Fact:       fmt.Sprintf("live-w%02d-%06d soak fresh write payload", wid, seq),
						RecordedAt: time.Now().UTC(),
					}
					_ = b.Upsert(ctx, m)
				}
				cancel()
			}
		}()
	}
	return &wg
}

// TestReadyzProbe_HighLoadSQLiteStaysReady 是 T-1343 的主回归用例：
// 在 12 worker 持续压测下，ReadinessProbe.Check 在 2s 预算内必须全部成功且低延迟，
// /readyz HTTP 端点恒 200；同时不改变语义（表缺失/关闭仍 503，见 health_probe_test.go）。
func TestReadyzProbe_HighLoadSQLiteStaysReady(t *testing.T) {
	b := newLoadSQLiteBackend(t, loadSeedRows)
	probe := NewBackendProbe(b, "solo")
	handler := ReadyzHandler(probe)

	stop := make(chan struct{})
	wg := runLoadWorkers(b, stop)
	// 等 worker 真正把锁压起来，再开始采样探针。
	time.Sleep(150 * time.Millisecond)

	stat := &loadProbeStat{}
	probeStop := make(chan struct{})
	var probeWG sync.WaitGroup
	probeWG.Add(1)
	go func() {
		defer probeWG.Done()
		for {
			select {
			case <-probeStop:
				return
			default:
			}
			ctx, cancel := context.WithTimeout(context.Background(), loadProbeBudget)
			start := time.Now()
			err := probe.Check(ctx)
			cancel()
			stat.record(time.Since(start), err)
			time.Sleep(10 * time.Millisecond)
		}
	}()

	// 负载期间通过 HTTP 端点验证 /readyz 始终 200（与 gateway precheck 同口径）。
	var httpChecks, httpBad atomic.Int64
	var httpWrong []string
	var httpMu sync.Mutex
	deadline := time.After(loadDuration)
	httpClient := &http.Client{Timeout: loadProbeBudget}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	httpStop := make(chan struct{})
	var httpWG sync.WaitGroup
	httpWG.Add(1)
	go func() {
		defer httpWG.Done()
		for {
			select {
			case <-httpStop:
				return
			default:
			}
			resp, err := httpClient.Get(srv.URL + "/readyz")
			httpChecks.Add(1)
			if err != nil {
				httpBad.Add(1)
				httpMu.Lock()
				if len(httpWrong) < 5 {
					httpWrong = append(httpWrong, err.Error())
				}
				httpMu.Unlock()
			} else {
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					httpBad.Add(1)
					httpMu.Lock()
					if len(httpWrong) < 5 {
						httpWrong = append(httpWrong, fmt.Sprintf("status=%d", resp.StatusCode))
					}
					httpMu.Unlock()
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	<-deadline
	close(probeStop)
	probeWG.Wait()
	close(httpStop)
	httpWG.Wait()
	close(stop)
	wg.Wait()

	total := stat.total.Load()
	t.Logf("load probe: total=%d ok=%d failed=%d max=%s avg=%s",
		total, stat.ok, stat.failed, stat.maxElapse,
		time.Duration(int64(stat.sumElapse)/maxInt64(total, 1)))
	t.Logf("http /readyz: checks=%d bad=%d", httpChecks.Load(), httpBad.Load())

	if total < 20 {
		t.Fatalf("探针采样过少：%d（负载/调度异常）", total)
	}
	if stat.failed > 0 {
		t.Fatalf("高负载下 ReadinessProbe.Check 失败 %d/%d：%s",
			stat.failed, total, strings.Join(stat.failures, " | "))
	}
	if stat.maxElapse > loadProbeMaxElapsed {
		t.Fatalf("高负载下探针最慢 %s，超过回归阈值 %s", stat.maxElapse, loadProbeMaxElapsed)
	}
	if httpBad.Load() > 0 {
		t.Fatalf("高负载下 /readyz 非 200：%d/%d：%s",
			httpBad.Load(), httpChecks.Load(), strings.Join(httpWrong, " | "))
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// 语义守卫（负载测试文件内独立一条，避免只测性能丢了“不谎报”）：文件型 DB 走独立
// 探针连接后，表缺失与后端关闭仍必须 503。
func TestReadyzProbe_FileDBMissingTableOrClosedStill503(t *testing.T) {
	b := newLoadSQLiteBackend(t, 0)
	probe := NewBackendProbe(b, "solo")
	if err := probe.Check(context.Background()); err != nil {
		t.Fatalf("空表应就绪: %v", err)
	}
	if _, err := b.db.Exec(`DROP TABLE memories`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	err := probe.Check(context.Background())
	if err == nil {
		t.Fatalf("文件型 DB 缺表应报错（探针不得谎报 200）")
	}
	rec := httptest.NewRecorder()
	ReadyzHandler(probe).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("缺表 /readyz = %d, want 503", rec.Code)
	}

	b2 := newLoadSQLiteBackend(t, 0)
	p2 := NewBackendProbe(b2, "solo")
	if err := p2.Check(context.Background()); err != nil {
		t.Fatalf("关闭前应就绪: %v", err)
	}
	if err := b2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := p2.Check(context.Background()); err == nil {
		t.Fatalf("关闭后应报错（探针不得谎报 200）")
	}
}
