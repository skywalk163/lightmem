// Command lightmem-gateway is the optional local blue/green entry point for
// lightmem (second layer, card B1).
//
// It is NOT deployed or enabled by default: the existing direct single-process
// deployment is unchanged unless an operator explicitly starts this binary.
// B1 provides an explicit "untaken-over" gateway, a minimal transparent proxy
// implementation, and a protected local control plane with precheck/dry-run/
// rollback state skeleton. It does not switch live traffic (B3 does).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/config"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/control"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/proxy"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/switchover"
)

const helpText = `lightmem-gateway — optional local blue/green entry for lightmem (B3)

USAGE
  lightmem-gateway serve --listen <host:port> --control-listen <loopback:port>
                         --state-dir <dir> --token-file <0600-file>
                         --blue <loopback-host:port> --green <loopback-host:port>
                         [--probe-token-file <0600-file>] [--expected-version <v>]
                         [--sentinel-tenant <tenant>] [--sentinel-query <text>]
                         [--sentinel-viewer <user>] [--require-old-memory]
                         [--blue-pid-file <file>] [--green-pid-file <file>]
                         [--drain-timeout 30s] [--handoff-timeout 15s]
                         [--stop-timeout 10s] [--write-hold-timeout 30s]
                         [--write-max-queued 1024]
  lightmem-gateway --help

BEHAVIOUR (B3)
  - Starts in explicit "untakeover" mode: the stable entry answers 503
    gateway_not_taken_over and never contacts an upstream until an explicit
    maintenance-window POST /control/v1/takeover.
  - Control plane binds loopback only; every call requires the control token,
    an explicit operation id and the current state generation.
  - GET  /control/v1/status
  - POST /control/v1/precheck            record candidate health evidence
  - POST /control/v1/switch/dry-run      read-only eligibility check
  - POST /control/v1/takeover            one-time maintenance-window takeover
  - POST /control/v1/switch              validate candidate (version/livez/readyz/
                                         auth/routes/read-only sentinel/old memory/
                                         same data identity/writer ownership), pause
                                         new writes at the gateway and wait for
                                         in-flight writes on the old slot to finish,
                                         hand ownership over (SIGUSR2 old when pid
                                         files are configured), switch traffic, release
                                         held writes to the new writer, drain old
                                         in-flight requests with a bounded timeout,
                                         then stop old only after drain completes.
                                         Held writes are bounded (queue + hold
                                         timeout); overflow/timeout fail explicitly
                                         and are never replayed or sent twice.
  - POST /control/v1/rollback            validate the rollback target, pause writes,
                                         quiesce the current writer, wait for the
                                         target to be promoted writable, switch
                                         traffic, release held writes, then drain and
                                         stop the previous slot with bounded timeout.
  - Default direct deployment is untouched; this binary is never auto-started.
  - Routine hot path covers kernel binary/application config only; gateway/MCP
    binary upgrades are not covered by the zero-downtime promise.
`

