package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/oscillatelabsllc/engram/internal/backup"
)

const snapshotsDisabled = "snapshots are disabled: set ENGRAM_SNAPSHOT_DIR"

// Snapshots runs and reports database snapshots (see internal/backup)
type Snapshots interface {
	Status() backup.Status
	RunNow(ctx context.Context) (string, error)
}

// SetSnapshots attaches the snapshot scheduler. Without it, snapshots are
// disabled: /health and /status omit them and the admin endpoint says so.
func (s *Server) SetSnapshots(sn Snapshots) {
	s.snapshots = sn
}

// handleRunSnapshot takes a manual snapshot now, for example before an
// upgrade. The result is in the response; the scheduled-backup status does
// not change.
func (s *Server) handleRunSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.snapshots == nil {
		errorResponse(w, http.StatusNotFound, snapshotsDisabled)
		return
	}
	// a client that hangs up must not abort a copy that is half written
	path, err := s.snapshots.RunNow(context.WithoutCancel(r.Context()))
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, backup.ErrRunning) {
			code = http.StatusConflict
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}
	successResponse(w, map[string]interface{}{"success": true, "path": path})
}

// handleGetSnapshot reports the scheduled snapshots.
func (s *Server) handleGetSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.snapshots == nil {
		errorResponse(w, http.StatusNotFound, snapshotsDisabled)
		return
	}
	successResponse(w, map[string]interface{}{"snapshot": s.snapshots.Status()})
}
