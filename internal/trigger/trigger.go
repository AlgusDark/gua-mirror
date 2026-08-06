// Package trigger emits reconciliation ticks driven by file-content changes
// and a periodic safety poll.
//
// Why we watch the *parent directory*, not the file: gluetun (and most
// well-behaved writers) replace the file atomically via rename, which
// changes the inode and silently breaks any watcher attached directly to
// the file.
//
// Why we dedup by content: gluetun rewrites PUBLICIP_FILE on every
// publicip refresh, including refreshes where the contents did not change
// (same VPN exit re-fetched). Treating every filesystem event as a
// reconcile trigger would pay an HTTPS round-trip to a third-party echo
// for changes that cannot move the v6 GUA. We read the file on each
// filesystem event and suppress events that did not change the trimmed
// content. The safety poll remains unconditional: it exists for cases
// where the v6 GUA changes without a corresponding v4 file change (NAT66
// pool reassignment on the VPN exit), and for cases where the watcher
// itself has gone silent.
//
// Why the poll also reads the file: it is the only place that can
// observe watcher health. Comparing what the poll reads against what
// the watcher last reported distinguishes "nothing has changed" from
// "changes are happening and the watcher is not telling us." See
// watchHealth.
package trigger

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// absentPollWarnThreshold is how many back-to-back safety polls may
// observe a missing PUBLICIP_FILE before we warn. gluetun writes the
// file within seconds of the tunnel coming up, so a single absent poll
// can legitimately race a slow cold start; two in a row means a full
// poll interval elapsed with no writer, which is a misconfiguration
// rather than a race.
const absentPollWarnThreshold = 2

// maxPublicIPFileBytes is the most we will read from PUBLICIP_FILE on any
// single inotify event. Real writers (gluetun) emit a single IP address
// per line, well under 64 bytes; 1 KiB is generous and bounds resource
// use if the path is ever replaced with something unexpectedly large
// (compromised writer, mis-pointed path, symlink target rotation). The
// daemon still trusts whoever can write to the path -- this is
// defense-in-depth, not an isolation boundary.
const maxPublicIPFileBytes = 1 << 10

// Run blocks until ctx is cancelled, sending a tick on out:
//   - immediately on start (so callers do an initial reconciliation),
//   - whenever the trimmed content of the file at path changes,
//   - every safetyInterval if no content events have arrived in that window.
//
// Ticks are coalesced: if a receiver is busy, additional ticks are dropped
// rather than queued. The next tick will catch them up to current state.
//
// The safety poll is a fallback for cases where inotify is unreliable
// (silent watcher death, unusual filesystems, or the VPN updating v6
// state without rewriting the IPv4 publicip file). Each poll also reads
// the file to check that the watcher is still trustworthy; see
// watchHealth for what that can and cannot conclude.
func Run(ctx context.Context, path string, safetyInterval time.Duration, out chan<- struct{}, log *slog.Logger) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()

	dir := filepath.Dir(path)
	base := filepath.Base(path)
	if err := watcher.Add(dir); err != nil {
		return err
	}

	timer := time.NewTimer(safetyInterval)
	defer timer.Stop()

	// lastSeen is the trimmed content from the most recent file read, or
	// nil before any successful read.
	//
	// Note: a nil lastSeen and a successfully-read trimmed-empty file
	// are indistinguishable to bytes.Equal. In practice gluetun (the
	// only documented writer) always writes a single IP address line,
	// so the trimmed content cannot legitimately be empty; the
	// degenerate case ("writer suddenly produces an empty file") would
	// be picked up on the next safety-poll tick. If a future
	// integration needs to distinguish those states, replace the
	// sentinel with an explicit haveLastSeen bool.
	var lastSeen []byte
	// Seed lastSeen if the file already exists at startup. Otherwise the
	// first inotify event will populate it. Read errors are tolerated:
	// fail-safely means "reconcile when in doubt", and the worst case is
	// one extra HTTPS request.
	if seed, err := readTrimmed(path); err == nil {
		lastSeen = seed
		log.Debug("seeded last-seen content", "bytes", len(seed))
	}

	health := &watchHealth{}

	emit := func(reason string) {
		log.Debug("trigger fired", "reason", reason)
		select {
		case out <- struct{}{}:
		default:
			// Receiver is still working on a previous tick; coalesce.
		}
		// Reset the safety-poll countdown so it only fires when truly idle.
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(safetyInterval)
	}

	emit("startup")

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			if filepath.Base(ev.Name) != base {
				continue
			}
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) == 0 {
				continue
			}
			// Read the file and dedup by trimmed content. A read error
			// (file disappeared between events, transient I/O, mid-rename
			// race) is treated as "content might have changed" and we
			// emit -- the reconciler can decide what to do with no signal.
			content, err := readTrimmed(path)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					log.Debug("file read failed; emitting anyway",
						"path", path, "err", err)
				}
				emit("inotify:" + ev.Op.String() + " (unreadable)")
				continue
			}
			if bytes.Equal(content, lastSeen) {
				log.Debug("file event suppressed; content unchanged",
					"op", ev.Op.String(), "bytes", len(content))
				continue
			}
			lastSeen = content
			health.observeWatcherChange(path, log)
			emit("inotify:" + ev.Op.String())
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			log.Warn("inotify error", "err", err)
		case <-timer.C:
			// The tick is unconditional: the poll exists precisely for
			// the changes the watcher cannot see, so it must fire even
			// when this file looks untouched. The read is only for
			// diagnosis, and it doubles as a dedup update so a later
			// event carrying content the poll already reconciled is
			// correctly suppressed.
			content, err := readTrimmed(path)
			if health.observePoll(path, dir, content, err, lastSeen, safetyInterval, log) {
				lastSeen = content
			}
			emit("safety-poll")
		}
	}
}

