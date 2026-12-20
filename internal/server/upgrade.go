package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"harness/internal/engine"
	"harness/internal/upgrade"
)

type UpgradeStatus struct {
	Version     string   `json:"version"`
	Build       string   `json:"build_id"`
	Boot        string   `json:"boot_id"`
	DiskVersion string   `json:"disk_version"`
	DiskBuild   string   `json:"disk_build_id"`
	Newer       bool     `json:"disk_newer"`
	Phase       string   `json:"upgrade_state"`
	Active      int      `json:"active_turns"`
	Actors      []string `json:"actors"`
	Error       string   `json:"upgrade_error,omitempty"`
}

type updater struct {
	mu      sync.Mutex
	status  UpgradeStatus
	path    string
	restart chan struct{}
	changed chan struct{}
}

func (s *Server) Restart() <-chan struct{} { return s.up.restart }

func (s *Server) upgradeStatus(ctx context.Context) UpgradeStatus {
	u := &s.up
	u.mu.Lock()
	st := u.status
	u.mu.Unlock()
	if u.path != "" {
		st.DiskBuild, _ = upgrade.BuildID(u.path)
		st.Newer = st.DiskBuild != "" && st.DiskBuild != st.Build
		if st.Newer {
			st.DiskVersion, _ = upgrade.Version(ctx, u.path)
		} else if st.DiskBuild != "" {
			st.DiskVersion = st.Version
		}
	}
	st.Actors = s.eng.ActiveTurns()
	st.Active = len(st.Actors)
	return st
}

func (s *Server) checkUpgrade(w http.ResponseWriter, r *http.Request) {
	st := s.upgradeStatus(r.Context())
	rel, err := upgrade.CheckLatestRelease(r.Context(), "", "", st.Version)
	if err != nil {
		st.Error = err.Error()
	}
	writeJSON(w, 200, struct {
		UpgradeStatus
		upgrade.Release
	}{st, rel})
}

func (u *updater) publishLocked(phase, msg string) {
	u.status.Phase = phase
	u.status.Error = msg
	close(u.changed)
	u.changed = make(chan struct{})
}

func (s *Server) startUpgrade(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode, Tag string
		Force     bool
	}
	if err := decodeJSONBody(w, r, &req, false); err != nil || req.Mode != "disk" && req.Mode != "github" {
		writeJSONError(w, 400, "invalid upgrade request")
		return
	}
	u := &s.up
	u.mu.Lock()
	if u.path == "" {
		u.mu.Unlock()
		writeJSONError(w, 503, "upgrade disabled")
		return
	}
	if u.status.Phase != "idle" {
		force := req.Force && u.status.Phase == "draining"
		u.mu.Unlock()
		if force {
			s.eng.BeginDrain(true)
			writeJSON(w, 202, true)
		} else {
			writeJSONError(w, 409, "upgrade in progress")
		}
		return
	}
	u.publishLocked("downloading", "")
	u.mu.Unlock()
	writeJSON(w, 202, true)
	go func() {
		var err error
		if req.Mode == "github" {
			err = upgrade.DownloadAndStageRelease(s.bgCtx, upgrade.Options{TargetPath: u.path, Tag: req.Tag})
		} else {
			_, err = upgrade.Version(s.bgCtx, u.path)
		}
		u.mu.Lock()
		if err != nil {
			u.publishLocked("idle", err.Error())
			u.mu.Unlock()
			return
		}
		s.eng.BeginDrain(req.Force)
		u.publishLocked("draining", "")
		u.mu.Unlock()
		done := make(chan error, 1)
		go func() { done <- s.eng.WaitDrained(s.bgCtx) }()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				u.mu.Lock()
				u.publishLocked("draining", "")
				u.mu.Unlock()
			case err = <-done:
				u.mu.Lock()
				defer u.mu.Unlock()
				if err != nil {
					u.publishLocked("draining", err.Error())
					return
				}
				u.publishLocked("restarting", "")
				close(u.restart)
				return
			}
		}
	}()
}

func (s *Server) guardDrain(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && (r.URL.Path == "/api/runs" || strings.HasSuffix(r.URL.Path, "/messages") || strings.HasSuffix(r.URL.Path, "/resume") || strings.HasSuffix(r.URL.Path, "/promote")) {
			if s.eng.Draining() {
				writeJSONError(w, 503, engine.ErrDraining.Error())
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) initUpgrade(o Options) error {
	u := &s.up
	u.path = o.Executable
	u.changed = make(chan struct{})
	u.restart = make(chan struct{})
	u.status = UpgradeStatus{Version: o.Version, Phase: "idle", Boot: fmt.Sprint(time.Now().UnixNano())}
	if u.path == "" {
		return nil
	}
	var err error
	u.status.Build, err = upgrade.BuildID(u.path)
	if err != nil {
		return err
	}
	if o.Hot {
		path := filepath.Join(s.eng.Store().StateDir(), "session.token")
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		// Discard partial or malformed handoffs and require a fresh login.
		var restored map[string]time.Time
		if json.Unmarshal(b, &restored) == nil && restored != nil {
			s.sessions = restored
		}
		return os.Remove(path)
	}
	return nil
}

func (s *Server) SaveSessions() error {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	dir := s.eng.Store().StateDir()
	f, err := os.CreateTemp(dir, ".sessions-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = json.NewEncoder(f).Encode(s.sessions); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "session.token"))
}
