package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// SnapshotKind separates scheduled snapshots from manual ones. Each kind has
// its own names and its own retention, so manual snapshots never rotate out
// the scheduled history.
type SnapshotKind string

const (
	Scheduled SnapshotKind = "engram-"
	Manual    SnapshotKind = "engram-manual-"
)

const (
	snapshotAlias  = "engram_snapshot"
	partialSuffix  = ".partial"
	snapshotLayout = "20060102T150405Z"
	snapshotExt    = ".duckdb"
)

// snapshotNames matches finished snapshots of each kind; the name sorts by time.
var snapshotNames = map[SnapshotKind]*regexp.Regexp{
	Scheduled: regexp.MustCompile(`^engram-\d{8}T\d{6}Z\.duckdb$`),
	Manual:    regexp.MustCompile(`^engram-manual-\d{8}T\d{6}Z\.duckdb$`),
}

// partialFile matches the in-progress files of either kind.
var partialFile = regexp.MustCompile(`^engram-(manual-)?\d{8}T\d{6}Z\.duckdb\.partial(\.wal)?$`)

func snapshotName(kind SnapshotKind, t time.Time) string {
	return string(kind) + t.UTC().Format(snapshotLayout) + snapshotExt
}

func snapshotTime(kind SnapshotKind, name string) (time.Time, error) {
	return time.Parse(snapshotLayout, strings.TrimSuffix(strings.TrimPrefix(name, string(kind)), snapshotExt))
}

// Snapshot writes a consistent copy of the live database to
// dir/<kind><UTC time>.duckdb and returns its path. It runs inside the
// serving process because a copy of the file taken from outside while Engram
// writes can be torn. The copy is written as <name>.partial and renamed when
// complete, so nothing half-written ever carries a snapshot name.
func (s *Store) Snapshot(ctx context.Context, dir string, kind SnapshotKind) (string, error) {
	if snapshotNames[kind] == nil {
		return "", fmt.Errorf("unknown snapshot kind %q", kind)
	}
	// 0755 so a sync tool running as another user can read it; MkdirAll
	// creates missing parents with the same mode
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("snapshot dir: %w", err)
	}
	final := filepath.Join(dir, snapshotName(kind, time.Now()))
	partial := final + partialSuffix
	if _, err := os.Stat(final); err == nil {
		return "", fmt.Errorf("snapshot %s already exists", final)
	}

	if err := s.copyDatabaseTo(ctx, partial); err != nil {
		_ = os.Remove(partial)
		_ = os.Remove(partial + ".wal")
		return "", err
	}
	if err := os.Rename(partial, final); err != nil {
		_ = os.Remove(partial)
		return "", fmt.Errorf("snapshot rename: %w", err)
	}
	return final, nil
}

// copyDatabaseTo copies every schema, table and macro of the live database
// into a new DuckDB file at path. ATTACH, COPY and DETACH share one
// connection; DETACH checkpoints the new file, so it has no WAL.
func (s *Store) copyDatabaseTo(ctx context.Context, path string) error {
	// the FTS rebuild drops and recreates its schema in several steps, and
	// COPY is not consistent against that DDL
	s.ftsMu.Lock()
	defer s.ftsMu.Unlock()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("snapshot connection: %w", err)
	}
	defer conn.Close()

	var live string
	if err := conn.QueryRowContext(ctx, "SELECT current_database()").Scan(&live); err != nil {
		return fmt.Errorf("snapshot: current database: %w", err)
	}
	// an attached database is instance-wide and outlives the connection, so
	// an alias left by an earlier failure would block every later snapshot
	if _, err := conn.ExecContext(ctx, "DETACH DATABASE IF EXISTS "+snapshotAlias); err != nil {
		return fmt.Errorf("snapshot: clear alias: %w", err)
	}
	quoted := strings.ReplaceAll(path, "'", "''")
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH '%s' AS %s", quoted, snapshotAlias)); err != nil {
		return fmt.Errorf("snapshot attach: %w", err)
	}
	_, copyErr := conn.ExecContext(ctx, fmt.Sprintf(`COPY FROM DATABASE "%s" TO %s`,
		strings.ReplaceAll(live, `"`, `""`), snapshotAlias))
	// detach even when the copy failed, so the file is released before removal
	_, detachErr := conn.ExecContext(context.Background(), "DETACH "+snapshotAlias)
	if copyErr != nil {
		return fmt.Errorf("snapshot copy: %w", copyErr)
	}
	if detachErr != nil {
		return fmt.Errorf("snapshot detach: %w", detachErr)
	}
	return nil
}

// snapshotsIn returns the finished snapshots of kind in dir, oldest first.
// A missing dir has none.
func snapshotsIn(dir string, kind SnapshotKind) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("snapshot dir: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && snapshotNames[kind].MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// LatestSnapshot returns the path and time of the newest finished snapshot
// of kind in dir, read from its name. ok is false when there is none.
func LatestSnapshot(dir string, kind SnapshotKind) (path string, at time.Time, ok bool, err error) {
	names, err := snapshotsIn(dir, kind)
	if err != nil || len(names) == 0 {
		return "", time.Time{}, false, err
	}
	newest := names[len(names)-1]
	at, err = snapshotTime(kind, newest)
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("snapshot name %s: %w", newest, err)
	}
	return filepath.Join(dir, newest), at, true, nil
}

// PruneSnapshots deletes all but the newest keep snapshots of kind in dir and
// returns the removed paths. Other files are left alone. A file that cannot
// be removed does not stop the rest; the errors are joined.
func PruneSnapshots(dir string, kind SnapshotKind, keep int) ([]string, error) {
	if keep < 1 {
		return nil, errors.New("keep must be at least 1")
	}
	names, err := snapshotsIn(dir, kind)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, name := range names[:max(0, len(names)-keep)] {
		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil {
			errs = append(errs, fmt.Errorf("prune %s: %w", name, err))
			continue
		}
		removed = append(removed, path)
	}
	return removed, errors.Join(errs...)
}

// RemovePartials deletes the .partial files a crashed or killed snapshot left
// in dir. Call it only when no snapshot is running.
func RemovePartials(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("snapshot dir: %w", err)
	}
	var removed []string
	var errs []error
	for _, e := range entries {
		if !e.Type().IsRegular() || !partialFile.MatchString(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if err := os.Remove(path); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, path)
	}
	return removed, errors.Join(errs...)
}
