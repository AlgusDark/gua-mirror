// Command gua-mirror keeps the public IPv6 GUA of a NAT66 VPN mirrored as a
// deprecated alias on the tunnel interface. See README for the why.
package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/AlgusDark/gua-mirror/internal/alias"
	"github.com/AlgusDark/gua-mirror/internal/config"
	"github.com/AlgusDark/gua-mirror/internal/detect"
	"github.com/AlgusDark/gua-mirror/internal/qbt"
	"github.com/AlgusDark/gua-mirror/internal/trigger"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "dev"

// healthSentinelPath is touched on every successful reconcile. The container
// HEALTHCHECK reads its mtime to decide if the daemon is alive. /run is a
// tmpfs in standard Linux containers so this never touches disk.
const healthSentinelPath = "/run/gua-mirror/healthy"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))
	slog.SetDefault(log)

	log.Info("gua-mirror starting",
		"version", version,
		"interface", cfg.TunInterface,
		"publicip_file", cfg.PublicIPFile,
		"v6_endpoints", cfg.IPv6EchoEndpoints,
		"safety_poll", cfg.SafetyPollInterval,
		"qbittorrent_enabled", cfg.QBittorrent != nil,
	)

	warnIfPublicIPPathMissing(cfg.PublicIPFile, log)

	if err := os.MkdirAll(filepath.Dir(healthSentinelPath), 0o755); err != nil {
		log.Warn("could not create health sentinel directory; "+
			"HEALTHCHECK will report unhealthy",
			"path", healthSentinelPath, "err", err)
	}

	detector := detect.New(cfg.IPv6EchoEndpoints, log)
	aliasMgr := alias.NewManager(cfg.TunInterface, log)

	var qbtClient *qbt.Client
	if cfg.QBittorrent != nil {
		qbtClient, err = qbt.New(
			cfg.QBittorrent.URL,
			cfg.QBittorrent.Username,
			cfg.QBittorrent.Password,
			log,
		)
		if err != nil {
			return err
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(),
		syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	triggers := make(chan struct{}, 1)
	go func() {
		if err := trigger.Run(ctx, cfg.PublicIPFile, cfg.SafetyPollInterval, triggers, log); err != nil {
			log.Error("trigger loop exited", "err", err)
			cancel()
		}
	}()

	// firstReconcile flips to false after the first successful reconcile
	// completes. It exists so the daemon issues exactly one reannounce
	// on startup regardless of whether the alias was adopted as-is
	// (changed=false) -- this hedges against the previous gua-mirror
	// having died after setting the alias but before reannouncing, or
	// trackers having been told a stale GUA the last time qBT ran.
	// After the first tick, reannounce is gated strictly on actual
	// alias changes; in steady state on a stable VPN session this means
	// zero reannounce traffic.
	firstReconcile := true
	for {
		select {
		case <-ctx.Done():
			log.Info("shutting down")
			return nil
		case <-triggers:
			reconcile(ctx, detector, aliasMgr, qbtClient, log, &firstReconcile)
		}
	}
}

// reconcile runs the pipeline once per trigger: detect the current GUA,
// reconcile the deprecated alias on the tunnel interface, and (if
// configured and the alias actually moved -- or this is the first tick)
// tell qBittorrent to reannounce so trackers see the new address.
// Errors are logged and swallowed; the next trigger will retry. We
// never want to crash the daemon over a transient HTTP blip.
//
// The alias manager is the source of truth for the observed alias on
// the interface, so this function does not carry any in-memory cache:
// each call reads the kernel, computes the diff, and applies the
// minimum mutation needed. See alias.Manager.Reconcile for the details.
//
// The health sentinel is touched after a successful detection, before
// the alias mutation. That is the right signal for the HEALTHCHECK:
// the main loop is alive and end-to-end detection works, regardless of
// whether the alias actually needed to change on this tick.
//
// firstReconcile is a pointer so this function can flip it to false
// after a successful reconcile -- "first" here means "first successful
// pass," not "first invocation," because a detection failure on the
// first tick should not consume the startup reannounce.
func reconcile(ctx context.Context, det *detect.Detector, mgr *alias.Manager, q *qbt.Client, log *slog.Logger, firstReconcile *bool) {
	detectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	desired, err := det.Detect(detectCtx)
	if err != nil {
		log.Warn("v6 detection failed; keeping previous alias", "err", err)
		return
	}
	touchHealthSentinel(log)

	changed, err := mgr.Reconcile(ctx, desired)
	if err != nil {
		log.Error("alias reconcile failed", "err", err)
		return
	}

	startup := *firstReconcile
	*firstReconcile = false

	if q == nil {
		return
	}
	if !changed && !startup {
		log.Debug("alias unchanged; skipping reannounce")
		return
	}
	qctx, qcancel := context.WithTimeout(ctx, 15*time.Second)
	defer qcancel()
	if err := q.ReannounceAll(qctx); err != nil {
		log.Warn("qbittorrent reannounce failed", "err", err)
	}
}

// touchHealthSentinel updates the mtime of the sentinel file the container
// HEALTHCHECK reads. Failures are logged at debug and swallowed: a missing
// sentinel will fail the healthcheck, which is the loudest possible signal,
// so we don't need to also fail reconcile over it.
func touchHealthSentinel(log *slog.Logger) {
	now := time.Now()
	if err := os.Chtimes(healthSentinelPath, now, now); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Debug("touch health sentinel failed", "err", err)
		}
		f, err := os.Create(healthSentinelPath)
		if err != nil {
			log.Debug("create health sentinel failed", "err", err)
			return
		}
		_ = f.Close()
	}
}

// warnIfPublicIPPathMissing reports the common misconfiguration where
// PUBLICIP_FILE points at a path no writer ever produces.
//
// Two distinct states are checked:
//
//   - Parent directory missing. The filesystem watcher will fail to attach
//     and the daemon will exit shortly after this warning -- but the
//     warning makes it obvious *why*. The fix is to mount the VPN
//     container's shared volume into this container at the right path.
//
//   - Parent present but the file itself not yet written. This is the
//     legitimate first-boot state; the watcher attaches to the directory
//     and waits for the first write. Logged at info as reassurance, not a
//     problem. If the file never appears, trigger.Run escalates to a
//     warning once absence outlives a couple of safety polls -- this
//     startup line is deliberately not the last word on it.
//
// We don't try to recover from the first case (poll-only mode is a strictly
// worse degraded state that no one asked for); we just make the failure
// mode loud enough that an operator finds the misconfig within seconds.
func warnIfPublicIPPathMissing(path string, log *slog.Logger) {
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			log.Warn("PUBLICIP_FILE parent directory does not exist; "+
				"mount the VPN container's shared volume here or fix PUBLICIP_FILE. "+
				"The filesystem watcher will fail to attach and the daemon will exit.",
				"path", path, "dir", dir)
		} else {
			log.Warn("PUBLICIP_FILE parent directory stat failed",
				"path", path, "dir", dir, "err", err)
		}
		return
	}
	if _, err := os.Stat(path); err != nil && errors.Is(err, fs.ErrNotExist) {
		log.Info("PUBLICIP_FILE not present yet; "+
			"waiting for first write from the VPN container",
			"path", path)
	}
}

func parseLogLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
