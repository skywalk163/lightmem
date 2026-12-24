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
)

const helpText = `lightmem-gateway — optional local blue/green entry for lightmem (B1 skeleton)

USAGE
  lightmem-gateway serve --listen <host:port> --control-listen <loopback:port>
                         --state-dir <dir> --token-file <0600-file>
                         --blue <loopback-host:port> --green <loopback-host:port>
  lightmem-gateway --help

BEHAVIOUR (B1)
  - Starts in explicit "untakeover" mode: the stable entry answers 503
    gateway_not_taken_over and never contacts an upstream.
  - Control plane binds loopback only, requires the control token, an explicit
    operation id and the current state generation.
  - Supported control calls: GET /control/v1/status, POST /control/v1/precheck,
    POST /control/v1/switch/dry-run, POST /control/v1/rollback.
  - Traffic switching and first takeover are NOT implemented in B1
    (/control/v1/switch, /control/v1/takeover answer 501).
  - Default direct deployment is untouched; this binary is never auto-started.
`

type serveConfig struct {
	listen        string
	controlListen string
	stateDir      string
	tokenFile     string
	blue          string
	green         string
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
	if st.TakenOver {
		// B1 only implements explicit untakeover mode. Refuse rather than
		// silently proxying or pretending a switch happened.
		return errors.New("state is marked taken_over but B1 only supports explicit untakeover mode")
	}

	router, err := proxy.NewRouter(proxy.Options{
		Blue:  cfg.Blue.Addr,
		Green: cfg.Green.Addr,
		Logf:  log.Printf,
	})
	if err != nil {
		return err
	}
	if err := router.SetActive(false, ""); err != nil {
		return err
	}
	ctrl := &control.Server{
		Store:  store,
		Router: router,
		Token:  cfg.ControlToken,
		Slots: map[state.Slot]string{
			state.SlotBlue:  cfg.Blue.Addr,
			state.SlotGreen: cfg.Green.Addr,
		},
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
		log.Printf("[gateway] untakeover frontend listening on %s (direct deployment unchanged)", frontLn.Addr())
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
