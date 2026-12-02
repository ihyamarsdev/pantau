package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof" // #nosec G108 -- opt-in via -pprof, bound to 127.0.0.1, see the pprof server block below
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"log/slog"
	"pantau/internal/ansible"
	"pantau/internal/gwupdate"
	"pantau/internal/inspector"
	"pantau/internal/instance"
	"pantau/internal/logger"
	"pantau/internal/notify"
	"pantau/internal/snapshot"
	"pantau/internal/sshrunner"
	"pantau/internal/store"
	"pantau/internal/updater"
	"pantau/internal/vpnnet"
	"pantau/internal/web"
)

//go:generate go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64,arm64

//go:embed README.md README.id.md docs/user-guide.md docs/user-guide.id.md CHANGELOG.md
var embeddedDocs embed.FS

var Version = "dev"

func resolveVersion() string {
	if Version != "" && Version != "dev" {
		return Version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		var rev, mod string
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				if s.Value == "true" {
					mod = "-dirty"
				}
			}
		}
		if rev != "" {
			if len(rev) > 7 {
				rev = rev[:7]
			}
			return rev + mod
		}
	}
	return "dev"
}

func printBanner(version string) {
	fi, err := os.Stdout.Stat()
	isTTY := err == nil && (fi.Mode()&os.ModeCharDevice) != 0
	if os.Getenv("NO_COLOR") != "" {
		isTTY = false
	}

	cyan := ""
	dim := ""
	reset := ""
	if isTTY {
		cyan = "\033[36m"
		dim = "\033[2m"
		reset = "\033[0m"
	}

	fmt.Printf(`%s  ____              _             
 |  _ \ __ _ _ __ | |_ __ _ _   _ 
 | |_) / _`+"`"+` | '_ \| __/ _`+"`"+` | | | |
 |  __/ (_| | | | | || (_| | |_| |
 |_|   \__,_|_| |_|\__\__,_|\__,_|%s
 %sSingle binary. Zero remote daemons. Embedded SQLite. Native SSH.%s

 • %sVersion%s : %s
 • %sAuthor%s  : Herliansyah
 • %sGitHub%s  : https://github.com/herliansyah/pantau

`, cyan, reset, dim, reset, dim, reset, version, dim, reset, dim, reset)
}

func resolveConfig(flagPort int, flagDB string) (port int, dbPath string, portExplicit bool) {
	port = flagPort
	if envPort := os.Getenv("PANTAU_PORT"); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil {
			port = p
			portExplicit = true
		}
	} else if envPort := os.Getenv("PORT"); envPort != "" {
		if p, err := strconv.Atoi(envPort); err == nil {
			port = p
			portExplicit = true
		}
	}

	dbPath = flagDB
	if envDB := os.Getenv("PANTAU_DB"); envDB != "" {
		dbPath = envDB
	} else if envDB := os.Getenv("DB_PATH"); envDB != "" {
		dbPath = envDB
	}
	return port, dbPath, portExplicit
}

func resolveLogLevel(flagLevel string, quiet bool) slog.Level {
	if quiet {
		return slog.LevelError
	}
	if flagLevel != "" {
		return logger.ParseLevel(flagLevel)
	}
	if envLevel := os.Getenv("PANTAU_LOG_LEVEL"); envLevel != "" {
		return logger.ParseLevel(envLevel)
	}
	return slog.LevelError
}

// resolveListen validates the HTTP bind address and returns the configured
// value (for display) plus the address to bind (for the listener).
// "localhost" binds IPv4 loopback explicitly so both http://127.0.0.1 and
// http://localhost reach the server.
// The -listen flag wins over the PANTAU_LISTEN env var.
func resolveListen(flagListen string, flagSet bool) (cfg string, bind string, err error) {
	cfg = strings.TrimSpace(flagListen)
	if !flagSet {
		if env := strings.TrimSpace(os.Getenv("PANTAU_LISTEN")); env != "" {
			cfg = env
		}
	}
	if cfg == "" {
		cfg = "127.0.0.1"
	}
	if cfg == "localhost" {
		return cfg, "127.0.0.1", nil
	}
	if net.ParseIP(cfg) == nil {
		return "", "", fmt.Errorf("invalid listen address %q: expected an IP address (e.g. 127.0.0.1, 0.0.0.0) or localhost", cfg)
	}
	return cfg, cfg, nil
}

