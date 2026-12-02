//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

type v2Cleanup struct {
	Placement string `json:"placement_id"`
	Operation string `json:"destroy_command_id"`
}
type v2CleanupRequest struct {
	socket  context.Context
	command v2Cleanup
	reply   func(string)
}
type v2CleanupResult struct {
	v2Cleanup
	Type       string `json:"type"`
	Generation int64  `json:"generation"`
	JournalID  string `json:"journal_id"`
	Outcome    string `json:"outcome"`
}

func (s *v2Supervisor) cleanup(ctx context.Context, c v2Cleanup) string {
	if s.ownsPlacement(c.Placement) || !s.journal.stoppedPlacement(c.Placement) {
		return "pending"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if e := s.journal.cleanWorkspace(ctx, c); e != nil {
		return "pending"
	}
	return "confirmed"
}
func (j *v2Journal) stoppedPlacement(p string) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	for _, e := range j.items {
		if e.Command.PlacementID == p && (!e.terminal() || e.Reports[len(e.Reports)-1].Event == "unknown") {
			return false
		}
	}
	return true
}
func (j *v2Journal) cleanWorkspace(ctx context.Context, c v2Cleanup) error {
	name := "destroy-" + c.Placement
	path := filepath.Join(j.root, name)
	data, e := os.ReadFile(path)
	if e == nil {
		if string(data) != c.Operation {
			return errors.New("cleanup identity conflict")
		}
		return nil
	}
	if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	for _, n := range []string{workspaceStagingName(c.Placement), c.Placement} {
		if e := ctx.Err(); e != nil {
			return e
		}
		if e = os.RemoveAll(filepath.Join(j.root, "workspaces", n)); e != nil {
			return e
		}
	}
	return j.write(name, func(f *os.File) error { _, e := f.WriteString(c.Operation); return e })
}
