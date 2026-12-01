//go:build linux || darwin

package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const v2JournalLimit = 128

var v2UUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var v2Signal = regexp.MustCompile(`^SIG[A-Z0-9]{1,16}$`)

type v2Command struct {
	ExecutionID string    `json:"execution_id"`
	CommandID   string    `json:"command_id"`
	PlacementID string    `json:"placement_id"`
	SpecHash    string    `json:"spec_hash"`
	SpecJSON    string    `json:"spec_json"`
	AdmitBefore time.Time `json:"admit_before"`
}

type v2Report struct {
	ExecutionID       string              `json:"execution_id"`
	CommandID         string              `json:"start_command_id"`
	PlacementID       string              `json:"placement_id"`
	SpecHash          string              `json:"spec_hash"`
	ReportID          string              `json:"report_id"`
	Revision          int                 `json:"revision"`
	Event             string              `json:"event"`
	StartedAt         *time.Time          `json:"started_at,omitempty"`
	FinishedAt        *time.Time          `json:"finished_at,omitempty"`
	ExitCode          *int                `json:"exit_code,omitempty"`
	StopCause         string              `json:"stop_cause,omitempty"`
	TerminatingSignal string              `json:"terminating_signal,omitempty"`
	Output            map[string]v2Stream `json:"output,omitempty"`
	Reason            string              `json:"reason,omitempty"`
}

type v2Entry struct {
	Command     v2Command         `json:"command"`
	ReceiptID   string            `json:"receipt_id,omitempty"`
	SpawnIntent bool              `json:"spawn_intent,omitempty"`
	Reports     []v2Report        `json:"reports"`
	Acked       int               `json:"acked_revision"`
	OutputSHA   map[string]string `json:"output_sha256,omitempty"`
	OutputDone  map[string]bool   `json:"output_done,omitempty"`
}

type v2Journal struct {
	id    string
	root  string
	lock  *os.File
	disk  sync.Mutex
	mu    sync.RWMutex // Held for in-memory publication, never for fsync.
	items map[string]v2Entry
	ready chan struct{}
}

func openV2Journal(store Store) (*v2Journal, error) {
	root := filepath.Join(store.Dir, "v2")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := v2SyncDir(store.Dir); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(root, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("v2 journal already in use")
	}
	j := &v2Journal{root: root, lock: lock, items: make(map[string]v2Entry), ready: make(chan struct{}, 1)}
	if err := j.load(); err != nil {
		lock.Close()
		return nil, err
	}
	if err := j.loadIdentity(); err != nil {
		lock.Close()
		return nil, err
	}
	if err := j.recover(); err != nil {
		lock.Close()
		return nil, err
	}
	return j, nil
}

func (j *v2Journal) load() error {
	files, err := os.ReadDir(j.root)
	if err != nil {
		return err
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		ref := strings.TrimSuffix(file.Name(), ".json")
		info, err := file.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > v2MaxFrame || !wssExecutionID.MatchString(ref) || len(j.items) >= v2JournalLimit {
			return errors.New("invalid v2 journal entry")
		}
		data, err := os.ReadFile(filepath.Join(j.root, file.Name()))
		if err != nil {
			return err
		}
		var entry v2Entry
		if json.Unmarshal(data, &entry) != nil || !entry.valid(ref) {
			return errors.New("invalid v2 journal evidence")
		}
		j.items[ref] = entry
	}
	return nil
}

