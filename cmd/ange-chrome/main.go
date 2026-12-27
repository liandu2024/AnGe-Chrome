package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/cdp"
	"ange-chrome/internal/config"
	"ange-chrome/internal/dockerctl"
	"ange-chrome/internal/driver"
	"ange-chrome/internal/fonts"
	"ange-chrome/internal/initscripts"
	"ange-chrome/internal/lifecycle"
	"ange-chrome/internal/proxy"
	"ange-chrome/internal/server"
	"ange-chrome/internal/store"
	"ange-chrome/internal/updater"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "hash-password":
			runHashPassword(os.Args[2:])
			return
		case "version", "--version", "-v":
			fmt.Println("ange-chrome " + server.Version)
			return
		}
	}

	logger := log.New(os.Stdout, "[ange-chrome] ", log.LstdFlags)

	cfg, err := config.LoadFromEnv()
	if err != nil {
		logger.Fatalf("configuration error: %v", err)
	}

	st, err := store.NewFromConfig(cfg)
	if err != nil {
		logger.Fatalf("persistent store init failed: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			logger.Printf("store final flush warning: %v", closeErr)
		}
	}()

	if !cfg.Stateless && strings.TrimSpace(cfg.DataDir) != "" {
		initDir := filepath.Join(cfg.DataDir, "init")
		if initHash, changed, syncErr := initscripts.SyncToDir(initDir); syncErr != nil {
			logger.Printf("embedded init scripts sync warning (%s): %v", initDir, syncErr)
		} else if changed {
			logger.Printf("synced embedded init scripts to %s (hash=%s)", initDir, initHash)
		}
	}

	if !cfg.Stateless {
		if effectiveFontsDir := resolveEffectiveFontsDir(cfg); effectiveFontsDir != "" {
			if syncRes, syncErr := fonts.SyncBundledBuiltinFonts(cfg.BundledFontsDir, effectiveFontsDir); syncErr != nil {
				logger.Printf("bundled builtin fonts sync warning (%s -> %s, fix host permissions with: chown -R 65534:65534 <host-fonts-dir>): %v",
					cfg.BundledFontsDir, effectiveFontsDir, syncErr)
			} else if syncRes.Copied > 0 || syncRes.Pruned > 0 {
				logger.Printf("synced bundled builtin fonts to %s (copied=%d, skipped=%d, pruned=%d)",
					filepath.Join(effectiveFontsDir, fonts.BuiltinSubdir), syncRes.Copied, syncRes.Skipped, syncRes.Pruned)
			}
		}
	}

	dockerCli, err := dockerctl.NewClient(cfg.DockerAddr, cfg.DockerAPIVersion)
	if err != nil {
		logger.Fatalf("docker client init failed: %v", err)
	}
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = dockerCli.Ping(pingCtx)
	pingCancel()

	var (
		deps    = server.Dependencies{Config: cfg, Store: st}
		closeFn func()
	)

	if cfg.PoolEnabled {
		pool, err := lifecycle.NewPoolManager(lifecycle.PoolOptions{
			Config: cfg,
			Docker: dockerCli,
			Store:  st,
		})
		if err != nil {
			logger.Fatalf("pool manager init failed: %v", err)
		}
		defer pool.Close()

		syncCtx, syncCancel := context.WithTimeout(context.Background(), 8*time.Second)
		if err := pool.Reconcile(syncCtx); err != nil {
			logger.Printf("initial pool reconcile warning (will retry on demand): %v", err)
		} else {
			sum, _ := pool.Snapshots()
			logger.Printf("reconciled dynamic container pool (network=%s, active=%d/%d, workspaces=%d, defaultUiMode=%s)",
				cfg.PoolNetwork, sum.ActiveBrowsers, sum.MaxActiveBrowsers, sum.TotalWorkspaces, sum.DefaultUIMode)
		}
		syncCancel()

		deps.Pool = pool
		closeFn = pool.Close
	} else {
		drv, err := driver.New(cfg)
		if err != nil {
			logger.Fatalf("browser driver init failed: %v", err)
		}

		rtSettings := st.GetSettings()
		cdpCli := cdp.NewClient(cfg.CDPAddr, rtSettings.AllowPrivateURLs)
		mgr := lifecycle.NewManager(dockerCli, drv, cdpCli, lifecycle.Options{
			TargetContainer:  cfg.TargetContainer,
			IdleTimeout:      time.Duration(rtSettings.IdleTimeoutMin) * time.Minute,
			DisableAutoSleep: rtSettings.IdleTimeoutMin == 0,
			DisconnectGrace:  time.Duration(rtSettings.DisconnectGraceSec) * time.Second,
			StopTimeout:      cfg.StopTimeout,
			WakingTimeout:    cfg.WakingTimeout,
			KeepAliveMaxMin:  rtSettings.KeepAliveMaxMin,
		})
		defer mgr.Close()

		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := mgr.SyncState(syncCtx); err != nil {
			logger.Printf("initial container state sync warning (will retry on demand): %v", err)
		} else {
			logger.Printf("synchronized legacy target container %q -> state=%s", cfg.TargetContainer, mgr.State())
		}
		syncCancel()

		px, err := proxy.New(drv, proxy.Hooks{
			OnWSOpen:  mgr.OnWSOpen,
			OnWSClose: mgr.OnWSClose,
			OnHTTP:    mgr.TouchHTTP,
		})
		if err != nil {
			logger.Fatalf("reverse proxy init failed: %v", err)
		}

		deps.Driver = drv
		deps.Lifecycle = mgr
		deps.Proxy = px
		deps.CDP = cdpCli
		closeFn = func() {
			px.CloseAllWS()
		}
	}

	var poolCoord updater.PoolCoordinator
	if deps.Pool != nil {
		poolCoord = deps.Pool
	}
	updMgr := updater.NewManager(updater.Options{
		Config:             cfg,
		Store:              st,
		Docker:             dockerCli,
		Pool:               poolCoord,
		GatewayVersion:     server.Version,
		EnableStartupProbe: true,
	})
	defer updMgr.Close()
	deps.Updater = updMgr

	handler, err := server.New(deps)
	if err != nil {
		logger.Fatalf("server init failed: %v", err)
	}
	defer handler.Close()

	httpSrv := server.NewHTTPServer(cfg, handler)

	var httpsSrv *http.Server
	var tlsMode string
	if cfg.TLSListen != "" {
		httpsSrv, tlsMode, err = server.NewHTTPSServer(cfg, handler)
		if err != nil {
			logger.Fatalf("https server init failed: %v", err)
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	errCh := make(chan error, 2)
	go func() {
		logger.Printf("listening on %s (driver=%s, pool=%v, admin=/admin, stateless=%v)",
			cfg.Listen, cfg.Driver, cfg.PoolEnabled, cfg.Stateless)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	if httpsSrv != nil {
		go func() {
			logger.Printf("listening HTTPS on %s (%s, HTTP/1.1 for WebSocket, admin=/admin)", cfg.TLSListen, tlsMode)
			if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	select {
	case sig := <-sigCh:
		logger.Printf("received signal %s, shutting down gateway gracefully...", sig)
	case srvErr := <-errCh:
		logger.Fatalf("http server failed: %v", srvErr)
	}

	if closeFn != nil {
		closeFn()
	}
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutCancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		logger.Printf("http server shutdown warning: %v", err)
	}
	if httpsSrv != nil {
		if err := httpsSrv.Shutdown(shutCtx); err != nil {
			logger.Printf("https server shutdown warning: %v", err)
		}
	}
}

func runHashPassword(args []string) {
	var pw string
	if len(args) > 0 && args[0] != "-" {
		pw = args[0]
	} else {
		scanner := bufio.NewScanner(os.Stdin)
		if scanner.Scan() {
			pw = strings.TrimRight(scanner.Text(), "\r\n")
		}
	}
	if pw == "" {
		fmt.Fprintln(os.Stderr, "Usage: ange-chrome hash-password <password>  (or pipe password via stdin with '-')")
		os.Exit(1)
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hash-password error: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(hash)
}

func resolveEffectiveFontsDir(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	raw := strings.TrimSpace(cfg.FontsDir)
	if raw != "" && raw != config.DefaultFontsDir {
		return raw
	}
	if raw == config.DefaultFontsDir {
		if fi, err := os.Stat(raw); err == nil && fi.IsDir() {
			return raw
		}
	}
	if dataDir := strings.TrimSpace(cfg.DataDir); dataDir != "" {
		return filepath.Join(dataDir, "fonts")
	}
	return raw
}