type serveConfig struct {
	listen        string
	controlListen string
	stateDir      string
	tokenFile     string
	blue          string
	green         string

	probeTokenFile   string
	sentinelTenant   string
	sentinelQuery    string
	sentinelViewer   string
	expectedVersion  string
	requireOldMem    bool
	bluePIDFile      string
	greenPIDFile     string
	drainTimeout     time.Duration
	handoffTimeout   time.Duration
	stopTimeout      time.Duration
	writeHoldTimeout time.Duration
	writeMaxQueued   int
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, helpText)
		return 2
	}
	switch args[0] {
	case "--help", "-h", "help":
		fmt.Fprint(os.Stdout, helpText)
		return 0
	case "serve":
	default:
		fmt.Fprintf(os.Stderr, "lightmem-gateway: unknown command %q\n", args[0])
		return 2
	}

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var sc serveConfig
	fs.StringVar(&sc.listen, "listen", "", "stable frontend listen address (required; not started until explicitly invoked)")
	fs.StringVar(&sc.controlListen, "control-listen", "", "control-plane listen address (loopback only, required)")
	fs.StringVar(&sc.stateDir, "state-dir", "", "state directory (0700, required)")
	fs.StringVar(&sc.tokenFile, "token-file", "", "control token file (0600, required)")
	fs.StringVar(&sc.blue, "blue", "", "blue upstream loopback host:port (required)")
	fs.StringVar(&sc.green, "green", "", "green upstream loopback host:port (required)")
	fs.StringVar(&sc.probeTokenFile, "probe-token-file", "", "agent token file used for read-only auth/key-route/sentinel probes (0600)")
	fs.StringVar(&sc.sentinelTenant, "sentinel-tenant", "", "tenant id used for the read-only search sentinel")
	fs.StringVar(&sc.sentinelQuery, "sentinel-query", "", "query text used for the read-only search sentinel; must match an existing old memory for old-memory evidence")
	fs.StringVar(&sc.sentinelViewer, "sentinel-viewer", "", "optional viewer id used for the read-only search sentinel")
	fs.StringVar(&sc.expectedVersion, "expected-version", "", "default expected candidate build version")
	fs.BoolVar(&sc.requireOldMem, "require-old-memory", false, "require the old-memory sentinel query to return at least one row before switching")
	fs.StringVar(&sc.bluePIDFile, "blue-pid-file", "", "optional pid file for blue kernel (enables SIGUSR2 handoff and post-drain SIGTERM)")
	fs.StringVar(&sc.greenPIDFile, "green-pid-file", "", "optional pid file for green kernel (enables SIGUSR2 handoff and post-drain SIGTERM)")
	fs.DurationVar(&sc.drainTimeout, "drain-timeout", 30*time.Second, "bounded timeout for draining in-flight requests on the retiring slot")
	fs.DurationVar(&sc.handoffTimeout, "handoff-timeout", 15*time.Second, "bounded timeout waiting for writer ownership handoff validation")
	fs.DurationVar(&sc.stopTimeout, "stop-timeout", 10*time.Second, "bounded timeout waiting for the old process to exit after SIGTERM")
	fs.DurationVar(&sc.writeHoldTimeout, "write-hold-timeout", proxy.DefaultWriteHoldTimeout, "bounded time a write request may be held at the gateway during a writer handoff before failing explicitly")
	fs.IntVar(&sc.writeMaxQueued, "write-max-queued", proxy.DefaultMaxHeldWrites, "maximum number of write requests held at the gateway during a writer handoff before failing explicitly")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "lightmem-gateway: unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if err := serve(sc); err != nil {
		fmt.Fprintf(os.Stderr, "lightmem-gateway: %v\n", err)
		return 1
	}
	return 0
}

