// Package backup takes periodic snapshots of the live database into a
// directory that an external tool (Syncthing, rsync, a NAS job) copies off
// the host. Point it at a local directory: Engram does not copy snapshots
// anywhere else itself.
package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/oscillatelabsllc/engram/internal/db"
)

const (
	defaultInterval = 24 * time.Hour
	defaultKeep     = 7
	// a failed scheduled snapshot is retried sooner than a full interval
	maxRetryDelay = time.Hour
	// a scheduled run blocked by a manual one tries again after this
	busyRetryDelay = time.Minute
	// no successful scheduled snapshot for this many intervals reads as stale
	staleIntervals = 2
)

// ErrRunning is returned while another snapshot is in progress.
var ErrRunning = errors.New("a snapshot is already running")

// Snapshotter is the store capability the scheduler needs.
type Snapshotter interface {
	Snapshot(ctx context.Context, dir string, kind db.SnapshotKind) (string, error)
}

// Config is the snapshot schedule. A zero Dir means snapshots are disabled.
type Config struct {
	Dir      string
	Interval time.Duration
	Keep     int
}

// ConfigFromEnv reads ENGRAM_SNAPSHOT_DIR, ENGRAM_SNAPSHOT_INTERVAL (default
// 24h) and ENGRAM_SNAPSHOT_KEEP (default 7). An interval or keep that does not
// parse is an error, not a default: a mistyped retention must not silently
// keep something else. The directory itself is checked by the first snapshot.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{Dir: getenv("ENGRAM_SNAPSHOT_DIR"), Interval: defaultInterval, Keep: defaultKeep}
	if v := getenv("ENGRAM_SNAPSHOT_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			return Config{}, fmt.Errorf("ENGRAM_SNAPSHOT_INTERVAL %q: want a duration of at least 1m, such as 24h", v)
		}
		cfg.Interval = d
	}
	if v := getenv("ENGRAM_SNAPSHOT_KEEP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Config{}, fmt.Errorf("ENGRAM_SNAPSHOT_KEEP %q: want a whole number of at least 1", v)
		}
		cfg.Keep = n
	}
	return cfg, nil
}

// Status describes scheduled snapshots, shaped for status responses.
// Manual snapshots report their result to the caller only.
type Status struct {
	Status              string     `json:"status"` // "ok" | "failed" | "stale" | "pending"
	Running             bool       `json:"running,omitempty"`
	Dir                 string     `json:"dir"`
	Interval            string     `json:"interval"`
	Keep                int        `json:"keep"`
	LastSuccess         *time.Time `json:"last_success,omitempty"`
	LastPath            string     `json:"last_path,omitempty"`
	LastAttempt         *time.Time `json:"last_attempt,omitempty"`
	Error               string     `json:"error,omitempty"`
	PruneError          string     `json:"prune_error,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures,omitempty"`
}

// Degraded is true when backups need attention: the last scheduled snapshot
// failed, or none has succeeded for staleIntervals intervals.
func (s Status) Degraded() bool {
	return s.Status == "failed" || s.Status == "stale"
}

// Scheduler takes a scheduled snapshot each interval and prunes to Keep.
type Scheduler struct {
	store Snapshotter
	cfg   Config
	now   func() time.Time

	running sync.Mutex // held for the duration of one snapshot of either kind
	mu      sync.Mutex
	status  Status
	since   time.Time // Start time; the stale clock runs from here until a success
}

// NewScheduler creates a scheduler for an enabled config (Dir set).
func NewScheduler(store Snapshotter, cfg Config) *Scheduler {
	return &Scheduler{store: store, cfg: cfg, now: time.Now, status: Status{
		Status: "pending", Dir: cfg.Dir, Interval: cfg.Interval.String(), Keep: cfg.Keep,
	}}
}

// nextDue is when the next scheduled snapshot should run at startup: one
// interval after the newest scheduled snapshot on disk, or now if there is
// none. Counting from the disk, not from process start, means restarts
// cannot postpone a snapshot forever, and a crash loop cannot take more than
// one per interval.
func nextDue(latest time.Time, ok bool, interval time.Duration, now time.Time) time.Time {
	if !ok {
		return now
	}
	if due := latest.Add(interval); due.After(now) {
		return due
	}
	return now
}

