package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"riply/internal/api"
	"riply/internal/config"
	"riply/internal/drive"
	"riply/internal/library"
	"riply/internal/logger"
	"riply/internal/makemkvinstall"
	"riply/internal/metrics"
	"riply/internal/naming"
	"riply/internal/rip"
	"riply/internal/scan"
	"riply/internal/sse"
)

func main() {
	// Load config — uses XDG path (~/.config/riply/config.toml) by default
	cfgPath := config.DefaultConfigPath()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		logger.Warn("config load failed", "err", err)
		cfg = config.Default()
	}

	// Initialize components
	scanner := drive.New()
	sseMgr := sse.New()
	m := &metrics.Metrics{}

	// MakeMKV
	var ripper rip.Ripper
	var resolver rip.DiscResolver
	var activity rip.ActivityTracker
	makemkvCommand := cfg.MakemkvCommandOrDefault()
	ripper, resolver, activity = rip.NewMakeMKV(makemkvCommand)
	warnSnapTempDir(makemkvCommand, cfg.TempDir)

	if !ripper.IsAvailable() {
		if rip.IsFlatpakCommand(makemkvCommand) || rip.IsSnapCommand(makemkvCommand) {
			// The user configured a packaged backend and its probe failed:
			// that is a broken configuration (incomplete wrapper, missing
			// package), never a missing binary — the source-build offer
			// must stay quiet and the probe's own error names the problem.
			logger.Warn("Configured MakeMKV backend failed its probe — a native makemkvcon on PATH is not used while this backend is set (ADR-0027)",
				"command", strings.Join(makemkvCommand, " "))
		} else if hint := packagedMakeMKVHint(makemkvCommand); hint != "" {
			// A packaged MakeMKV (flatpak/snap) installed but not
			// configured is the common fresh-machine case. Point at it —
			// never switch silently: the backend changes rip behavior on
			// real hardware, and that decision belongs to the user via
			// settings (ADR-0027).
			logger.Warn(hint)
		} else {
			// Fresh-machine offer: MakeMKV is missing, so suggest
			// installing it. Interactive terminals get a Y/n prompt;
			// anything else (a service launch, a piped stdin) only sees
			// the manual steps, so an unattended server is never blocked
			// on a TTY read.
			ripper, resolver, activity = maybeInstallMakeMKV(ripper, resolver, activity, makemkvCommand)
		}
	}

	if !ripper.IsAvailable() {
		logger.Warn("MakeMKV not found — rip functionality disabled")
	} else {
		logger.Info("MakeMKV available", "version", ripper.Version())
	}

	// Metadata providers — always construct the chain so keys saved later
	// via Settings take effect without a restart; a chain with no keys means
	// naming is disabled.
	namer := naming.New(
		[]naming.ConfiguredProvider{
			{Name: "tmdb", APIKey: cfg.ProviderKey("tmdb")},
			{Name: "omdb", APIKey: cfg.ProviderKey("omdb")},
		},
		cfg.Metadata.Movies, cfg.Metadata.TV)
	if namer.Enabled() {
		logger.Info("Metadata providers configured", "providers", namer.ProviderNames())
	} else {
		logger.Info("Auto-naming disabled", "reason", "no provider API key configured")
	}

	// Library history — SQLite index of ripped and scanned media. A broken
	// database must never take the server down; history is disabled then.
	libPath := filepath.Join(filepath.Dir(cfgPath), "library.db")
	lib, err := library.Open(libPath)
	if err != nil {
		logger.Warn("Library database unavailable; history disabled", "path", libPath, "error", err)
		lib = nil
	} else {
		logger.Info("Library database available", "path", libPath)
	}
	defer func() {
		if lib != nil {
			_ = lib.Close()
		}
	}()

	// Library scan lifecycle — one engine owns scan/reset serialisation,
	// shutdown cancellation and the events (ADR-0011). Its context is
	// cancelled with the graceful shutdown so a running scan cannot outlive
	// the server.
	scanCtx, cancelScan := context.WithCancel(context.Background())
	defer cancelScan()
	scanEngine := scan.New(scanCtx, lib, sseMgr, nil)

	server := api.New(cfg, cfgPath, scanner, ripper, resolver, namer, sseMgr, m, lib, scanEngine, activity)

	// Setup routes
	mux := http.NewServeMux()
	server.RegisterRoutes(mux)

	// Start drive scanning
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start drive/disc detection.
	poller := drive.NewPoller()
	eventCh := make(chan drive.DiscEvent, 64)
	go poller.Run(ctx, eventCh)

	// Feed events to scanner and handle disc title lookup. The ripcycle
	// module is the event loop's one application hook.
	go drive.NewEventLoop(ctx, scanner, ripper, resolver, sseMgr, server.Cycle(), eventCh).Run()

	// ADR-0026: the activity tracker's patch feed becomes one SSE event
	// type — same seam discipline as the rip progress events.
	go relayActivity(ctx, activity, sseMgr)

	// Start HTTP server
	addr := net.JoinHostPort(cfg.HTTPHost, strconv.Itoa(cfg.HTTPPort))
	if !isLoopbackHost(cfg.HTTPHost) {
		logger.Warn("Riply has no authentication — do not expose this address", "host", cfg.HTTPHost)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// M7: cap client send time on bodies/keep-alive reads. WriteTimeout
		// stays 0 deliberately — SSE streams would be killed by it.
		ReadTimeout: 30 * time.Second,
	}

	// Open browser
	go func() {
		time.Sleep(500 * time.Millisecond)
		url := fmt.Sprintf("http://localhost:%d", cfg.HTTPPort)
		logger.Info("Opening browser", "url", url)
		openBrowser(url)
	}()

	logger.Info("Riply starting", "addr", addr)

	// Run ListenAndServe in a goroutine so we can listen for signals.
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	// Listen for SIGINT/SIGTERM.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		logger.Error("HTTP server", "error", err)
		os.Exit(1)
	case sig := <-sigCh:
		logger.Info("shutdown requested", "signal", sig)
	}

	// Graceful shutdown.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown timed out", "error", err)
		os.Exit(1)
	}

	// Kill any in-flight library scan (ADR-0011): the engine's context is
	// cancelled once the rip lifecycle has wound down.
	cancelScan()

	// Shutdown HTTP server.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("HTTP shutdown", "error", err)
	}

	// Stop drive detection and cancel the drive context.
	poller.Stop()
	cancel()

	logger.Info("shutdown complete")
	os.Exit(0)
}