func serve(sc serveConfig) error {
	token, err := config.LoadTokenFile(sc.tokenFile)
	if err != nil {
		return err
	}
	cfg, err := config.Config{
		StateDir:      sc.stateDir,
		Listen:        sc.listen,
		ControlListen: sc.controlListen,
		ControlToken:  token,
		Blue:          config.Upstream{Addr: sc.blue},
		Green:         config.Upstream{Addr: sc.green},
	}.Validate()
	if err != nil {
		return err
	}
	store, err := state.NewStore(cfg.StateDir)
	if err != nil {
		return err
	}
	st, err := store.EnsureInitial(cfg.Blue.Addr, cfg.Green.Addr)
	if err != nil {
		return err
	}
	probeToken := ""
	if sc.probeTokenFile != "" {
		probeToken, err = config.LoadTokenFile(sc.probeTokenFile)
		if err != nil {
			return fmt.Errorf("probe token file: %w", err)
		}
	}

	router, err := proxy.NewRouter(proxy.Options{
		Blue:             cfg.Blue.Addr,
		Green:            cfg.Green.Addr,
		WriteHoldTimeout: sc.writeHoldTimeout,
		MaxHeldWrites:    sc.writeMaxQueued,
		Logf:             log.Printf,
	})
	if err != nil {
		return err
	}
	if st.TakenOver {
		if err := router.SetActive(true, st.ActiveSlot); err != nil {
			return fmt.Errorf("restore taken_over active slot: %w", err)
		}
		log.Printf("[gateway] restored taken_over state: active_slot=%s generation=%d phase=%s", st.ActiveSlot, st.Generation, st.Phase)
	} else {
		if err := router.SetActive(false, ""); err != nil {
			return err
		}
	}
	pidFiles := map[state.Slot]string{
		state.SlotBlue:  sc.bluePIDFile,
		state.SlotGreen: sc.greenPIDFile,
	}
	var quiesceFn func(context.Context, state.Slot) error
	var stopOldFn func(context.Context, state.Slot) error
	if sc.bluePIDFile != "" || sc.greenPIDFile != "" {
		quiesceFn = func(_ context.Context, slot state.Slot) error {
			return switchover.QuiescePIDFile(pidFiles[slot])
		}
		stopOldFn = func(ctx context.Context, slot state.Slot) error {
			timeout := sc.stopTimeout
			if timeout <= 0 {
				timeout = 10 * time.Second
			}
			return switchover.StopPIDFile(ctx, pidFiles[slot], timeout)
		}
	}
	ctrl := &control.Server{
		Store:  store,
		Router: router,
		Token:  cfg.ControlToken,
		Slots: map[state.Slot]string{
			state.SlotBlue:  cfg.Blue.Addr,
			state.SlotGreen: cfg.Green.Addr,
		},
		Validator: &switchover.Validator{
			Token:            probeToken,
			Tenant:           sc.sentinelTenant,
			Query:            sc.sentinelQuery,
			Viewer:           sc.sentinelViewer,
			Timeout:          2 * time.Second,
			RequireOldMemory: sc.requireOldMem,
		},
		ExpectedVersion: sc.expectedVersion,
		DrainTimeout:    sc.drainTimeout,
		HandoffTimeout:  sc.handoffTimeout,
		StopTimeout:     sc.stopTimeout,
		Quiesce:         quiesceFn,
		StopOld:         stopOldFn,
	}

	frontLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	ctrlLn, err := net.Listen("tcp", cfg.ControlListen)
	if err != nil {
		_ = frontLn.Close()
		return fmt.Errorf("control listen %s: %w", cfg.ControlListen, err)
	}
	// The control listener is already validated loopback; double-check the
	// bound address is loopback as defense in depth.
	if addr, ok := ctrlLn.Addr().(*net.TCPAddr); !ok || addr.IP == nil || !addr.IP.IsLoopback() {
		_ = frontLn.Close()
		_ = ctrlLn.Close()
		return errors.New("control listener is not bound to loopback")
	}

	frontSrv := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	ctrlSrv := &http.Server{
		Handler:           ctrl.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	errCh := make(chan error, 2)
	go func() {
		log.Printf("[gateway] frontend listening on %s (taken_over=%v active=%s)", frontLn.Addr(), st.TakenOver, st.ActiveSlot)
		if err := frontSrv.Serve(frontLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	go func() {
		log.Printf("[gateway] control plane listening on %s (loopback only)", ctrlLn.Addr())
		if err := ctrlSrv.Serve(ctrlLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err := <-errCh:
		return err
	case sig := <-sigCh:
		log.Printf("[gateway] received %s, draining", sig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = ctrlSrv.Shutdown(ctx)
	_ = frontSrv.Shutdown(ctx)
	active, taken := router.Active()
	if taken {
		if err := router.DrainSlot(ctx, active, 8*time.Second); err != nil {
			log.Printf("[gateway] drain warning: %v", err)
		}
	}
	router.CloseIdle()
	log.Printf("[gateway] stopped")
	return nil
}
