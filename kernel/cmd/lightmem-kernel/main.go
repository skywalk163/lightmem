// lightmem-kernel 生产级入口（R9-A 重写）
// 用法：
//
//	lightmem-kernel -profile ../profiles/lims-family.profile.yaml -listen :8080
//	lightmem-kernel -embedder vector -vector-meta eval/vectors/vectors_meta.json ...
//	lightmem-kernel -pprof -listen :18080
//
// 相对 R8 骨架（d1e458f）的增量（任务书 §1.A）：
//   - graceful shutdown（SIGTERM/SIGINT → http.Server.Shutdown → drain consolidate → 关后端）
//   - 中间件链：Logging → Metrics → Recover → TraceID → Auth → RequireIdentity → 业务路由
//     （R21-B：Auth/RequireIdentity 默认透传，未配置 token 时与 R9-A 行为逐位一致）
//   - /metrics 升级：默认输出 Prometheus 文本（R9 指标 + 既有 lims_* 指标）；?format=json 保留旧 JSON
//   - /healthz 升级：JSON {status, backend, embedder, last_consolidate}
//   - -embedder hash|vector（默认 hash 占位，零依赖启动）
//   - -pprof（默认关闭）、-shutdown-timeout（默认 10s）
//
// 红线（任务书 §1.A.2）：
//   - 默认态（无 flag 变更）下启动行为与原骨架逐位兼容：同端口、同业务路由、同 SQLite fallback
//   - 不改 kernel/router.go（本文件只在外层 mux 追加 /healthz 与拦截 /metrics，不触碰业务路由）
//   - 不改 Memory / RouterContext / RecalledCandidate 字段语义
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lightmem/kernel"
	"github.com/lightmem/kernel/cmd/lightmem-kernel/ownership"
	"github.com/lightmem/kernel/jepaplugin"
)

const (
	defaultVectorMatrix = "eval/vectors/vectors.npy"
	defaultVectorMeta   = "eval/vectors/vectors_meta.json"
	defaultVectorIndex  = "eval/vectors/vectors_index.jsonl"
)