// retryAfter is the delay before the next scheduled run, given this run's outcome.
func (s *Scheduler) retryAfter(err error) time.Duration {
	switch {
	case errors.Is(err, ErrRunning):
		return busyRetryDelay
	case err != nil:
		return min(s.cfg.Interval, maxRetryDelay)
	default:
		return s.cfg.Interval
	}
}

// Start clears leftovers of a crashed run, reads the last scheduled snapshot
// from disk, and runs the schedule in the background until ctx is cancelled.
func (s *Scheduler) Start(ctx context.Context) {
	if removed, err := db.RemovePartials(s.cfg.Dir); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: removing unfinished snapshots: %v\n", err)
	} else if len(removed) > 0 {
		fmt.Fprintf(os.Stderr, "Removed %d unfinished snapshot file(s) from an interrupted run\n", len(removed))
	}
	path, latest, ok, err := db.LatestSnapshot(s.cfg.Dir, db.Scheduled)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: snapshot dir unreadable, snapshotting now: %v\n", err)
	}
	s.mu.Lock()
	s.since = s.now()
	if ok {
		s.status.Status, s.status.LastSuccess, s.status.LastPath = "ok", &latest, path
	}
	s.mu.Unlock()

	go func() {
		due := nextDue(latest, ok, s.cfg.Interval, s.now())
		for {
			timer := time.NewTimer(time.Until(due))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			due = s.now().Add(s.retryAfter(s.runScheduled(ctx)))
		}
	}()
}

// runScheduled takes one scheduled snapshot, prunes, and records the outcome.
func (s *Scheduler) runScheduled(ctx context.Context) error {
	if !s.running.TryLock() {
		return ErrRunning
	}
	defer s.running.Unlock()
	s.setRunning(true)
	defer s.setRunning(false)

	started := s.now()
	path, err := s.store.Snapshot(ctx, s.cfg.Dir, db.Scheduled)
	if err != nil && ctx.Err() != nil {
		return err // shutdown, not a backup failure
	}
	var pruneErr error
	if err == nil {
		_, pruneErr = db.PruneSnapshots(s.cfg.Dir, db.Scheduled, s.cfg.Keep)
	}
	s.record(started, path, err, pruneErr)
	logOutcome("Scheduled", path, started, err, pruneErr)
	return err
}

// RunNow takes one manual snapshot (for example before an upgrade) and prunes
// manual snapshots to Keep. Scheduled snapshots and the status are untouched.
func (s *Scheduler) RunNow(ctx context.Context) (string, error) {
	if !s.running.TryLock() {
		return "", ErrRunning
	}
	defer s.running.Unlock()

	started := s.now()
	path, err := s.store.Snapshot(ctx, s.cfg.Dir, db.Manual)
	var pruneErr error
	if err == nil {
		_, pruneErr = db.PruneSnapshots(s.cfg.Dir, db.Manual, s.cfg.Keep)
	}
	logOutcome("Manual", path, started, err, pruneErr)
	return path, err
}

func logOutcome(kind, path string, started time.Time, err, pruneErr error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %s database snapshot failed: %v\n", kind, err)
		return
	}
	fmt.Fprintf(os.Stderr, "%s database snapshot written to %s in %s\n", kind, path, time.Since(started).Round(time.Millisecond))
	if pruneErr != nil {
		fmt.Fprintf(os.Stderr, "ERROR: pruning old snapshots: %v\n", pruneErr)
	}
}

func (s *Scheduler) setRunning(running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Running = running
}

func (s *Scheduler) record(at time.Time, path string, err, pruneErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.LastAttempt = &at
	if err != nil {
		s.status.Status = "failed"
		s.status.Error = err.Error()
		s.status.ConsecutiveFailures++
		return
	}
	s.status.LastPath = path
	s.status.LastSuccess = &at
	s.status.Status, s.status.Error, s.status.ConsecutiveFailures = "ok", "", 0
	s.status.PruneError = ""
	if pruneErr != nil {
		s.status.PruneError = pruneErr.Error()
	}
}

// Status returns the scheduled-snapshot state, marked stale when no
// scheduled snapshot has succeeded for staleIntervals intervals.
func (s *Scheduler) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	since := s.since
	if st.LastSuccess != nil {
		since = *st.LastSuccess
	}
	if st.Status != "failed" && !since.IsZero() && s.now().Sub(since) > staleIntervals*s.cfg.Interval {
		st.Status = "stale"
		st.Error = fmt.Sprintf("no successful snapshot since %s", since.UTC().Format(time.RFC3339))
	}
	return st
}
