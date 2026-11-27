package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oscillatelabsllc/engram/internal/backup"
)

// stubSnapshots reports a fixed status and records how RunNow was called.
type stubSnapshots struct {
	status backup.Status
	err    error
	ctxErr error // ctx.Err() seen by RunNow
}

func (s *stubSnapshots) Status() backup.Status { return s.status }
func (s *stubSnapshots) RunNow(ctx context.Context) (string, error) {
	s.ctxErr = ctx.Err()
	return "/snap/engram-manual-x.duckdb", s.err
}

func call(t *testing.T, s *Server, req *http.Request) (int, map[string]interface{}) {
	t.Helper()
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	var body map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("%s %s: decode: %v", req.Method, req.URL.Path, err)
	}
	return w.Code, body
}

func get(t *testing.T, s *Server, path string) (int, map[string]interface{}) {
	return call(t, s, httptest.NewRequest("GET", path, nil))
}

func post(t *testing.T, s *Server, path string) (int, map[string]interface{}) {
	return call(t, s, httptest.NewRequest("POST", path, nil))
}

func snapshotStatus(body map[string]interface{}) string {
	snap, _ := body["snapshot"].(map[string]interface{})
	status, _ := snap["status"].(string)
	return status
}

// TestManualSnapshotEndpoint drives the real store through the scheduler: the
// endpoint writes a manual snapshot file and leaves the scheduled status alone.
func TestManualSnapshotEndpoint(t *testing.T) {
	s := setupTestServer(t)
	for _, method := range []string{"POST", "GET"} {
		if code, _ := call(t, s, httptest.NewRequest(method, "/api/v1/admin/snapshot", nil)); code != http.StatusNotFound {
			t.Errorf("disabled %s: want 404, got %d", method, code)
		}
	}

	dir := filepath.Join(t.TempDir(), "snapshots")
	s.SetSnapshots(backup.NewScheduler(s.store, backup.Config{Dir: dir, Interval: time.Hour, Keep: 3}))
	code, body := post(t, s, "/api/v1/admin/snapshot")
	if code != http.StatusOK {
		t.Fatalf("snapshot: want 200, got %d: %v", code, body)
	}
	path, _ := body["path"].(string)
	if info, err := os.Stat(path); err != nil || info.Size() == 0 || filepath.Dir(path) != dir ||
		!strings.HasPrefix(filepath.Base(path), "engram-manual-") {
		t.Errorf("manual snapshot file %q: %v", path, err)
	}
	_, status := get(t, s, "/api/v1/status")
	if status["status"] != "operational" || snapshotStatus(status) != "pending" {
		t.Errorf("a manual snapshot must not change the scheduled status: %v", status)
	}
}

func TestSnapshotStatusReporting(t *testing.T) {
	s := setupTestServer(t)
	for _, c := range []struct{ status, want string }{
		{"ok", "operational"}, {"pending", "operational"}, {"failed", "degraded"}, {"stale", "degraded"},
	} {
		s.SetSnapshots(&stubSnapshots{status: backup.Status{Status: c.status}})
		if _, body := get(t, s, "/api/v1/status"); body["status"] != c.want || snapshotStatus(body) != c.status {
			t.Errorf("snapshot %s: want /status %s, got %v", c.status, c.want, body)
		}
		// /health is the liveness probe: it reports the snapshot but stays healthy
		if _, body := get(t, s, "/health"); body["status"] != "healthy" || snapshotStatus(body) != c.status {
			t.Errorf("snapshot %s: /health got %v", c.status, body)
		}
		if _, body := get(t, s, "/api/v1/admin/snapshot"); snapshotStatus(body) != c.status {
			t.Errorf("snapshot %s: GET /admin/snapshot got %v", c.status, body)
		}
	}
}

func TestManualSnapshotErrors(t *testing.T) {
	s := setupTestServer(t)
	s.SetSnapshots(&stubSnapshots{err: errors.New("disk full")})
	if code, body := post(t, s, "/api/v1/admin/snapshot"); code != http.StatusInternalServerError || body["error"] != "disk full" {
		t.Errorf("failed snapshot: want 500 disk full, got %d %v", code, body)
	}
	s.SetSnapshots(&stubSnapshots{err: backup.ErrRunning})
	if code, _ := post(t, s, "/api/v1/admin/snapshot"); code != http.StatusConflict {
		t.Errorf("snapshot already running: want 409, got %d", code)
	}
}

// TestManualSnapshotOutlivesTheClient: a client that hangs up must not abort
// the copy.
func TestManualSnapshotOutlivesTheClient(t *testing.T) {
	s := setupTestServer(t)
	stub := &stubSnapshots{}
	s.SetSnapshots(stub)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	call(t, s, httptest.NewRequest("POST", "/api/v1/admin/snapshot", nil).WithContext(ctx))
	if stub.ctxErr != nil {
		t.Errorf("RunNow got a cancelled context: %v", stub.ctxErr)
	}
}