func main() {
	// R29-T0 PE-1：进程启动时刻（/healthz.started_at；一眼看出「刚重启过」）。
	procStart := time.Now()
	profilePath := flag.String("profile", "../profiles/lims-family.profile.yaml", "path to lims-*.profile.yaml")
	listen := flag.String("listen", ":8080", "listen address")
	backendOverride := flag.String("backend-override", "", "override storage backend for skeleton run (sqlite)")
	embedderMode := flag.String("embedder", "hash", "embedder mode: hash (default, zero-dep) | vector (BGE-m3 static)")
	vectorMatrix := flag.String("vector-matrix", defaultVectorMatrix, "path to .npy vector matrix (used when -embedder vector)")
	vectorMeta := flag.String("vector-meta", defaultVectorMeta, "path to vector metadata json (used when -embedder vector)")
	vectorIndex := flag.String("vector-index", defaultVectorIndex, "path to text index jsonl (used when -embedder vector)")
	pprofOn := flag.Bool("pprof", false, "enable /debug/pprof endpoints (default false)")
	metricsOn := flag.Bool("metrics", true, "expose /metrics endpoint (default true)")
	shutdownTimeout := flag.Duration("shutdown-timeout", 10*time.Second, "graceful shutdown timeout")
	// R22.2/R22.3：管理 API 独立端口。空 = 不启用（零回归，缺省行为不变）。
	adminListen := flag.String("admin-listen", "", "enable admin API (R22.2) on this address, e.g. 127.0.0.1:8090 (recommended loopback only); empty = disabled")
	// R29-T0 S0 接缝：排水未完成标记 / 启动自检的数据目录（与记忆同卷，非 /tmp）。
	// 空 = 不执行启动自检（默认关，逐位保持 c203db8 行为）；E 线硬化读取标记。
	dataDir := flag.String("data-dir", "", "data directory for drain markers / boot self-check (empty = disabled)")
	// 安全护栏逃生阀（2026-11-02）：非回环 + 无 token 默认拒绝启动；
	// 内网隔离环境确有需要时显式加此参数，把「裸奔」变成一个必须写出名字的动作。
	allowInsecureOpen := flag.Bool("allow-insecure-open", false,
		"允许在非回环地址且无 token 的情况下启动（危险：记忆库将对本机以外完全开放）")
	// T-1235：可选持久任务画布，默认关（显式 -task-canvas 或 LIMS_TASK_CANVAS=1 才装配）。
	// 使用现有 SQLite *sql.DB 的 additive 新表；不新建 DB 文件，不改旧表。
	taskCanvasOn := flag.Bool("task-canvas", false, "enable optional persistent task canvas (default false; sqlite backend; refs use storage.archive.path)")
	// T-1239：可选召回预算 + Loadout + Skill 治理路由，默认关（显式 -loadout-budget 或 LIMS_LOADOUT_BUDGET=1 才装配）。
	loadoutBudgetOn := flag.Bool("loadout-budget", false, "enable T-1239 recall budget/loadout routes plus Skill assets/governance (default false)")
	// T-1273：可选 JEPA 视觉插件，默认关（profile plugins.jepa.enabled / -plugin-jepa / LIGHTMEM_PLUGIN_JEPA=1 才装配）。
	// 关闭时不读端点配置、不建客户端、不注册 /plugins/jepa/* 路由（零行为变化）。
	pluginJEPA := flag.Bool("plugin-jepa", false, "enable optional JEPA vision plugin (default false; profile plugins.jepa.enabled or LIGHTMEM_PLUGIN_JEPA=1)")
	jepaEndpoint := flag.String("jepa-endpoint", "", "JEPA vision plugin endpoint override (default http://127.0.0.1:8080; env LIGHTMEM_JEPA_ENDPOINT)")
	jepaTimeoutMS := flag.Int("jepa-timeout-ms", 0, "JEPA vision plugin request timeout in milliseconds (default 12000; env LIGHTMEM_JEPA_TIMEOUT_MS)")
	// 第二层蓝绿（T-1269）：显式写者角色；缺省空 = 旧单进程行为逐位不变。
	// active    = 必须立刻拿到 writer lease，否则拒绝启动（防双写者）；
	// standby   = 只读候选，lease 释放后自动接管并启动后台任务；
	// candidate = 严格只读候选：拒绝写请求、不启动任何后台任务、不抢 lease。
	writerRole := flag.String("writer-role", "", "blue/green writer role: empty=legacy default | active | standby | candidate")
	writerLeaseFile := flag.String("writer-lease-file", "", "shared writer lease file path (required for active/standby; optional for candidate)")
	flag.Parse()

	role := strings.ToLower(strings.TrimSpace(*writerRole))
	switch role {
	case "", "active", "standby", "candidate":
	default:
		log.Fatalf("[boot] unknown -writer-role %q (want active|standby|candidate or empty)", *writerRole)
	}
	if (role == "active" || role == "standby") && strings.TrimSpace(*writerLeaseFile) == "" {
		log.Fatalf("[boot] -writer-role=%s requires -writer-lease-file", role)
	}
	if role == "" && strings.TrimSpace(*writerLeaseFile) != "" {
		log.Fatalf("[boot] -writer-lease-file requires -writer-role")
	}

	// 1) 装配 profile
	p, err := kernel.LoadProfile(*profilePath, os.Getenv)
	if err != nil {
		log.Fatalf("[boot] %v", err)
	}
	log.Printf("[boot] profile=%s backend=%s tier=%s", p.Profile, p.StorageBackend, p.Profile)

	// 1b) T-1273：装配可选 JEPA 插件配置（profile plugins.jepa < env < 显式 flag）。
	//     默认 enabled=false；关闭时不读取/校验端点配置（LoadConfig 提前返回）。
	jepaCfg, jepaErr := jepaplugin.LoadConfig(*profilePath, os.Getenv)
	if jepaErr != nil {
		log.Fatalf("[boot] jepa plugin config: %v", jepaErr)
	}
	jepaFlagSet := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { jepaFlagSet[f.Name] = true })
	if jepaFlagSet["plugin-jepa"] {
		jepaCfg.Enabled = *pluginJEPA
	}
	if jepaFlagSet["jepa-endpoint"] && *jepaEndpoint != "" {
		jepaCfg.Endpoint = *jepaEndpoint
	}
	if jepaFlagSet["jepa-timeout-ms"] && *jepaTimeoutMS != 0 {
		jepaCfg.Timeout = time.Duration(*jepaTimeoutMS) * time.Millisecond
	}
	if jepaCfg.Enabled {
		if err := jepaCfg.Validate(); err != nil {
			log.Fatalf("[boot] jepa plugin config: %v", err)
		}
	}

	if *backendOverride != "" {
		if *backendOverride != "sqlite" {
			log.Fatalf("[boot] unknown backend-override %q (only sqlite)", *backendOverride)
		}
		log.Printf("[WARN] overriding storage_backend %s -> sqlite (skeleton only)", p.StorageBackend)
		p.StorageBackend = kernel.BackendSQLite
	}

	// 2) 装配存储后端
	backend, err := kernel.NewStorageBackend(context.Background(), p)
	if err != nil {
		log.Fatalf("[boot] %v", err)
	}

	// 3) 装配 API server + embedder + 生命周期策略 + rank fusion
	srv := kernel.NewAPIServer(p, backend)
	dim := 1024
	if p.Storage != nil && p.Storage.Embedding != nil && p.Storage.Embedding.Dimensions > 0 {
		dim = p.Storage.Embedding.Dimensions
	}

	embedderName := "hash"
	// R29-T0 接线（PE-C1）：把 embed 函数保留为变量，供维护调度器的生命周期
	// 引擎集（L-248）复用——与 APIServer 用的是**同一个** embedder，不另造。
	var embedFn func(string) ([]float32, error)
	switch strings.ToLower(*embedderMode) {
	case "hash":
		embedFn = kernel.HashEmbedder(dim)
		srv.SetEmbedder(embedFn)
	case "vector":
		ve, verr := kernel.NewVectorEmbedder(kernel.VectorEmbedderConfig{
			MatrixPath: *vectorMatrix,
			MetaPath:   *vectorMeta,
			IndexPath:  *vectorIndex,
		})
		if verr != nil {
			_ = backend.Close()
			log.Fatalf("[boot] -embedder vector failed (%v); retry with -embedder hash", verr)
		}
		embedFn = ve.Embed
		srv.SetEmbedder(ve.Embed)
		embedderName = ve.Name()
		log.Printf("[boot] vector embedder loaded: %s dim=%d count=%d",
			ve.Name(), ve.Dim(), ve.Count())
	default:
		_ = backend.Close()
		log.Fatalf("[boot] unknown -embedder %q (want hash|vector)", *embedderMode)
	}

	srv.SetLayerPolicy(kernel.DefaultLayerPolicy())
	srv.SetRankFusion(kernel.DefaultRankFusion())

	// R22.2/R22.3：启用管理 API 时，把后端 DB 注入 APIServer（/admin 路由据此注册）。
	// 缺省 -admin-listen 为空 = 不注入 = /admin 不暴露（接线默认关，零回归）。
	if *adminListen != "" {
		dp, ok := backend.(kernel.DBProvider)
		if !ok {
			_ = backend.Close()
			log.Fatalf("[boot] -admin-listen requires a backend exposing DB(); got %T (sqlite supported)", backend)
		}
		// 确保 auth 表存在（R22 验收暴露：SetAuthDB 只挂 AdminStore，不建表）。
		// 不建表会让管理 API 首次调用报 "no such table"，此处显式幂等建表。
		actx, acancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := kernel.EnsureAuthTables(actx, dp.DB()); err != nil {
			acancel()
			_ = backend.Close()
			log.Fatalf("[boot] ensure auth tables: %v", err)
		}
		acancel()
		srv.SetAuthDB(dp.DB())
		// R22 验收暴露的接线缺口：DB token 表（agent_tokens/auth_tokens）此前只对
		// admin API 生效，业务端点（/mcp、REST）从未走它。此处注入 dbAuthenticator，
		// 使签发的 token 能真正鉴权业务请求。
		// 注：若 profile 显式配置了外部认证器（ory_kratos/sso），后执行的 ConfigureAuth
		// 会覆盖它（外部 IdP 优先）；未配置则 DB token 认证生效，覆盖 legacy 静态表路径。
		kernel.SetAuthenticator(kernel.NewDBAuthenticator(dp.DB(), "sqlite"))
		log.Printf("[boot] admin API enabled + DB token auth wired — listen on %s", *adminListen)
	}

	// 4) 后台整合 worker（启动前挂 R9-A consolidate 时间戳回调）
	cons := kernel.NewConsolidator(backend)
	if v := os.Getenv("LIMS_CONSOLIDATE_INTERVAL"); v != "" {
		if d, derr := time.ParseDuration(v); derr == nil && d > 0 {
			cons.SetInterval(d)
		} else {
			log.Printf("[boot] invalid LIMS_CONSOLIDATE_INTERVAL=%q, using default", v)
		}
	}

	// 5) 进程级指标注册表 + consolidate 时间戳回填
	metrics := kernel.NewServerMetrics()
	cons.SetOnRunOnce(func(rep kernel.ConsolidationReport) {
		metrics.RecordConsolidate(rep.RanAt)
	})

	// R29-D（PB-1，修 L-247）：后台上下文**提前**创建——access-flush、整合、
	// 维护调度器共用同一个 bgCtx，关闭时统一取消；此前 flush 用
	// context.Background()，进程关闭时它仍可能在写库（use-after-close 风险）。
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	// bgWG 记账「后台常驻循环」（整合 worker / access-flush 定时器），
	// 供排水阶段等待其返回（PB-4）。
	var bgWG sync.WaitGroup

	// 5b) R24-C：访问追踪器（L-223）+ 生命周期引擎（L-224）接线。
	//     **默认全关**：两个开关皆未设时不注入、不注册路由、不起定时器，
	//     逐位保持 c908091 行为（红线：新能力默认关）。
	//
	//     与 A 线的接缝：A 线已在 RecallAndFuse 返回前调用 s.NoteRecall(ids)，
	//     且 access==nil 时 no-op；这里注入 tracker 后即自动承接命中计数。
	//     `router_mem.go` 归 A 线独占，C 线不改它。
	accessTracker := kernel.NewAccessTracker(accessTrackerCapacity())
	if os.Getenv("LIMS_ACCESS_TRACK") == "1" {
		srv.SetAccessTracker(accessTracker)
		log.Printf("[boot] R24-C access tracker enabled (capacity=%d, tau=7d)", accessTrackerCapacity())
	}
	// 5c) 访问计数落库定时器（默认关；空/非法值=不启用）
	//     R29-D（PB-1）：纳入 bgCtx（关闭时随上下文退出），并由 bgWG 记账；
	//     **未设 env 仍不创建 goroutine**（红线④：默认关逐位一致）。
	if role == "" && os.Getenv("LIMS_ACCESS_FLUSH_INTERVAL") != "" {
		if v := os.Getenv("LIMS_ACCESS_FLUSH_INTERVAL"); true {
			if d, derr := time.ParseDuration(v); derr == nil && d > 0 {
				bgWG.Add(1)
				go func() {
					defer bgWG.Done()
					ticker := time.NewTicker(d)
					defer ticker.Stop()
					for {
						select {
						case <-bgCtx.Done():
							log.Printf("[access] flush timer stopped: %v", bgCtx.Err())
							return
						case <-ticker.C:
							if n, err := accessTracker.Flush(bgCtx, backend, ""); err != nil {
								log.Printf("[access] flush failed: %v", err)
							} else if n > 0 {
								log.Printf("[access] flushed %d memories", n)
							}
						}
					}
				}()
				log.Printf("[boot] R24-C access flush timer enabled: %s", d)
			} else {
				log.Printf("[boot] invalid LIMS_ACCESS_FLUSH_INTERVAL=%q, disabled", v)
			}
		}
	}

	// T-1269：writer 模式的一代后台循环启动器（consolidate + access-flush +
	// maintenance/lifecycle）。只有持有 writer lease 的槽才会调用；候选只读槽
	// 完全不启动这些会写库的 goroutine。默认 role=="" 走原路径，不经过这里。
	startBackground := func(ctx context.Context, wg *sync.WaitGroup) *kernel.Maintenance {
		wg.Add(1)
		go func() { defer wg.Done(); cons.Start(ctx) }()
		if v := os.Getenv("LIMS_ACCESS_FLUSH_INTERVAL"); v != "" {
			if d, derr := time.ParseDuration(v); derr == nil && d > 0 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ticker := time.NewTicker(d)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							log.Printf("[access] flush timer stopped: %v", ctx.Err())
							return
						case <-ticker.C:
							if n, err := accessTracker.Flush(ctx, backend, ""); err != nil {
								log.Printf("[access] flush failed: %v", err)
							} else if n > 0 {
								log.Printf("[access] flushed %d memories", n)
							}
						}
					}
				}()
				log.Printf("[boot] R24-C access flush timer enabled: %s", d)
			} else {
				log.Printf("[boot] invalid LIMS_ACCESS_FLUSH_INTERVAL=%q, disabled", v)
			}
		}
		deps := kernel.MaintenanceDeps{
			Backend:      backend,
			Embedder:     embedFn,
			Consolidator: cons,
			Logf:         log.Printf,
		}
		cfg := kernel.MaintenanceConfigFromEnv(os.Getenv, deps)
		if len(kernel.DefaultMaintenanceJobs(cfg)) > 0 {
			m := kernel.StartMaintenanceAuto(ctx, deps)
			if m != nil {
				kernel.SetMaintenanceMetrics(metrics)
				log.Printf("[boot] maintenance scheduler started lifecycle=%s engines=%v window=%s",
					cfg.LifecycleInterval, cfg.LifecycleEngines, cfg.LifecycleWindow)
			}
			return m
		}
		return nil
	}
	var supervisor *writerSupervisor
	if role != "" {
		owner := "lightmem-kernel"
		if h, herr := os.Hostname(); herr == nil && h != "" {
			owner = h
		}
		owner = fmt.Sprintf("%s:%d", owner, os.Getpid())
		supervisor = newWriterSupervisor(role, *writerLeaseFile, owner, startBackground)
	}
	// 5d) B/C 两线的管理端点：按开关自注册（默认不启用 → routeHooks 为空 → 零回归）。
	if os.Getenv("LIMS_ADMIN_REINDEX") == "1" {
		kernel.EnableReindexRoutes(srv) // B 线：/admin/reconcile、/admin/reindex
		log.Printf("[boot] R24-B reindex admin endpoints enabled")
	}
	if os.Getenv("LIMS_LIFECYCLE_INTERVAL") != "" || os.Getenv("LIMS_ADMIN_LIFECYCLE") == "1" {
		kernel.EnableLifecycleRoutes(srv) // C 线：/admin/lifecycle/run
		log.Printf("[boot] R24-C lifecycle admin endpoint enabled")
	}
	// 5e) T-1235：可选持久任务画布（默认关 → routeHooks 为空、行为零回归）。
	// 开启后复用既有 SQLite *sql.DB 上的 additive task_canvas_* 新表；
	// 原文走 storage.archive.path 的 LocalRefStore（未配置时仅元数据可用）。
	if *taskCanvasOn || os.Getenv("LIMS_TASK_CANVAS") == "1" {
		var refStore kernel.RefStore
		if p.Storage != nil && p.Storage.Archive != nil && p.Storage.Archive.Path != "" {
			rs, rsErr := kernel.NewLocalRefStore(p.Storage.Archive)
			if rsErr != nil {
				_ = backend.Close()
				log.Fatalf("[boot] task canvas refstore: %v", rsErr)
			}
			refStore = rs
		}
		svc, tcErr := kernel.NewTaskCanvasService(context.Background(), backend, refStore, kernel.TaskCanvasOptions{})
		if tcErr != nil {
			_ = backend.Close()
			log.Fatalf("[boot] task canvas: %v", tcErr)
		}
		kernel.EnableTaskCanvas(svc)
		log.Printf("[boot] task canvas enabled (backend=%s, ref_store_configured=%v)", backend.Name(), refStore != nil)
	}

	// 5f) T-1239：召回硬预算 + Loadout 装配 + T-1237/T-1238 Skill 资产/治理路由。
	// 默认关：不设该开关时 routeHooks 为空、旧 /tools/memory/recall 与 /search 零回归。
	if *loadoutBudgetOn || os.Getenv("LIMS_LOADOUT_BUDGET") == "1" {
		loadoutStore, lsErr := kernel.NewLoadoutStore(backend)
		if lsErr != nil {
			_ = backend.Close()
			log.Fatalf("[boot] loadout store: %v", lsErr)
		}
		if lsErr := loadoutStore.EnsureTables(context.Background()); lsErr != nil {
			_ = backend.Close()
			log.Fatalf("[boot] loadout tables: %v", lsErr)
		}
		budgetSvc, rbErr := kernel.NewBudgetRecallService(srv, loadoutStore, nil)
		if rbErr != nil {
			_ = backend.Close()
			log.Fatalf("[boot] recall budget service: %v", rbErr)
		}
		kernel.EnableSkillRoutes(srv)
		kernel.EnableAssetGovernanceRoutes(srv)
		kernel.EnableLoadoutRoutes(srv, loadoutStore)
		kernel.EnableRecallBudgetRoutes(srv, budgetSvc)
		log.Printf("[boot] T-1239 recall budget/loadout/skill-governance routes enabled (backend=%s; token budget requires injected TokenCounter)", backend.Name())
	}

	// 5g) T-1273：可选 JEPA 视觉插件（默认关：未启用时 routeHooks 不变，既有端点零回归）。
	//     启用后仅在 srv.Handler() 内追加 /plugins/jepa/{health,embed,similarity}；
	//     外层 mux 的 Auth/RequireIdentity/Logging/Metrics 中间件链自动覆盖新路由。
	if jepaCfg.Enabled {
		if err := jepaplugin.Enable(jepaCfg); err != nil {
			_ = backend.Close()
			log.Fatalf("[boot] jepa plugin enable: %v", err)
		}
		log.Printf("[boot] T-1273 JEPA plugin enabled endpoint=%s timeout=%s",
			jepaplugin.NormalizeEndpoint(jepaCfg.Endpoint), jepaCfg.Timeout)
	}

	// R29-T0 S0 接缝：启动自检（E 线硬化；默认关，需 -data-dir 才执行）。
	// R29-T0 PE-1：结果**保留到 main 局部**并接入 /healthz（设计稿 §3.2.3）。
	// 位置：必须在 mux 装配**之前**（/healthz 注册要用它）。
	// 默认关：*dataDir 为空 → bootRep 保持 nil → /healthz 不增任何字段
	// （与 c203db8 逐字节一致，红线④）。
	var bootRep *kernel.BootReport
	if *dataDir != "" {
		br, berr := kernel.RunBootReport(context.Background(), backend, *dataDir)
		if berr != nil {
			// B2：缺表/缺列 → 启动自检失败，必须阻断（不得带病上线）。
			_ = backend.Close()
			log.Fatalf("[boot] boot report: %v", berr)
		}
		bootRep = br
		if br.Unfinished != "" {
			log.Printf("[boot] WARN: unfinished drain tasks from prior run: %s", br.Unfinished)
		}
		// 设计稿 §3.4.4 目标形态：一行结构化 recovery report。
		log.Printf("[boot] recovery report: backend=%s table=%s columns=%s rows=%d "+
			"version_match=%v restore_point=%q unfinished=%q durability=%s",
			br.Backend, br.Table, br.Columns, br.Rows, br.VersionMatch,
			br.RestorePoint, br.Unfinished, br.Durability)
	}

	// 6) 装配 HTTP mux：外层 mux 承载 /healthz、/metrics、pprof；
	//    业务路由整体挂载到 "/"（逐位保留 router.go 全部端点）。
	//
	// R29-T0 PE-1：/healthz 增量字段（设计稿 §3.2.3）。
	// 装饰器只在 bootRep != nil（= 显式配了 -data-dir）时注入 schema_*/rows/
	// restore_point/version；**未配 → 返回原 handler，输出逐字节不变**（红线④）。
	// started_at / last_lifecycle_run 恒可提供（进程启动时刻；生命周期默认关 → 零值不输出）。
	healthzOpts := &kernel.HealthzOptions{StartedAt: procStart}
	if bootRep != nil {
		healthzOpts.BootReport = bootRep
	}
	// last_lifecycle_run：请求时实时读取（调度器在 mux 之后启动；默认关 → 零值不输出）。
	healthzOpts.LifecycleRunFn = kernel.LastLifecycleRun
	mux := http.NewServeMux()
	healthzHandler := kernel.HealthzWithOptions(
		kernel.HealthzHandler(srv, backend, embedderName, metrics), healthzOpts)
	if supervisor != nil {
		healthzHandler = withWriterHealth(healthzHandler, supervisor.gate, backendDataIdentity(p))
	}
	mux.Handle("/healthz", healthzHandler)
	if *metricsOn {
		mux.Handle("/metrics", metricsHandler(metrics))
	}
	if *pprofOn {
		log.Printf("[boot] pprof enabled on /debug/pprof/")
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	// R29-T0 S0 接缝：存活/就绪探针端点（免鉴权，见 kernel/auth.go 豁免）。
	// /livez 立即 200；/readyz 探后端 Ping，失败 503（无 TTL 缓存，B 线硬化）。
	mux.Handle("/livez", kernel.LivezHandler())
	mux.Handle("/readyz", kernel.ReadyzHandler(kernel.NewBackendProbe(backend, embedderName)))
	mux.Handle("/", srv.Handler())

	// 6b) R21-B：鉴权装配（task book §3.1/§五 B 线）。
	//     token 源：env LIMS_AGENT_TOKENS（JSON 或文件路径）优先，
	//     回落 profile auth.agent_tokens；两者皆无 = 透传（红线④，与 R20 逐位一致）。
	//     配置损坏 → fail-fast（绝不带病启动后静默无鉴权）。
	if err := kernel.ConfigureAuth(kernel.AuthOptions{ProfilePath: *profilePath}); err != nil {
		_ = backend.Close()
		log.Fatalf("[boot] auth config: %v", err)
	}

	mws := []kernel.Middleware{
		kernel.LoggingMiddleware,
		kernel.MetricsMiddleware(metrics),
		kernel.RecoverMiddleware,
		kernel.TraceIDMiddleware,
		kernel.AuthMiddleware,
		kernel.RequireIdentity,
	}
	if supervisor != nil {
		mws = append(mws, supervisor.gate.Middleware)
	}
	handler := kernel.WithMiddleware(mux, mws...)

	// 7) 后台整合 goroutine（R29-D PB-4：由 bgWG 记账，排水阶段等它返回）
	//    writer 模式（active/standby/candidate）由 supervisor 按 lease 决定是否启动；
	//    默认 role=="" 保持原路径逐位不变。
	var maint *kernel.Maintenance
	if supervisor == nil {
		bgWG.Add(1)
		go func() { defer bgWG.Done(); cons.Start(bgCtx) }()

		// R29-T0 接线（PE-C2，修 L-248）：维护调度器。
		// **默认关**：不设 LIMS_LIFECYCLE_INTERVAL / LIMS_MAINTENANCE_INTERVAL 时
		// DefaultMaintenanceJobs 返回空 → 不启动调度器、不创建任何 goroutine，
		// 行为与 c203db8 逐位一致（红线④）。
		// 设了 LIMS_LIFECYCLE_INTERVAL → 生命周期引擎集真起定时器（L-248 关闭）。
		{
			deps := kernel.MaintenanceDeps{
				Backend:      backend,
				Embedder:     embedFn,
				Consolidator: cons,
				Logf:         log.Printf,
			}
			cfg := kernel.MaintenanceConfigFromEnv(os.Getenv, deps)
			if len(kernel.DefaultMaintenanceJobs(cfg)) > 0 {
				maint = kernel.StartMaintenanceAuto(bgCtx, deps)
				if maint != nil {
					// §10：指标接收器由 T0 注入一次，C/D 只调用不自建注册表。
					kernel.SetMaintenanceMetrics(metrics)
					log.Printf("[boot] maintenance scheduler started lifecycle=%s engines=%v window=%s",
						cfg.LifecycleInterval, cfg.LifecycleEngines, cfg.LifecycleWindow)
				}
			}
		}
	} else {
		if err := supervisor.Start(); err != nil {
			_ = backend.Close()
			if errors.Is(err, ownership.ErrHeld) {
				log.Fatalf("[boot] writer role %s: another writer holds lease %s; refusing to start second writer", role, *writerLeaseFile)
			}
			log.Fatalf("[boot] writer role %s: %v", role, err)
		}
	}

	// R29-T0 接线（PE-D1，§7.1 两阶段排水）：排水器 + 阶段注册。
	// 默认关：未注册任何阶段时 Run 立即返回 true，不会触发 os.Exit(1)（B4 不生效）。
	drainer := kernel.NewDrainer(*shutdownTimeout, log.Printf)
	drainer.SetTimeoutCounter(metrics) // PB-3b：drain_timeouts_total
	if supervisor != nil {
		drainer.Add("background", func(ctx context.Context) error {
			return supervisor.runner.WaitBackground(ctx)
		})
		drainer.Add("maintenance", func(ctx context.Context) error {
			return supervisor.runner.WaitMaintenance(ctx)
		})
	} else {
		drainer.Add("background", func(ctx context.Context) error {
			// 等整合 worker 与 access-flush 定时器返回（bgWG 记账）。
			done := make(chan struct{})
			go func() { bgWG.Wait(); close(done) }()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if maint != nil {
			drainer.Add("maintenance", func(ctx context.Context) error {
				return maint.Wait(ctx) // 等当前维护轮次结束（不启新轮由 Stop 保证）
			})
		}
	}

	// 7.5) 安全护栏（fail-closed）：非回环监听 + token 表为空 = 拒绝启动。
	//
	// 两个默认值单独看都合理，叠起来就是一个开放的记忆库：
	//   -listen 默认 ":8080"（= 0.0.0.0），而 auth 的「未配置 LIMS_AGENT_TOKENS 时透传」
	//   会让所有请求无需凭据即可读写记忆。记忆里是架构决策与客户背景，不能这样对外。
	// 逃生阀 -allow-insecure-open 保证高级用法不被剥夺，但必须显式声明。
	if !kernel.IsLoopbackAddr(*listen) && kernel.AgentTokenCount() == 0 && !*allowInsecureOpen {
		log.Fatalf("[boot] 拒绝启动：监听 %q（非回环）但未配置任何 agent token。\n"+
			"        记忆服务不能裸奔。二选一：\n"+
			"          1) 只在本机用：  -listen 127.0.0.1:8080\n"+
			"          2) 配置 token：   LIMS_AGENT_TOKENS=<agent-tokens.json>\n"+
			"                            （签发：python3 integrations/agent-onboarding/issue_token.py）\n"+
			"        已确认风险、确实要在内网无鉴权开放：追加 -allow-insecure-open", *listen)
	}
	if !kernel.IsLoopbackAddr(*listen) && kernel.AgentTokenCount() == 0 {
		log.Printf("[boot][WARN] 已按 -allow-insecure-open 在 %q 上无鉴权启动，"+
			"任何能访问该端口的人都可以读写全部记忆", *listen)
	}

	// 8) HTTP server
	server := &http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// R22.3：管理 API 独立端口。建议仅绑定回环；adminGuard 默认已拒绝非回环来源。
	var adminServer *http.Server
	if ah := srv.AdminHandler(); ah != nil {
		adminServer = &http.Server{
			Addr:              *adminListen,
			Handler:           ah,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("[boot] admin api listening on %s", *adminListen)
			if err := adminServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("[admin] %v", err)
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	if supervisor != nil {
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGUSR2)
	} else {
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("[boot] listening on %s", *listen)
		errCh <- server.ListenAndServe()
	}()

	log.Printf("[boot] embedder=%s metrics=%v pprof=%v shutdown-timeout=%s",
		embedderName, *metricsOn, *pprofOn, *shutdownTimeout)

	if supervisor == nil {
		select {
		case err := <-errCh:
			bgCancel()
			_ = backend.Close()
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("[serve] %v", err)
			}
		case sig := <-sigCh:
			log.Printf("[shutdown] received signal %s, graceful draining (timeout=%s)", sig, *shutdownTimeout)
			// R29-D（PB-3a）：关闭开始即落「未完成排水」标记（正常关闭会清理；
			// 超时/崩溃路径保留，供 E 线启动自检读取并告警）。
			if *dataDir != "" {
				if merr := kernel.MarkUnfinished(*dataDir, "shutdown"); merr != nil {
					log.Printf("[shutdown] MarkUnfinished: %v", merr)
				}
			}
		}
	} else {
	signalLoop:
		for {
			select {
			case err := <-errCh:
				if err != nil && !errors.Is(err, http.ErrServerClosed) {
					log.Printf("[serve] %v", err)
				}
				break signalLoop
			case sig := <-sigCh:
				// SIGUSR2 = 写者交接：停后台任务 + 释放 lease，但保持 HTTP 服务以
				// 排空在途请求（新写请求立刻返回 E_READ_ONLY；网关随后把新流量切走）。
				if sig == syscall.SIGUSR2 {
					log.Printf("[writer] received SIGUSR2: quiescing writer (background stop + lease release)")
					qctx, qcancel := context.WithTimeout(context.Background(), 10*time.Second)
					if qerr := supervisor.Quiesce(qctx); qerr != nil {
						log.Printf("[writer] quiesce error: %v", qerr)
					}
					qcancel()
					continue
				}
				log.Printf("[shutdown] received signal %s, graceful draining (timeout=%s)", sig, *shutdownTimeout)
				if *dataDir != "" {
					if merr := kernel.MarkUnfinished(*dataDir, "shutdown"); merr != nil {
						log.Printf("[shutdown] MarkUnfinished: %v", merr)
					}
				}
				break signalLoop
			}
		}
	}

	// 9) graceful shutdown：停止接收新请求，等待在途请求完成
	shCtx, shCancel := context.WithTimeout(context.Background(), *shutdownTimeout)
	defer shCancel()
	_ = server.Shutdown(shCtx)
	if adminServer != nil {
		_ = adminServer.Shutdown(shCtx)
	}

	// 10) 两阶段排水（§7.1 / R29-D）：
	//     ② maint.Stop() —— 不再启新轮（幂等、不阻塞）
	//     ③ cancel(bgCtx) + drainer.Run —— 等整合/生命周期/落库 goroutine 返回
	//        ├─ 正常 → 清标记 → backend.Close()
	//        └─ 超时 → 保留标记 + drain_timeouts_total + os.Exit(1)（B4，由 supervisor 拉起）
	//     **禁止**超时后先 Close() 仍让 goroutine 跑（Go 杀不掉 goroutine → use-after-close）。
	if supervisor != nil {
		if qerr := supervisor.Shutdown(shCtx); qerr != nil {
			log.Printf("[shutdown] writer quiesce: %v", qerr)
		}
	} else {
		if maint != nil {
			maint.Stop()
		}
		log.Printf("[shutdown] cancel background workers (consolidate/access-flush)")
		bgCancel()
	}
	if !drainer.Run(shCtx) {
		log.Printf("[shutdown] drain timeout, forcing exit (B4); unfinished marker KEPT")
		os.Exit(1)
	}
	if *dataDir != "" {
		if cerr := kernel.ClearUnfinished(*dataDir); cerr != nil {
			log.Printf("[shutdown] ClearUnfinished: %v", cerr)
		}
	}

	// 11) 关闭后端连接池
	log.Printf("[shutdown] closing backend %s", backend.Name())
	_ = backend.Close()
	log.Printf("[shutdown] done")
}

// metricsHandler 返回 /metrics 处理器。
// 默认输出 Prometheus 文本（R9 指标 + 既有 lims_* 指标）；
// ?format=json 保留 R8 骨架的 JSON 输出格式（逐位兼容旧消费者）。
func metricsHandler(metrics *kernel.ServerMetrics) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") == "json" {
			snap := kernel.GetMetricsCollector().Snapshot()
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			writeJSON(w, http.StatusOK, map[string]any{
				"lims_recall_latency_ms":   snap.RecallLatencyMS,
				"lims_hit_rate":            snap.HitRate,
				"lims_pollution_rate":      snap.PollutionRate,
				"lims_layer_counts":        snap.LayerCounts,
				"lims_total_memories":      snap.TotalMemories,
				"lims_total_queries":       snap.TotalQueries,
				"lims_signal_latencies_ms": snap.SignalLatencies,
				"lims_feedback_stats":      snap.FeedbackStats,
				"lims_lifecycle_stats":     snap.LifecycleStats,
			})
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(metrics.PrometheusText()))
		_, _ = w.Write([]byte(kernel.GetMetricsCollector().PrometheusText()))
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// accessTrackerCapacity 访问追踪器的待落库条目上限（LIMS_ACCESS_CAPACITY）。
// <=0 表示不限（由 Flush 频率兜底）；非法值回退到 10000，避免静默无界增长。
func accessTrackerCapacity() int {
	v := os.Getenv("LIMS_ACCESS_CAPACITY")
	if v == "" {
		return 10000
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n < 0 {
		log.Printf("[boot] invalid LIMS_ACCESS_CAPACITY=%q, using 10000", v)
		return 10000
	}
	return n
}