// resolveForwardPorts parses the -forward-ports range (min-max). An empty
// value or "0" disables port forwarding.
func resolveForwardPorts(spec string) (min, max int, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "0" {
		return 0, 0, nil
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid -forward-ports %q: expected a range like 15000-15019", spec)
	}
	min, err = strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid -forward-ports %q: %w", spec, err)
	}
	max, err = strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("invalid -forward-ports %q: %w", spec, err)
	}
	if min < 1 || max > 65535 || max < min {
		return 0, 0, fmt.Errorf("invalid -forward-ports %q: ports must be 1-65535 and max must not be below min", spec)
	}
	return min, max, nil
}

// isLoopbackAddr reports whether the configured bind address stays on the local machine.
func isLoopbackAddr(cfg string) bool {
	if cfg == "localhost" {
		return true
	}
	ip := net.ParseIP(cfg)
	return ip != nil && ip.IsLoopback()
}

// tryListen checks if port p is free on both IPv4 loopback and the target bind address.
// ponytail: on Windows Winsock, net.Listen("tcp", ":p") binds dual-stack IPv6 without error even if an IPv4 service (e.g. SQLFox) occupies 127.0.0.1:p.
// Probing 127.0.0.1 via Dial and verifying IPv4 binding ensures busy ports are correctly detected across OSes.
func tryListen(host string, p int) net.Listener {
	portStr := strconv.Itoa(p)
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", portStr), 50*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return nil
	}

	l4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", portStr))
	if err != nil {
		return nil
	}
	_ = l4.Close()

	l, err := net.Listen("tcp", net.JoinHostPort(host, portStr))
	if err != nil {
		return nil
	}
	return l
}

func listenPort(host string, port int, portExplicit bool) (net.Listener, int, error) {
	if portExplicit {
		l := tryListen(host, port)
		if l == nil {
			return nil, port, fmt.Errorf("port %d is already in use", port)
		}
		return l, port, nil
	}

	for p := port; p <= port+19; p++ {
		if l := tryListen(host, p); l != nil {
			if p != port {
				fmt.Printf("⚠️ Port %d was in use, auto-scanned and bound to port %d\n", port, p)
			}
			return l, p, nil
		}
	}
	return nil, port, fmt.Errorf("ports %d-%d are all in use", port, port+19)
}

