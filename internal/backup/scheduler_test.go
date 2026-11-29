package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oscillatelabsllc/engram/internal/db"
)

// fakeStore writes empty files with distinct snapshot names, or fails.
type fakeStore struct {
	mu    sync.Mutex
	n     int
	fail  error
	block chan struct{} // when set, Snapshot waits on it
}

func (f *fakeStore) Snapshot(ctx context.Context, dir string, kind db.SnapshotKind) (string, error) {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return "", f.fail
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.n++
	path := filepath.Join(dir, fmt.Sprintf("%s202611%02dT030000Z.duckdb", kind, f.n))
	return path, os.WriteFile(path, nil, 0o600)
}

func (f *fakeStore) runs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func env(vals map[string]string) func(string) string {
	return func(k string) string { return vals[k] }
}

func names(t *testing.T, dir, prefix string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestConfigFromEnv(t *testing.T) {
	cfg, err := ConfigFromEnv(env(nil))
	if err != nil || cfg.Dir != "" {
		t.Errorf("unset dir: want disabled, got %+v (%v)", cfg, err)
	}
	cfg, err = ConfigFromEnv(env(map[string]string{"ENGRAM_SNAPSHOT_DIR": "/snap"}))
	if err != nil || cfg.Interval != 24*time.Hour || cfg.Keep != 7 {
		t.Errorf("defaults: got %+v (%v)", cfg, err)
	}
	// the smallest accepted values, so the minimums are pinned at their boundary
	cfg, err = ConfigFromEnv(env(map[string]string{"ENGRAM_SNAPSHOT_DIR": "/snap",
		"ENGRAM_SNAPSHOT_INTERVAL": "1m", "ENGRAM_SNAPSHOT_KEEP": "1"}))
	if err != nil || cfg.Interval != time.Minute || cfg.Keep != 1 {
		t.Errorf("1m and keep 1: got %+v (%v)", cfg, err)
	}
	for _, bad := range []map[string]string{
		{"ENGRAM_SNAPSHOT_DIR": "/snap", "ENGRAM_SNAPSHOT_INTERVAL": "daily"},
		{"ENGRAM_SNAPSHOT_DIR": "/snap", "ENGRAM_SNAPSHOT_INTERVAL": "59s"},
		{"ENGRAM_SNAPSHOT_DIR": "/snap", "ENGRAM_SNAPSHOT_KEEP": "0"},
		{"ENGRAM_SNAPSHOT_DIR": "/snap", "ENGRAM_SNAPSHOT_KEEP": "seven"},
	} {
		if _, err := ConfigFromEnv(env(bad)); err == nil {
			t.Errorf("%v: want an error, not a default", bad)
		}
	}
}

func TestNextDue(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	cases := []struct {
		name   string
		latest time.Time
		ok     bool
		want   time.Time
	}{
		{"no snapshot yet: now", time.Time{}, false, now},
		{"recent snapshot: one interval after it", now.Add(-2 * time.Hour), true, now.Add(22 * time.Hour)},
		{"overdue snapshot: now", now.Add(-30 * time.Hour), true, now},
	}
	for _, c := range cases {
		if got := nextDue(c.latest, c.ok, day, now); !got.Equal(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	daily := NewScheduler(&fakeStore{}, Config{Interval: 24 * time.Hour})
	if got := daily.retryAfter(errors.New("disk full")); got != time.Hour {
		t.Errorf("failure: want a retry within the hour, got %v", got)
	}
	if got := daily.retryAfter(ErrRunning); got != time.Minute {
		t.Errorf("busy: want 1m, got %v", got)
	}
	if got := daily.retryAfter(nil); got != 24*time.Hour {
		t.Errorf("success: want the interval, got %v", got)
	}
	short := NewScheduler(&fakeStore{}, Config{Interval: 10 * time.Minute})
	if got := short.retryAfter(errors.New("x")); got != 10*time.Minute {
		t.Errorf("failure with a short interval: want the interval, got %v", got)
	}
}

func TestScheduledRun(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := &fakeStore{}
	s := NewScheduler(store, Config{Dir: dir, Interval: time.Hour, Keep: 2})

	if st := s.Status(); st.Status != "pending" || st.Degraded() {
		t.Errorf("before any run: want pending, got %+v", st)
	}
	for range 3 {
		if err := s.runScheduled(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	}
	st := s.Status()
	if st.Status != "ok" || st.LastSuccess == nil || st.LastAttempt == nil || filepath.Base(st.LastPath) != "engram-20261103T030000Z.duckdb" {
		t.Errorf("after success: %+v", st)
	}
	if got := names(t, dir, "engram-"); len(got) != 2 {
		t.Errorf("keep=2: want 2 snapshots left, got %v", got)
	}
	lastGood := *st.LastSuccess

	store.fail = errors.New("disk full")
	s.runScheduled(ctx)
	s.runScheduled(ctx)
	st = s.Status()
	if st.Status != "failed" || st.Error != "disk full" || st.ConsecutiveFailures != 2 || !st.Degraded() ||
		st.LastSuccess == nil || !st.LastSuccess.Equal(lastGood) {
		t.Errorf("after two failures (last success must stay %v): %+v", lastGood, st)
	}

	store.fail = nil
	s.runScheduled(ctx)
	if st = s.Status(); st.Status != "ok" || st.ConsecutiveFailures != 0 || st.Error != "" {
		t.Errorf("after recovery: %+v", st)
	}
}

// TestShutdownIsNotABackupFailure: a run cut short by shutdown is not recorded.
func TestShutdownIsNotABackupFailure(t *testing.T) {
	s := NewScheduler(&fakeStore{}, Config{Dir: t.TempDir(), Interval: time.Hour, Keep: 2})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.runScheduled(ctx); err == nil {
		t.Fatal("want the cancellation error")
	}
	if st := s.Status(); st.Status != "pending" || st.LastAttempt != nil || st.ConsecutiveFailures != 0 {
		t.Errorf("a cancelled run must not be recorded: %+v", st)
	}
}

// TestManualRun: manual snapshots have their own retention and do not touch
// the scheduled history or the status.
func TestManualRun(t *testing.T) {
	dir := t.TempDir()
	scheduled := []string{"engram-20261001T030000Z.duckdb", "engram-20261002T030000Z.duckdb", "engram-20261003T030000Z.duckdb"}
	for _, n := range scheduled {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	store := &fakeStore{}
	s := NewScheduler(store, Config{Dir: dir, Interval: time.Hour, Keep: 2})
	for range 3 {
		if _, err := s.RunNow(context.Background()); err != nil {
			t.Fatalf("manual run: %v", err)
		}
	}
	if got := names(t, dir, "engram-manual-"); len(got) != 2 {
		t.Errorf("keep=2 manual: want 2 manual snapshots, got %v", got)
	}
	for _, n := range scheduled {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("manual runs pruned scheduled snapshot %s", n)
		}
	}
	if st := s.Status(); st.Status != "pending" || st.LastAttempt != nil {
		t.Errorf("manual runs must not change the scheduled status: %+v", st)
	}
	store.fail = errors.New("disk full")
	if _, err := s.RunNow(context.Background()); err == nil || s.Status().Degraded() {
		t.Errorf("a failed manual run returns its error and leaves status alone: err=%v status=%+v", err, s.Status())
	}
}

func TestRunsRefuseOverlap(t *testing.T) {
	store := &fakeStore{block: make(chan struct{})}
	s := NewScheduler(store, Config{Dir: t.TempDir(), Interval: time.Hour, Keep: 2})
	done := make(chan struct{})
	go func() { s.runScheduled(context.Background()); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	for !s.Status().Running { // wait until the first run holds the lock
		if time.Now().After(deadline) {
			t.Fatal("first run never started")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := s.RunNow(context.Background()); !errors.Is(err, ErrRunning) {
		t.Errorf("manual run during a scheduled one: want ErrRunning, got %v", err)
	}
	if err := s.runScheduled(context.Background()); !errors.Is(err, ErrRunning) {
		t.Errorf("second scheduled run: want ErrRunning, got %v", err)
	}
	close(store.block)
	<-done
	if s.Status().Running {
		t.Error("running must clear when the run ends")
	}
}

// TestStart: the first run waits for one interval after the newest scheduled
// snapshot on disk, then runs every interval; Start also clears crash
// leftovers and reports the snapshot on disk as the last success.
func TestStart(t *testing.T) {
	dir := t.TempDir()
	fresh := "engram-" + time.Now().UTC().Format("20060102T150405Z") + ".duckdb"
	leftover := "engram-20261101T030000Z.duckdb.partial"
	for _, n := range []string{fresh, leftover} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o600)
	}
	store := &fakeStore{}
	s := NewScheduler(store, Config{Dir: dir, Interval: 1500 * time.Millisecond, Keep: 10})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)

	if _, err := os.Stat(filepath.Join(dir, leftover)); !os.IsNotExist(err) {
		t.Errorf("Start must remove %s", leftover)
	}
	if st := s.Status(); st.Status != "ok" || filepath.Base(st.LastPath) != fresh {
		t.Errorf("status must come from the snapshot on disk: %+v", st)
	}
	time.Sleep(300 * time.Millisecond)
	if n := store.runs(); n != 0 {
		t.Errorf("recent snapshot on disk: want no run yet, got %d", n)
	}
	deadline := time.Now().Add(6 * time.Second)
	for store.runs() < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := store.runs(); n < 2 {
		t.Errorf("want two scheduled runs, got %d", n)
	}
}

// TestStale: no successful scheduled snapshot for two intervals is degraded,
// whether runs fail, hang or never start.
func TestStale(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)
	clock := t0
	s := NewScheduler(&fakeStore{}, Config{Dir: t.TempDir(), Interval: 24 * time.Hour, Keep: 2})
	s.now = func() time.Time { return clock }
	s.since = t0

	clock = t0.Add(47 * time.Hour)
	if st := s.Status(); st.Degraded() {
		t.Errorf("47h with a 24h interval is not stale yet: %+v", st)
	}
	clock = t0.Add(49 * time.Hour)
	if st := s.Status(); st.Status != "stale" || !st.Degraded() {
		t.Errorf("49h without a success: want stale, got %+v", st)
	}
	s.runScheduled(context.Background())
	if st := s.Status(); st.Status != "ok" {
		t.Errorf("after a success: want ok, got %+v", st)
	}
}
