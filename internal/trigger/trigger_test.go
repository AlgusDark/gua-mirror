package trigger

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRunEmitsOnContentChange covers the wiring: a real content change
// arriving via fsnotify must produce a downstream tick. We seed the
// file before starting Run so the startup tick is the only "first
// content observed" event, then write a different value and expect a
// post-write tick.
//
// We intentionally do NOT assert the *negative* (rewrite with the same
// content produces no tick) via fsnotify, because os.WriteFile opens
// with O_TRUNC, which on Linux/inotify fires a Write event with the
// file briefly empty in between truncate and the data write. That
// empty-window read makes a "rewrite-then-quiet" assertion structurally
// racy across fsnotify backends (kqueue often coalesces; inotify
// doesn't). The dedup contract itself is exercised deterministically
// by the readTrimmed-level tests below.
func TestRunEmitsOnContentChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip")
	if err := os.WriteFile(path, []byte("45.87.213.83\n"), 0o644); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan struct{}, 4)
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// Order matters: cancel runs first, then Wait collects the goroutine.
	done := runAsync(t, ctx, path, 250*time.Millisecond, ticks, log)
	defer done.Wait()
	defer cancel()

	expectTick(t, ticks, "startup")

	if err := os.WriteFile(path, []byte("203.0.113.7\n"), 0o644); err != nil {
		t.Fatalf("change: %v", err)
	}
	expectTick(t, ticks, "after content change")
}

// TestRunEmitsOnFirstObservableContent covers the legitimate first-boot
// race: the directory exists but the file does not yet, then gluetun
// writes the file. We must reconcile when the file first appears.
func TestRunEmitsOnFirstObservableContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip")

	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan struct{}, 4)
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	done := runAsync(t, ctx, path, 250*time.Millisecond, ticks, log)
	defer done.Wait()
	defer cancel()

	expectTick(t, ticks, "startup")

	if err := os.WriteFile(path, []byte("45.87.213.83\n"), 0o644); err != nil {
		t.Fatalf("first write: %v", err)
	}
	expectTick(t, ticks, "first observable content")
}

// TestReadTrimmedCapsAtMaxBytes is the bounded-read defense-in-depth
// check. A writer that emits a payload larger than we ever expect for
// an IP file must not cause us to allocate unbounded memory. We assert
// the property directly on readTrimmed rather than through fsnotify,
// because real fsnotify+file-truncate-write sequences can interleave
// events with reads in ways that vary by backend (kqueue coalesces
// rewrites of identical content; inotify does not), and that
// interleaving would make a Run-level assertion flaky cross-platform
// for reasons unrelated to the read cap.
func TestReadTrimmedCapsAtMaxBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip")

	big := bytes.Repeat([]byte{'X'}, 1<<20) // 1 MiB
	if err := os.WriteFile(path, big, 0o644); err != nil {
		t.Fatalf("write big: %v", err)
	}

	got, err := readTrimmed(path)
	if err != nil {
		t.Fatalf("readTrimmed: %v", err)
	}
	if len(got) != maxPublicIPFileBytes {
		t.Errorf("len(readTrimmed) = %d, want %d (cap)",
			len(got), maxPublicIPFileBytes)
	}
}

// TestReadTrimmedTrimsSurroundingWhitespace pins the trim contract
// independently of fsnotify wiring. Trimming guards against spurious
// reconciles when a writer changes only trailing newlines.
func TestReadTrimmedTrimsSurroundingWhitespace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip")
	if err := os.WriteFile(path, []byte("  45.87.213.83\n\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := readTrimmed(path)
	if err != nil {
		t.Fatalf("readTrimmed: %v", err)
	}
	if string(got) != "45.87.213.83" {
		t.Errorf("readTrimmed = %q, want %q", got, "45.87.213.83")
	}
}

// TestRunStaysQuietWhileTunnelIsStable is the regression test for the
// false positive this warning logic replaced. A stable VPN session
// leaves PUBLICIP_FILE untouched indefinitely, so the safety poll does
// all the work by design. Many polls in a row with the file present and
// unchanged is the healthiest state the daemon has, and it must produce
// no warnings at all.
func TestRunStaysQuietWhileTunnelIsStable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip")
	if err := os.WriteFile(path, []byte("45.87.213.83\n"), 0o644); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	var buf threadSafeBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx, cancel := context.WithCancel(context.Background())
	const polls = 30
	ticks := make(chan struct{}, polls+2)

	// A very short poll interval lets us rack up many polls quickly
	// without waiting real wall-clock time for production intervals.
	done := runAsync(t, ctx, path, 5*time.Millisecond, ticks, log)
	defer done.Wait()
	defer cancel()

	for i := 0; i < polls; i++ {
		expectTick(t, ticks, "poll/startup tick")
	}

	if got := buf.String(); strings.Contains(got, "level=WARN") {
		t.Errorf("stable tunnel must not warn, got: %s", got)
	}
}

// TestRunWarnsWhenPublicIPFileStaysAbsent covers the misconfiguration
// the old warning was reaching for but could not isolate: nothing is
// writing PUBLICIP_FILE, because the volume is not shared or the path
// is wrong. Persistent absence is unambiguous, so unlike "no content
// changes" it is safe to warn on.
func TestRunWarnsWhenPublicIPFileStaysAbsent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ip")

	var buf threadSafeBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan struct{}, absentPollWarnThreshold+4)

	done := runAsync(t, ctx, path, 5*time.Millisecond, ticks, log)
	defer done.Wait()
	defer cancel()

	// Startup tick plus enough polls to cross the absence threshold.
	for i := 0; i < absentPollWarnThreshold+2; i++ {
		expectTick(t, ticks, "poll/startup tick")
	}

	if got := buf.String(); !strings.Contains(got, "absent across consecutive safety polls") {
		t.Errorf("expected absent-file warning, got: %s", got)
	}
}