func main() {
	updater.CleanOldArtifacts()

	versionFlag := flag.Bool("version", false, "Print version and exit")
	flag.BoolVar(versionFlag, "v", false, "Print version and exit (shorthand)")
	checkUpdateFlag := flag.Bool("check-update", false, "Check for newer Pantau release and exit")
	updateFlag := flag.Bool("update", false, "Self-update Pantau to latest release and exit")
	disableUpdateCheckFlag := flag.Bool("disable-update-check", false, "Disable background update checks (recommended for airgapped environments)")
	portFlag := flag.Int("port", 8080, "HTTP server port")
	listenFlag := flag.String("listen", "127.0.0.1", "HTTP server bind address (IP address or localhost) [env: PANTAU_LISTEN]")
	tunnelPortFlag := flag.Int("tunnel-port", 0, "Remote Web Port Tunnel port, a separate origin from the UI (default: first free port after -port)")
	forwardPortsFlag := flag.String("forward-ports", "15000-15019", "Local port range for SSH port forwarding to this computer (e.g. 15000-15019); empty or 0 disables [env: PANTAU_FORWARD_PORTS]")
	mcpFlag := flag.Bool("mcp", false, "Serve the read-only MCP server at /mcp for loopback clients with the MCP token (off by default)")

	dbFlag := flag.String("db", "pantau.db", "SQLite database file path")
	openBrowserFlag := flag.Bool("open", runtime.GOOS == "windows", "Open default browser on start")
	disable2FAFlag := flag.Bool("disable-2fa", false, "Emergency bypass flag to disable 2FA")
	logLevelFlag := flag.String("log-level", "", "Console log level (debug, info, warn, error, off; default: error) [env: PANTAU_LOG_LEVEL]")
	quietFlag := flag.Bool("quiet", false, "Suppress non-error console logs (shorthand for -log-level=error)")
	pprofFlag := flag.Bool("pprof", false, "Enable the pprof debug server on 127.0.0.1 (opt-in; for local profiling only)")
	pprofPortFlag := flag.Int("pprof-port", 6060, "pprof debug server port (used only with -pprof) [env: PANTAU_PPROF_PORT]")
	flag.Parse()
	listenFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			listenFlagSet = true
		}
	})
	forwardPortsSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "forward-ports" {
			forwardPortsSet = true
		}
	})
	if !forwardPortsSet {
		if env := strings.TrimSpace(os.Getenv("PANTAU_FORWARD_PORTS")); env != "" {
			*forwardPortsFlag = env
		}
	}

	ver := resolveVersion()
	if *versionFlag {
		printBanner(ver)
		os.Exit(0)
	}

	if *checkUpdateFlag {
		printBanner(ver)
		mgr := updater.NewManager(ver, false)
		fmt.Printf("🔍 Checking for updates (current version: %s)...\n", ver)
		res, err := mgr.Check(context.Background(), true)
		if err != nil || (res != nil && res.Error != "") {
			errMsg := ""
			if res != nil && res.Error != "" {
				errMsg = res.Error
			} else if err != nil {
				errMsg = err.Error()
			}
			fmt.Printf("⚠️ Update check warning: %s\n", errMsg)
			os.Exit(0)
		}
		if res.Available {
			fmt.Printf("✨ New version available: %s\n", res.LatestVersion)
			fmt.Printf("🔗 Release URL: %s\n", res.ReleaseURL)
			if strings.TrimSpace(res.ReleaseNotes) != "" {
				fmt.Printf("\n📋 Release Notes:\n%s\n\n", strings.TrimSpace(res.ReleaseNotes))
			}
			fmt.Println("👉 Run 'pantau -update' to install the new version.")
		} else {
			fmt.Printf("✅ Pantau is up to date (%s).\n", ver)
		}
		os.Exit(0)
	}

	if *updateFlag {
		printBanner(ver)
		mgr := updater.NewManager(ver, false)
		fmt.Printf("🚀 Updating Pantau from %s to latest release...\n", ver)
		if err := mgr.ApplyUpdate(context.Background()); err != nil {
			fmt.Printf("❌ Update failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("✅ Update completed successfully! Please restart Pantau.")
		os.Exit(0)
	}

	printBanner(ver)
	portExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portExplicit = true
		}
	})

	listenCfg, listenBind, err := resolveListen(*listenFlag, listenFlagSet)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}
	fwdMin, fwdMax, fwdErr := resolveForwardPorts(*forwardPortsFlag)
	if fwdErr != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", fwdErr)
		os.Exit(1)
	}

	port, dbPath, envPortExplicit := resolveConfig(*portFlag, *dbFlag)
	if envPortExplicit {
		portExplicit = true
	}

	// ponytail: AcquireWithTimeout allows graceful handover when Pantau restarts itself.
	guard, runningMeta, err := instance.AcquireWithTimeout(dbPath, port, 3*time.Second)
	if err == instance.ErrAlreadyRunning {
		activePort := port
		activePID := 0
		if runningMeta != nil {
			if runningMeta.Port > 0 {
				activePort = runningMeta.Port
			}
			activePID = runningMeta.PID
		}
		if activePID > 0 {
			fmt.Printf("ℹ️ Pantau is already running on http://localhost:%d (PID %d)\n", activePort, activePID)
		} else {
			fmt.Printf("ℹ️ Pantau is already running on http://localhost:%d\n", activePort)
		}
		if *openBrowserFlag {
			openBrowser(fmt.Sprintf("http://localhost:%d", activePort))
		}
		os.Exit(0)
	}
	if err != nil {
		fmt.Printf("⚠️ Warning: could not acquire instance lock: %v\n", err)
	} else {
		defer guard.Close()
	}

	logLevel := resolveLogLevel(*logLevelFlag, *quietFlag)
	logger.SetupGlobalLogger(nil, logLevel)
	logger.Info("system", "", fmt.Sprintf("Starting Pantau %s", ver), "db_path", dbPath)

	db, err := store.Open(dbPath)
	if err != nil {
		logger.Error("system", "", "Failed to open database: "+err.Error())
		fmt.Fprintf(os.Stderr, "❌ Failed to open database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	if *disable2FAFlag {
		_ = db.SetSetting("totp_enabled", "false")
		_ = db.DeleteSetting("totp_secret")
		_ = db.DeleteSetting("totp_recovery_codes")
		_ = db.DeleteSetting("last_totp_step")
		fmt.Println("[SECURITY] 2FA has been disabled via -disable-2fa CLI bypass flag.")
		logger.Warn("auth", "", "2FA has been disabled via -disable-2fa CLI bypass flag")
	}

	runnerFactory := sshrunner.DefaultFactory()
	dispatcher := notify.New(db)
	ins := inspector.New(db, runnerFactory, dispatcher)
	// Teleport kubeconfigs are isolated under <data>/teleport, next to the database.
	teleportDataDir, _ := filepath.Abs(filepath.Dir(dbPath))
	ins.SetTeleportDataDir(teleportDataDir)

	// Start background inspection worker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go startInspectionWorker(ctx, db, ins)
	go startSecurityScanWorker(ctx, db, ins)
	snapshotMgr := snapshot.NewManager(db, nil)
	go snapshotMgr.Start(ctx)

	disableUpdateCheck := *disableUpdateCheckFlag || os.Getenv("PANTAU_DISABLE_UPDATE_CHECK") == "true"
	updaterMgr := updater.NewManager(ver, disableUpdateCheck)
	updaterMgr.StartBackgroundTicker(ctx)

	sshrunner.SetHostKeyStore(db) // trusted SSH host keys survive restarts
	server := web.NewServer(db, ins, dispatcher)
	if *mcpFlag {
		server.SetMCPEnabled(true)
	}
	server.SetVersion(ver)
	server.SetSnapshotManager(snapshotMgr)
	server.SetUpdaterManager(updaterMgr)
	server.StartAITriage(ctx)
	// ADR 0090: warm the offline-safe GeoIP cache in the background; never on the read path.
	server.StartGeoResolver(ctx)
	server.SetAnsibleLibraryDir(filepath.Join(filepath.Dir(dbPath), "ansible-library"))
	if err := server.SetTeleportDataDir(teleportDataDir); err != nil {
		logger.Error("system", "", "Teleport API disabled: "+err.Error())
	}
	// Kube nodes for the Hosts globe; started after the Teleport dir so Teleport clusters resolve on the first poll.
	server.StartKubeNodePoller(ctx)
	ansible.SetGitKnownHostsFile(filepath.Join(filepath.Dir(dbPath), "git_known_hosts"))
	// Pantau installs the CLIs it manages into its own directory, so an update needs neither root
	// nor a package manager and never touches the system copy in /usr/bin.
	gwupdate.SetManagedRoot(filepath.Join(filepath.Dir(dbPath), "cli"))
	server.StartAnsibleScheduler(ctx)
	server.SetNotesDataDir(filepath.Dir(dbPath))
	server.SetReposDir(filepath.Join(filepath.Dir(dbPath), "repos"))
	tfDataDir := filepath.Join(filepath.Dir(dbPath), "terraform")
	server.SetTerraformDataDir(tfDataDir)
	vpnMgr := vpnnet.NewManager(vpnnet.Options{
		Root: filepath.Join(filepath.Dir(dbPath), "vpn"),
		DB:   db,
		Gate: func() bool {
			v, err := db.GetSetting("vpn_enabled")
			return err == nil && v == "1"
		},
	})
	server.SetVPNManager(vpnMgr)
	defer vpnMgr.Shutdown()
	_, _ = db.MarkTFRunsInterrupted()
	// Clean up awaiting_approval runs whose run directory was lost
	if awaitingRuns, err := db.ListTFRuns(0, 200); err == nil {
		for _, r := range awaitingRuns {
			if r.Status == "awaiting_approval" {
				runDir := filepath.Join(tfDataDir, strconv.FormatInt(r.WorkspaceID, 10), "runs", strconv.FormatInt(r.ID, 10))
				if _, err := os.Stat(runDir); os.IsNotExist(err) {
					_ = db.FinishTFRun(r.ID, "interrupted", nil, r.Log)
					_ = db.UnlockTFWorkspace(r.WorkspaceID)
				}
			}
		}
	}
	server.StartTerraformDriftScheduler(ctx)
	server.StartTerraformAuditSink(ctx)
	if fwdMax > 0 {
		server.SetPortForwardRange(listenBind, fwdMin, fwdMax)
	}

	server.SetDocsFS(embeddedDocs)
	server.StartTunnelReaper(ctx, 30*time.Second, 3*time.Minute)
	listener, port, err := listenPort(listenBind, port, portExplicit)
	if err != nil {
		logger.Error("system", "", "Failed to bind port: "+err.Error())
		fmt.Fprintf(os.Stderr, "❌ Failed to bind port: %v\n", err)
		os.Exit(1)
	}

	if guard != nil {
		_ = guard.UpdatePort(port)
	}

	displayHost := listenCfg
	if ip := net.ParseIP(displayHost); ip != nil && ip.IsUnspecified() {
		displayHost = "localhost"
	}
	runURL := "http://" + net.JoinHostPort(displayHost, strconv.Itoa(port))

	// Tunneled remote web apps get their own origin (another port) so their JS cannot call Pantau's API.
	tunnelStart, tunnelExplicit := *tunnelPortFlag, *tunnelPortFlag > 0
	if !tunnelExplicit {
		tunnelStart = port + 1
	}
	tunnelListener, tunnelPort, err := listenPort(listenBind, tunnelStart, tunnelExplicit)
	if err != nil {
		logger.Error("system", "", "Web port tunnel disabled: "+err.Error())
		fmt.Fprintf(os.Stderr, "⚠️ Web port tunnel disabled: %v\n", err)
	} else {
		server.SetTunnelPort(tunnelPort)
	}
	tunnelServer := &http.Server{
		Addr:              net.JoinHostPort(listenBind, strconv.Itoa(tunnelPort)),
		Handler:           web.Guard(server.TunnelHandler()),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	httpServer := &http.Server{
		Addr:    net.JoinHostPort(listenBind, strconv.Itoa(port)),
		Handler: web.Guard(server),
		// ponytail: bound slow-header clients and idle keep-alives; no Read/WriteTimeout because SSE, WebSocket and file streams are long-lived.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	updaterMgr.SetShutdownFunc(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer shutdownCancel()
		_ = httpServer.Shutdown(shutdownCtx)
		_ = tunnelServer.Shutdown(shutdownCtx)
		if guard != nil {
			_ = guard.Close()
		}
		_ = db.Close()
	})

	go func() {
		fmt.Printf("🛡️ Pantau running on %s (Default password: admin)\n", runURL)
		logger.Info("system", "", fmt.Sprintf("🛡️ Pantau running on %s", runURL), "port", port, "listen", listenCfg)
		if !isLoopbackAddr(listenCfg) {
			fmt.Printf("⚠️ Warning: Pantau is bound to %s and is reachable from other machines on the network.\n", listenCfg)
		}
		if tunnelListener != nil {
			fmt.Printf("🌐 Web port tunnels on http://%s\n", net.JoinHostPort(displayHost, strconv.Itoa(tunnelPort)))
			go func() {
				if err := tunnelServer.Serve(tunnelListener); err != nil && err != http.ErrServerClosed {
					logger.Error("system", "", "Tunnel server error: "+err.Error())
				}
			}()
		}
		if fwdMax > 0 {
			fmt.Printf("🔌 Port forwarding on %s (local ports %d-%d)\n", displayHost, fwdMin, fwdMax)
		}

		fmt.Println()
		if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			logger.Error("system", "", "HTTP server error: "+err.Error())
			fmt.Fprintf(os.Stderr, "❌ HTTP server error: %v\n", err)
			os.Exit(1)
		}
	}()

	if *pprofFlag {
		pprofPort := *pprofPortFlag
		if env := strings.TrimSpace(os.Getenv("PANTAU_PPROF_PORT")); env != "" {
			if n, err := strconv.Atoi(env); err == nil && n > 0 {
				pprofPort = n
			}
		}
		pprofAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(pprofPort))
		fmt.Printf("🔬 pprof debug server on http://%s/debug/pprof/ (localhost only)\n", pprofAddr)
		logger.Info("system", "", "pprof debug server enabled", "addr", pprofAddr)
		go func() {
			// Explicit server with timeouts (G114). Handler nil serves only net/http/pprof routes on DefaultServeMux,
			// which the main server never uses, and the listener is loopback-only.
			srv := &http.Server{Addr: pprofAddr, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("system", "", "pprof server error: "+err.Error())
			}
		}()
	}
	if *openBrowserFlag {
		go func() {
			time.Sleep(150 * time.Millisecond)
			openBrowser(fmt.Sprintf("http://localhost:%d", port))
		}()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit
	fmt.Println("\nShutting down Pantau...")
	logger.Info("system", "", "Shutting down Pantau...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	// Forwards own kubectl processes and SSH sessions; end them before the HTTP server goes away.
	server.StopPortForwards()
	_ = httpServer.Shutdown(shutdownCtx)
	_ = tunnelServer.Shutdown(shutdownCtx)
	fmt.Println("Pantau stopped cleanly.")
	logger.Info("system", "", "Pantau stopped cleanly.")
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func startInspectionWorker(ctx context.Context, db *store.DB, ins *inspector.Inspector) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runInspectionCycle(db, ins)
		}
	}
}