// flatpakAppID is the Flathub app id of the community MakeMKV flatpak.
const flatpakAppID = "com.makemkv.MakeMKV"

// packagedMakeMKVHint reports that a packaged MakeMKV is installed but not
// what the backend command launches — the exact makemkv_command snippet to
// set, restart included (the backend is restart-only like http_port). A
// non-empty return means the source-build offer must stay quiet: installing
// a second MakeMKV under an existing flatpak is never what the user wants.
func packagedMakeMKVHint(command []string) string {
	if rip.IsFlatpakCommand(command) || rip.IsSnapCommand(command) {
		// The backend already routes into a package; a failing wrapper is
		// that package's problem, not a fresh machine's.
		return ""
	}
	if _, err := exec.LookPath("flatpak"); err == nil &&
		exec.Command("flatpak", "info", flatpakAppID).Run() == nil {
		return "MakeMKV flatpak detected but not used — set makemkv_command = " +
			"[\"flatpak\", \"run\", \"--command=makemkvcon\", \"" + flatpakAppID + "\"]" +
			" in config.toml (or via Settings) and restart"
	}
	if _, err := exec.LookPath("snap"); err == nil &&
		exec.Command("snap", "list", "makemkv").Run() == nil {
		return "MakeMKV snap detected but not used — set makemkv_command = " +
			"[\"snap\", \"run\", \"makemkv.makemkvcon\"]" +
			" in config.toml (or via Settings) and restart"
	}
	return ""
}