// TestWatchHealthWarnsOnceOnMissedChange pins the condition that really
// does prove the watcher is broken: the poll reads content the watcher
// never reported. We drive watchHealth directly rather than through
// fsnotify because there is no portable way to make a real watcher miss
// a write on demand -- and per the notes above, fsnotify's event
// timing already varies by backend.
//
// It also pins the edge-triggering: a broken watcher stays broken, and
// re-warning every poll would recreate the log spam this change set out
// to remove.
func TestWatchHealthWarnsOnceOnMissedChange(t *testing.T) {
	var buf threadSafeBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := &watchHealth{}

	if adopt := w.observePoll("/gluetun/ip", "/gluetun", []byte("203.0.113.7"), nil,
		[]byte("45.87.213.83"), time.Hour, log); !adopt {
		t.Error("observePoll should adopt content the watcher missed")
	}
	first := strings.Count(buf.String(), "no filesystem event arrived")
	if first != 1 {
		t.Fatalf("missed-change warnings after first poll = %d, want 1", first)
	}

	// Still diverging, still broken: no second warning.
	w.observePoll("/gluetun/ip", "/gluetun", []byte("198.51.100.9"), nil,
		[]byte("203.0.113.7"), time.Hour, log)
	if got := strings.Count(buf.String(), "no filesystem event arrived"); got != 1 {
		t.Errorf("missed-change warnings = %d, want 1 (edge-triggered)", got)
	}
}

// TestWatchHealthRecoversAfterWatcherDelivers confirms a real watcher
// event clears the warned state, so a watcher that recovers reports it
// and can warn again if it breaks a second time.
func TestWatchHealthRecoversAfterWatcherDelivers(t *testing.T) {
	var buf threadSafeBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := &watchHealth{}

	w.observePoll("/gluetun/ip", "/gluetun", []byte("203.0.113.7"), nil,
		[]byte("45.87.213.83"), time.Hour, log)
	w.observeWatcherChange("/gluetun/ip", log)

	if got := buf.String(); !strings.Contains(got, "fast path is working again") {
		t.Errorf("expected recovery log after watcher delivered, got: %s", got)
	}
	if w.missedChangeWarned {
		t.Error("missedChangeWarned should be cleared by a watcher event")
	}

	w.observePoll("/gluetun/ip", "/gluetun", []byte("198.51.100.9"), nil,
		[]byte("203.0.113.7"), time.Hour, log)
	if got := strings.Count(buf.String(), "no filesystem event arrived"); got != 2 {
		t.Errorf("missed-change warnings = %d, want 2 (re-armed after recovery)", got)
	}
}

// TestWatchHealthStaysQuietOnUnchangedContent is the unit-level twin of
// the stable-tunnel test: the overwhelmingly common poll outcome must
// neither warn nor ask the caller to adopt anything.
func TestWatchHealthStaysQuietOnUnchangedContent(t *testing.T) {
	var buf threadSafeBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := &watchHealth{}

	same := []byte("45.87.213.83")
	for i := 0; i < 50; i++ {
		if adopt := w.observePoll("/gluetun/ip", "/gluetun", same, nil, same, time.Hour, log); adopt {
			t.Fatal("unchanged content must not be adopted as a new lastSeen")
		}
	}
	if got := buf.String(); strings.Contains(got, "level=WARN") {
		t.Errorf("unchanged content must not warn, got: %s", got)
	}
}

// TestWatchHealthReportsAbsenceRecovery covers the transition back out
// of the absent state, so an operator who fixes the mount sees that the
// earlier warning no longer applies.
func TestWatchHealthReportsAbsenceRecovery(t *testing.T) {
	var buf threadSafeBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := &watchHealth{}

	for i := 0; i < absentPollWarnThreshold; i++ {
		w.observePoll("/gluetun/ip", "/gluetun", nil, fs.ErrNotExist, nil, time.Hour, log)
	}
	if got := strings.Count(buf.String(), "absent across consecutive safety polls"); got != 1 {
		t.Fatalf("absence warnings = %d, want 1", got)
	}

	// gluetun starts writing: first readable poll is a real change.
	w.observePoll("/gluetun/ip", "/gluetun", []byte("45.87.213.83"), nil, nil, time.Hour, log)
	if got := buf.String(); !strings.Contains(got, "readable again") {
		t.Errorf("expected absence-recovery log, got: %s", got)
	}
	if w.absentPolls != 0 {
		t.Errorf("absentPolls = %d, want 0 after a readable poll", w.absentPolls)
	}
}

// runAsync starts trigger.Run on a goroutine and returns a WaitGroup
// the caller defers Wait() on, so test cleanup always observes a clean
// shutdown.
func runAsync(t *testing.T, ctx context.Context, path string, interval time.Duration, ticks chan struct{}, log *slog.Logger) *sync.WaitGroup {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := Run(ctx, path, interval, ticks, log); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	return &wg
}

// expectTick reads one tick from ticks with a timeout that's still
// well below "the test is hung" so failures surface as failures, not
// as the Go test runner's two-minute global timeout.
func expectTick(t *testing.T, ticks <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ticks:
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for tick: %s", label)
	}
}

// threadSafeBuffer lets slog write to a buffer from one goroutine while
// the test reads from another without racing. bytes.Buffer is not safe
// for concurrent use.
type threadSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *threadSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *threadSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