// ponytail: cap background inspections at 5 (same as Inspect All); inspectQueued stops a host waiting for a slot from being queued again on the next tick.
var (
	inspectSem    = make(chan struct{}, 5)
	inspectQueued sync.Map
)

// A hung inspection must cost one slot for minutes, never the whole worker for good: a host waits at most
// inspectSlotWait for a slot (the next tick queues it again) and one inspection holds a slot at most inspectHoldMax.
var (
	inspectSlotWait = 2 * time.Minute
	inspectHoldMax  = 3 * time.Minute
)

// dispatchInspection runs one background inspection under the slot limits above.
func dispatchInspection(hostID int64, run func(int64)) {
	defer inspectQueued.Delete(hostID)
	select {
	case inspectSem <- struct{}{}:
	case <-time.After(inspectSlotWait):
		return
	}
	defer func() { <-inspectSem }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(hostID)
	}()
	select {
	case <-done:
	case <-time.After(inspectHoldMax):
		logger.Warn("inspect", strconv.FormatInt(hostID, 10), "inspection still running past the slot limit; slot released", "limit", inspectHoldMax.String())
	}
}

// runInspectionCycle executes a single inspection sweep across hosts that are due.
// Returns false if background inspection is disabled (poll_interval_sec = 0) or on error.
func runInspectionCycle(db *store.DB, ins *inspector.Inspector) bool {
	interval := 300 * time.Second
	if pollStr, err := db.GetSetting("poll_interval_sec"); err == nil && pollStr != "" {
		if sec, err := strconv.Atoi(pollStr); err == nil {
			// ponytail: Setting poll_interval_sec to 0 disables background inspection, running purely on-demand.
			if sec == 0 {
				return false
			}
			if sec >= 30 {
				interval = time.Duration(sec) * time.Second
			}
		}
	}

	hosts, err := db.ListHosts()
	if err != nil {
		return false
	}

	now := time.Now()
	for _, h := range hosts {
		if (h.LastInspected == nil || now.Sub(*h.LastInspected) >= interval) && !ins.IsInspecting(h.ID) {
			if _, queued := inspectQueued.LoadOrStore(h.ID, struct{}{}); queued {
				continue
			}
			go dispatchInspection(h.ID, func(id int64) { _ = ins.InspectHost(id) })
		}
	}
	return true
}