func (j *v2Journal) loadIdentity() error {
	const name = "journal-id"
	data, err := os.ReadFile(filepath.Join(j.root, name))
	if err == nil {
		j.id = strings.TrimSuffix(string(data), "\n")
		if !v2UUID.MatchString(j.id) {
			return errors.New("invalid v2 journal identity")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range j.items {
		if entry.ReceiptID != "" {
			return errors.New("v2 journal identity missing for existing claims")
		}
	}
	// An empty or Stage 3 store may mint an identity. Rails will not transfer
	// any command already offered to a different or unidentified journal.
	j.id, err = v2NewID()
	if err != nil {
		return err
	}
	return j.write(name, func(file *os.File) error {
		_, err := file.WriteString(j.id + "\n")
		return err
	})
}

func (j *v2Journal) recover() error {
	for ref, entry := range j.items {
		// Stage 3 claims have no separate spawn-intent marker.
		if !entry.terminal() && (entry.ReceiptID == "" || entry.SpawnIntent) {
			if err := j.append(ref, v2Report{Event: "unknown", Reason: "agent_restarted"}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (entry v2Entry) terminal() bool {
	return len(entry.Reports) > 0 && entry.Reports[len(entry.Reports)-1].Event != "started"
}

func (entry v2Entry) waitingForGrant() bool {
	return entry.ReceiptID != "" && !entry.SpawnIntent && len(entry.Reports) == 0
}

func (entry v2Entry) valid(ref string) bool {
	if entry.Command.ExecutionID != ref || entry.Acked < 0 || entry.Acked > len(entry.Reports) || len(entry.Reports) > 2 {
		return false
	}
	if _, err := entry.Command.spec(); err != nil {
		return false
	}
	if entry.ReceiptID == "" && entry.SpawnIntent || entry.ReceiptID != "" && !v2UUID.MatchString(entry.ReceiptID) {
		return false
	}
	for i, report := range entry.Reports {
		if report.Revision != i+1 || report.ExecutionID != ref || report.CommandID != entry.Command.CommandID ||
			report.PlacementID != entry.Command.PlacementID || report.SpecHash != entry.Command.SpecHash || !v2UUID.MatchString(report.ReportID) {
			return false
		}
		if report.Event != "finished" && (report.StopCause != "" || report.TerminatingSignal != "") {
			return false
		}
		switch report.Event {
		case "started":
			if i != 0 || report.StartedAt == nil || (entry.ReceiptID != "" && !entry.SpawnIntent) {
				return false
			}
		case "finished":
			if i != 1 || entry.Reports[0].Event != "started" || report.FinishedAt == nil || report.ExitCode == nil || len(report.Output) != 2 {
				return false
			}
			switch report.StopCause {
			case "", "cancelled", "timeout", "agent_shutdown":
			default:
				return false
			}
			if report.TerminatingSignal != "" && (*report.ExitCode != -1 || !v2Signal.MatchString(report.TerminatingSignal)) {
				return false
			}
		case "unknown":
			if (i == 1 && entry.Reports[0].Event != "started") || (entry.ReceiptID != "" && !entry.SpawnIntent) {
				return false
			}
		case "not_started", "failed_to_start":
			if len(entry.Reports) != 1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (j *v2Journal) claim(cmd v2Command) error {
	if _, err := cmd.spec(); err != nil {
		return err
	}
	cmd.AdmitBefore = cmd.AdmitBefore.UTC()
	j.disk.Lock()
	defer j.disk.Unlock()
	if existing, found := j.items[cmd.ExecutionID]; found {
		if existing.Command != cmd {
			return errors.New("v2 command identity conflict")
		}
		log.Printf("remote_agent_v2 event=command_replayed execution=%s spawn_intent=%t", cmd.ExecutionID, existing.SpawnIntent)
		return nil
	}
	if len(j.items) >= v2JournalLimit {
		return errors.New("v2 journal capacity reached")
	}
	receipt, err := v2NewID()
	if err != nil {
		return err
	}
	return j.save(v2Entry{Command: cmd, ReceiptID: receipt})
}

func (j *v2Journal) nextClaim(sent map[string]bool) (v2Entry, bool) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	for ref, entry := range j.items {
		if !sent[ref] && entry.waitingForGrant() {
			return entry, true
		}
	}
	return v2Entry{}, false
}

func (j *v2Journal) claimUnattempted(claim v2Entry) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	entry := j.items[claim.Command.ExecutionID]
	return entry.waitingForGrant() && entry.ReceiptID == claim.ReceiptID
}

func (j *v2Journal) boundClaim(frame v2Frame) (v2Entry, bool) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	entry := j.items[frame.ExecutionID]
	cmd := entry.Command
	return entry, entry.ReceiptID != "" && entry.ReceiptID == frame.ReceiptID && !entry.terminal() &&
		cmd.CommandID == frame.CommandID && cmd.PlacementID == frame.PlacementID && cmd.SpecHash == frame.SpecHash
}

func (j *v2Journal) beginSpawn(claim v2Entry) (bool, error) {
	j.disk.Lock()
	defer j.disk.Unlock()
	entry := j.items[claim.Command.ExecutionID]
	if !entry.waitingForGrant() || entry.ReceiptID != claim.ReceiptID {
		return false, nil
	}
	entry.SpawnIntent = true
	return true, j.save(entry)
}

func (j *v2Journal) append(ref string, report v2Report) error {
	j.disk.Lock()
	defer j.disk.Unlock()
	entry := j.items[ref]
	report.ExecutionID, report.CommandID, report.PlacementID, report.SpecHash = ref, entry.Command.CommandID, entry.Command.PlacementID, entry.Command.SpecHash
	id, err := v2NewID()
	if err != nil {
		return err
	}
	report.ReportID = id
	report.Revision = len(entry.Reports) + 1
	entry.Reports = append(append([]v2Report(nil), entry.Reports...), report)
	if report.Event == "finished" {
		entry.OutputSHA = make(map[string]string, 2)
		for name, stream := range report.Output {
			entry.OutputSHA[name] = stream.checksum
		}
	}
	return j.save(entry)
}

func (j *v2Journal) acknowledge(report v2Report) error {
	j.disk.Lock()
	defer j.disk.Unlock()
	entry := j.items[report.ExecutionID]
	if report.Revision < 1 || report.Revision > len(entry.Reports) || entry.Reports[report.Revision-1].ReportID != report.ReportID {
		return errors.New("v2 ACK identity mismatch")
	}
	if entry.Acked >= report.Revision {
		return nil
	}
	if report.Revision != entry.Acked+1 {
		return errors.New("v2 ACK identity mismatch")
	}
	entry.Acked = report.Revision
	return j.save(entry)
}

func (j *v2Journal) acked(report v2Report) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.items[report.ExecutionID].Acked >= report.Revision
}

func (j *v2Journal) nextReport() (v2Report, bool) {
	j.mu.RLock()
	defer j.mu.RUnlock()
	for _, entry := range j.items {
		if entry.Acked < len(entry.Reports) {
			return entry.Reports[entry.Acked], true
		}
	}
	return v2Report{}, false
}

// Persist the claim, evidence and ACK high-water mark with the same atomic
// record. Never delete an acknowledged claim and thereby permit another spawn.
func (j *v2Journal) save(entry v2Entry) error {
	ref := entry.Command.ExecutionID
	if !entry.valid(ref) {
		return errors.New("invalid v2 journal transition")
	}
	if err := j.write(ref+".json", func(file *os.File) error {
		encoder := json.NewEncoder(file)
		encoder.SetEscapeHTML(false)
		return encoder.Encode(entry)
	}); err != nil {
		return err
	}
	j.mu.Lock()
	j.items[ref] = entry
	j.mu.Unlock()
	select {
	case j.ready <- struct{}{}:
	default:
	}
	return nil
}

func v2NewID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}

func (j *v2Journal) write(name string, encode func(*os.File) error) error {
	file, err := os.CreateTemp(j.root, ".entry-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = encode(file)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(j.root, name)); err != nil {
		return err
	}
	return v2SyncDir(j.root)
}

func v2SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