// warnSnapTempDir surfaces the snap backend's one confinement trap at
// startup: a strictly confined snap sees $HOME (home plug) but its own
// private /tmp, so a rip aimed at a temp_dir outside $HOME would land in
// the snap's invisible private tmp and the move step would never find the
// files. Startup-only: temp_dir is live-editable, the warning is a best
// effort at boot, not a gate.
func warnSnapTempDir(command []string, tempDir string) {
	if !rip.IsSnapCommand(command) {
		return
	}
	home, err := os.UserHomeDir()
	if err == nil && (tempDir == home || strings.HasPrefix(tempDir, home+string(filepath.Separator))) {
		return
	}
	logger.Warn("Snap backend: temp_dir must be under $HOME — the snap cannot write outside it, so rips into the current temp_dir will fail",
		"temp_dir", tempDir)
}

// maybeInstallMakeMKV is the fresh-machine MakeMKV offer. When the ripper
// has no working MakeMKV, it offers to install it; on a successful install
// it returns a fresh ripper so the new binary is probed (the original
// instance cached its negative verdict at construction). On a declined
// offer, a non-interactive terminal, or a failed install it returns the
// original ripper unchanged, so rip functionality stays disabled but the
// server still starts.
func maybeInstallMakeMKV(original rip.Ripper, resolver rip.DiscResolver, activity rip.ActivityTracker, makemkvCommand []string) (rip.Ripper, rip.DiscResolver, rip.ActivityTracker) {
	if makemkvinstall.Prompt() {
		if err := makemkvinstall.RunInstall(); err != nil {
			logger.Warn("MakeMKV install failed", "error", err)
			fmt.Println()
			fmt.Println(makemkvinstall.ManualInstructions())
			return original, resolver, activity
		}
		logger.Info("MakeMKV installed — re-probing")
		fresh, freshRes, freshAct := rip.NewMakeMKV(makemkvCommand)
		if fresh.IsAvailable() {
			return fresh, freshRes, freshAct
		}
		logger.Warn("MakeMKV still unavailable after install — check that makemkvcon is on PATH")
	}
	fmt.Println()
	fmt.Println(makemkvinstall.ManualInstructions())
	return original, resolver, activity
}

// relayActivity pumps the activity tracker's best-effort patch feed onto
// the one event type it owns (ADR-0026). The feed never closes; shutdown
// cancels the context.
func relayActivity(ctx context.Context, tracker rip.ActivityTracker, sseMgr *sse.Manager) {
	for {
		select {
		case <-ctx.Done():
			return
		case u, ok := <-tracker.Updates():
			if !ok {
				return
			}
			var a *sse.Activity
			if u.Activity != nil {
				a = &sse.Activity{State: u.Activity.State, Detail: u.Activity.Detail, Holder: u.Activity.Holder}
			}
			// Transitions are rare (a few per disc read), so the activity
			// event both patches the line live AND invalidates the main
			// view: the card's structure (badge, activity line, progress
			// seed) re-renders through the normal refetch path instead of
			// keeping a stale activity line alive until an unrelated
			// render (ADR-0026).
			sseMgr.Publish(sse.Event{
				Type:     "makemkv_activity",
				Drive:    u.Drive,
				Activity: a,
				Views:    []string{"main"},
			})
		}
	}
}

// isLoopbackHost reports whether the bind host only accepts connections from
// this machine. Empty binds all interfaces (not loopback). "localhost" and any
// name are resolved; every resolved address must be loopback — including
// IPv4-mapped IPv6 such as ::ffff:127.0.0.1, which net.ParseIP reports via
// IsLoopback once parsed.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	addrs, err := net.LookupHost(host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		ip := net.ParseIP(a)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("cmd", "/c", "start", "", url)
	default:
		return
	}
	if err := cmd.Start(); err != nil {
		logger.Warn("Browser open failed", "url", url, "error", err)
	}
}