// selectDueSecurityScanHosts selects hosts due for a background security scan.
// It skips hosts that are "down", hosts currently scanning, and hosts whose last scan
// is newer than intervalHours. If intervalHours <= 0, scanning is disabled and returns nil.
func selectDueSecurityScanHosts(hosts []*store.Host, scanTimes map[int64]time.Time, intervalHours int, now time.Time, isScanning func(int64) bool) []*store.Host {
	if intervalHours <= 0 {
		return nil
	}
	interval := time.Duration(intervalHours) * time.Hour
	var due []*store.Host
	for _, h := range hosts {
		if h == nil {
			continue
		}
		if strings.EqualFold(h.Status, "down") {
			continue
		}
		if isScanning != nil && isScanning(h.ID) {
			continue
		}
		lastScan, ok := scanTimes[h.ID]
		if !ok || lastScan.IsZero() || now.Sub(lastScan) >= interval {
			due = append(due, h)
		}
	}
	return due
}

func startSecurityScanWorker(ctx context.Context, db *store.DB, ins *inspector.Inspector) {
	// First run delayed ~2 min after startup.
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Minute):
	}

	runSecurityScanCycle(ctx, db, ins)

	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runSecurityScanCycle(ctx, db, ins)
		}
	}
}

// runSecurityScanCycle executes a single security scan sweep across hosts that are due.
// Returns false if disabled, nil dependencies, or database error.
func runSecurityScanCycle(ctx context.Context, db *store.DB, ins *inspector.Inspector) bool {
	if ins == nil || db == nil {
		return false
	}
	intervalHours := 24
	if valStr, err := db.GetSetting("security_scan_interval_hours"); err == nil && valStr != "" {
		if v, err := strconv.Atoi(strings.TrimSpace(valStr)); err == nil {
			if v <= 0 {
				return false
			}
			if v > 720 {
				intervalHours = 720
			} else {
				intervalHours = v
			}
		}
	}

	hosts, err := db.ListHosts()
	if err != nil || len(hosts) == 0 {
		return false
	}

	scanTimes, err := db.ListSecurityScanTimes()
	if err != nil {
		scanTimes = make(map[int64]time.Time)
	}

	hostPtrs := make([]*store.Host, len(hosts))
	for i := range hosts {
		hostPtrs[i] = &hosts[i]
	}
	due := selectDueSecurityScanHosts(hostPtrs, scanTimes, intervalHours, time.Now(), ins.IsSecurityScanning)
	if len(due) == 0 {
		return true
	}

	// Bounded concurrency: at most 2 concurrent scans
	sem := make(chan struct{}, 2)
	for _, h := range due {
		select {
		case <-ctx.Done():
			return false
		case sem <- struct{}{}:
		}

		go func(hostID int64) {
			defer func() { <-sem }()
			_ = ins.ScanSecurity(hostID)
		}(h.ID)
	}
	return true
}