// watchHealth decides when the filesystem watcher deserves an operator's
// attention, using the safety poll as its observation point.
//
// The counter this replaced warned after N consecutive polls with no
// intervening content change, on the theory that a healthy stack sees
// the IP file change every time the VPN reconnects. That theory is
// wrong: gluetun rewrites PUBLICIP_FILE only when it refreshes the
// public IP, so a tunnel that simply stays up produces no content
// changes for as long as it stays up. There is no upper bound on that,
// which means the old warning fired reliably on the healthiest possible
// stack -- and content-dedup made it worse, because suppressed events
// (gluetun rewriting the same IP) did not reset the counter either. A
// signal that cannot separate "stable" from "broken" is not a signal.
//
// Two conditions can actually be diagnosed from a poll, and both are
// true positives:
//
//   - The file is absent across consecutive polls. gluetun writes it
//     within seconds of connecting, so persistent absence means no
//     writer is producing this path: a missing volume mount, a wrong
//     PUBLICIP_FILE, or gluetun's own PUBLICIP_FILE left unset.
//
//   - The poll reads content that differs from what the watcher last
//     reported. The file changed and no filesystem event arrived, so
//     the watcher is not seeing writes to this directory and the poll
//     is the only thing keeping the alias current. This is the silent
//     watcher death the poll exists to backstop, and it is the one
//     condition that genuinely proves the fast path is broken.
//
// The second condition has one theoretical false positive: a write that
// lands in the microseconds between the poll timer firing and its event
// being handled is seen by the poll first. At production poll intervals
// that window is vanishingly small, and it costs one warning followed
// immediately by the recovery line when the event is processed, so it
// is not worth serialising the two paths to close.
//
// Both warnings are edge-triggered -- emitted when the daemon enters
// the bad state, with a matching recovery line when it leaves. A
// persistent misconfiguration should be loud once, not once per
// interval forever.
type watchHealth struct {
	absentPolls        int
	missedChangeWarned bool
}

// observePoll records what one safety poll saw. content and readErr are
// the result of reading path; lastSeen is the content the watcher last
// reported. It reports whether the caller should adopt content as the
// new lastSeen, which is true exactly when the poll observed a real
// change the watcher missed.
func (w *watchHealth) observePoll(path, dir string, content []byte, readErr error, lastSeen []byte, interval time.Duration, log *slog.Logger) bool {
	switch {
	case errors.Is(readErr, fs.ErrNotExist):
		w.absentPolls++
		if w.absentPolls == absentPollWarnThreshold {
			log.Warn("PUBLICIP_FILE has been absent across consecutive safety polls; "+
				"check that PUBLICIP_FILE is shared from the VPN container "+
				"and that the VPN container is configured to write it",
				"path", path, "consecutive", w.absentPolls, "interval", interval)
		}
		return false

	case readErr != nil:
		// Distinct from absence: the path exists but we cannot read it,
		// which is usually a permissions or mount-mode problem rather
		// than a missing writer. Not edge-triggered, because unlike the
		// two states above this one is expected to be transient.
		log.Warn("PUBLICIP_FILE unreadable on safety poll",
			"path", path, "err", readErr)
		return false
	}

	if w.absentPolls >= absentPollWarnThreshold {
		log.Info("PUBLICIP_FILE is readable again", "path", path)
	}
	w.absentPolls = 0

	if bytes.Equal(content, lastSeen) {
		// The steady state on a stable tunnel. Deliberately silent.
		log.Debug("safety poll observed unchanged content",
			"path", path, "bytes", len(content))
		return false
	}

	if !w.missedChangeWarned {
		w.missedChangeWarned = true
		log.Warn("PUBLICIP_FILE changed but no filesystem event arrived; "+
			"the watcher is not seeing writes to this directory, so the "+
			"safety poll is the only thing keeping the alias current",
			"path", path, "dir", dir, "interval", interval)
	}
	return true
}

// observeWatcherChange records that the watcher delivered a real content
// change, which is direct proof the fast path works and clears any
// outstanding missed-change warning.
func (w *watchHealth) observeWatcherChange(path string, log *slog.Logger) {
	w.absentPolls = 0
	if w.missedChangeWarned {
		w.missedChangeWarned = false
		log.Info("filesystem watcher delivered a content change; "+
			"the fast path is working again", "path", path)
	}
}

// readTrimmed reads the file and returns its content with leading and
// trailing whitespace removed. Trimming guards against spurious reconciles
// when a writer changes only trailing newlines or surrounding whitespace.
// Reads are capped at maxPublicIPFileBytes; see that constant for why.
func readTrimmed(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxPublicIPFileBytes))
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b), nil
}
