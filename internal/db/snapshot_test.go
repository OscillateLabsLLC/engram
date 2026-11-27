package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oscillatelabsllc/engram/internal/models"
)

func touch(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestSnapshot: a snapshot is a complete, separately openable copy of the live
// database, written without stopping the store, and nothing but the finished
// file is left behind.
func TestSnapshot(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	defer store.Close()

	kept := &models.Episode{Content: "snapshot keeps this", Source: "test", Tags: []string{"backup"},
		Embedding: makeEmbedding(0.5), EmbeddingModel: "test-model"}
	if err := store.InsertEpisode(ctx, kept); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// build the FTS index, so the copy also has to carry its schema
	if _, err := store.Search(ctx, models.SearchParams{Query: "snapshot", SearchMode: "keyword", MaxResults: 5}); err != nil {
		t.Fatalf("keyword search: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "snapshots")
	path, err := store.Snapshot(ctx, dir, Scheduled)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	t.Run("only the finished snapshot is in the directory", func(t *testing.T) {
		names := dirNames(t, dir)
		if len(names) != 1 || names[0] != filepath.Base(path) || !snapshotNames[Scheduled].MatchString(names[0]) {
			t.Errorf("want one engram-<UTC time>.duckdb, got %v", names)
		}
	})

	t.Run("the live store still writes", func(t *testing.T) {
		if err := store.InsertEpisode(ctx, &models.Episode{Content: "after the snapshot", Source: "test"}); err != nil {
			t.Errorf("insert after snapshot: %v", err)
		}
	})

	t.Run("the snapshot opens as a store with the episode intact", func(t *testing.T) {
		snap, err := NewStore(path)
		if err != nil {
			t.Fatalf("open snapshot: %v", err)
		}
		defer snap.Close()
		count, err := snap.CountEpisodes(ctx)
		if err != nil || count != 1 {
			t.Fatalf("want 1 episode in the snapshot, got %d (%v)", count, err)
		}
		got, err := snap.GetEpisode(ctx, kept.ID)
		if err != nil {
			t.Fatalf("get episode: %v", err)
		}
		if got.Content != kept.Content || len(got.Tags) != 1 || got.Tags[0] != "backup" {
			t.Errorf("snapshot episode differs: %+v", got)
		}
		// GetEpisode does not return embeddings, so read them from the table
		var dims int
		var first float32
		var model string
		if err := snap.db.QueryRowContext(ctx,
			"SELECT len(embedding), embedding[1], embedding_model FROM episodes WHERE id = ?", kept.ID,
		).Scan(&dims, &first, &model); err != nil {
			t.Fatalf("read snapshot embedding: %v", err)
		}
		if dims != 768 || first != 0.5 || model != "test-model" {
			t.Errorf("snapshot embedding: %d dims, first %v, model %q", dims, first, model)
		}
	})

	t.Run("a manual snapshot gets its own name", func(t *testing.T) {
		manual, err := store.Snapshot(ctx, dir, Manual)
		if err != nil || !snapshotNames[Manual].MatchString(filepath.Base(manual)) {
			t.Errorf("manual snapshot: %q (%v)", manual, err)
		}
	})
}

// TestSnapshotCopyFailure: when COPY fails, Snapshot reports the error and no
// file is left under a snapshot name. A database already at the .partial
// path makes COPY fail ("episodes already exists"); one is seeded for each of
// the next few seconds, because the name carries the current second.
func TestSnapshotCopyFailure(t *testing.T) {
	ctx := context.Background()
	store := setupTestStore(t)
	defer store.Close()
	dir := t.TempDir()

	now := time.Now()
	for i := range 3 {
		seed, err := NewStore(filepath.Join(dir, snapshotName(Scheduled, now.Add(time.Duration(i)*time.Second))+partialSuffix))
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
		seed.Close()
	}

	path, err := store.Snapshot(ctx, dir, Scheduled)
	if err == nil || !strings.Contains(err.Error(), "snapshot copy") {
		t.Fatalf("want a copy error, got path=%q err=%v", path, err)
	}
	if _, _, ok, _ := LatestSnapshot(dir, Scheduled); ok {
		t.Errorf("a failed copy left a finished snapshot: %v", dirNames(t, dir))
	}
	var partials int
	for _, n := range dirNames(t, dir) {
		if strings.HasSuffix(n, ".wal") {
			t.Errorf("WAL left behind: %s", n)
		}
		if strings.HasSuffix(n, partialSuffix) {
			partials++
		}
	}
	if partials != 2 {
		t.Errorf("the failed run's .partial must be removed (2 seeds left), got %v", dirNames(t, dir))
	}
}

// TestSnapshotWaitsForFTSRebuild: COPY is not consistent against the FTS
// rebuild's DDL, so a snapshot holds the FTS lock.
func TestSnapshotWaitsForFTSRebuild(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	store.ftsMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := store.Snapshot(context.Background(), t.TempDir(), Scheduled)
		done <- err
	}()
	select {
	case err := <-done:
		store.ftsMu.Unlock()
		t.Fatalf("snapshot ran during an FTS rebuild (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	store.ftsMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("snapshot after the rebuild: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("snapshot did not finish after the FTS lock was released")
	}
}

// TestSnapshotClearsStaleAlias: an attached database outlives its connection,
// so an alias left by an earlier failure must not block the next snapshot.
func TestSnapshotClearsStaleAlias(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	if _, err := store.db.Exec(fmt.Sprintf("ATTACH '%s' AS %s", filepath.Join(t.TempDir(), "left.duckdb"), snapshotAlias)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Snapshot(context.Background(), t.TempDir(), Scheduled); err != nil {
		t.Errorf("snapshot with a leftover alias: %v", err)
	}
}

// TestPruneSnapshots: retention removes the oldest snapshots of one kind by
// name (the name is the UTC time) and nothing else in the directory.
func TestPruneSnapshots(t *testing.T) {
	dir := t.TempDir()
	files := []string{
		"engram-20261120T030000Z.duckdb",
		"engram-20261124T030000Z.duckdb",
		"engram-20261122T030000Z.duckdb",
		"engram-20261126T030000Z.duckdb",
		"engram-manual-20261101T030000Z.duckdb", // another kind: its own retention
		"engram-20261119T030000Z.duckdb.partial",
		"xengram-20261101T030000Z.duckdb",
		"notes.txt",
	}
	touch(t, dir, files...)
	if err := os.Mkdir(filepath.Join(dir, "engram-20261101T030000Z.duckdb"), 0o755); err != nil {
		t.Fatal(err) // a directory with a snapshot name is not a snapshot
	}

	removed, err := PruneSnapshots(dir, Scheduled, 2)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if len(removed) != 2 {
		t.Errorf("want 2 removed, got %v", removed)
	}
	for _, f := range append(files, "engram-20261101T030000Z.duckdb") {
		_, err := os.Stat(filepath.Join(dir, f))
		gone := os.IsNotExist(err)
		wantGone := f == "engram-20261120T030000Z.duckdb" || f == "engram-20261122T030000Z.duckdb"
		if gone != wantGone {
			t.Errorf("%s: gone=%v, want gone=%v", f, gone, wantGone)
		}
	}

	if _, err := PruneSnapshots(dir, Scheduled, 0); err == nil {
		t.Error("keep=0 would delete every snapshot; want an error")
	}
}

// TestPruneContinuesPastErrors: one file that cannot be removed must not stop
// the rest from being pruned.
func TestPruneContinuesPastErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	dir := t.TempDir()
	touch(t, dir, "engram-20261120T030000Z.duckdb", "engram-20261121T030000Z.duckdb", "engram-20261122T030000Z.duckdb")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)

	_, err := PruneSnapshots(dir, Scheduled, 1)
	if err == nil || !strings.Contains(err.Error(), "20261120") || !strings.Contains(err.Error(), "20261121") {
		t.Errorf("want errors for both old snapshots, got %v", err)
	}
}

// TestLatestSnapshot: the schedule counts from the newest finished snapshot
// of its kind, so .partial files, other kinds and other names do not count.
func TestLatestSnapshot(t *testing.T) {
	dir := t.TempDir()
	if _, _, ok, err := LatestSnapshot(filepath.Join(dir, "missing"), Scheduled); ok || err != nil {
		t.Errorf("missing dir: want none and no error, got ok=%v err=%v", ok, err)
	}
	touch(t, dir, "engram-20261124T030000Z.duckdb", "engram-20261125T030000Z.duckdb",
		"engram-20261126T030000Z.duckdb.partial", "engram-manual-20261127T030000Z.duckdb", "engram-latest.duckdb")
	path, got, ok, err := LatestSnapshot(dir, Scheduled)
	want := time.Date(2026, 11, 25, 3, 0, 0, 0, time.UTC)
	if err != nil || !ok || !got.Equal(want) || filepath.Base(path) != "engram-20261125T030000Z.duckdb" {
		t.Errorf("want %v, got %v %q ok=%v err=%v", want, got, path, ok, err)
	}
	if name := snapshotName(Scheduled, time.Date(2026, 11, 25, 9, 0, 0, 0, time.FixedZone("CST", -6*3600))); name != "engram-20261125T150000Z.duckdb" {
		t.Errorf("names must carry UTC time, got %s", name)
	}
}

// TestRemovePartials: crash leftovers of either kind go; snapshots stay.
func TestRemovePartials(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir, "engram-20261120T030000Z.duckdb.partial", "engram-20261120T030000Z.duckdb.partial.wal",
		"engram-manual-20261121T030000Z.duckdb.partial", "engram-20261122T030000Z.duckdb", "notes.partial")
	removed, err := RemovePartials(dir)
	if err != nil || len(removed) != 3 {
		t.Errorf("want 3 removed, got %v (%v)", removed, err)
	}
	if names := dirNames(t, dir); len(names) != 2 {
		t.Errorf("want the snapshot and notes.partial left, got %v", names)
	}
}
