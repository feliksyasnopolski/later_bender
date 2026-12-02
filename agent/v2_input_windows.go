//go:build windows

package main

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"sync"
	"time"
)

const (
	v2InputPart  = 8 * 1024
	v2InputLimit = 64 * 1024
	v2WriteLimit = 250 * time.Millisecond
)

type v2ProcessIO struct {
	child, input          *os.File
	initial               string
	interactive, terminal bool
}

func prepareV2ProcessIO(cmd *exec.Cmd, spec v2ExecutionSpec, _ *v2Capture) (*v2ProcessIO, error) {
	if spec.PTY {
		return nil, errors.New("PTY execution is not supported on Windows")
	}
	io := &v2ProcessIO{initial: spec.Stdin, interactive: spec.Interactive}
	if spec.Interactive || spec.Stdin != "" {
		var e error
		io.child, io.input, e = os.Pipe()
		if e != nil {
			return nil, e
		}
		cmd.Stdin = io.child
	}
	return io, nil
}
func (io *v2ProcessIO) start(cmd *exec.Cmd) error {
	if io.child != nil {
		defer io.child.Close()
	}
	_, e := startNativeCommand(cmd, false)
	return e
}
func (io *v2ProcessIO) closePipe() {
	if io.input != nil {
		_ = io.input.Close()
		io.input = nil
	}
}
func (io *v2ProcessIO) close() {
	io.closePipe()
	if io.child != nil {
		_ = io.child.Close()
	}
}
func (io *v2ProcessIO) write(b []byte, _ time.Time) (int, bool) {
	if io.input == nil {
		return 0, false
	}
	n, e := io.input.Write(b)
	return n, e == nil
}

type v2InputRequest struct {
	sequence int64
	data     []byte
	reply    func(int, bool)
	socket   <-chan struct{}
}
type v2InputMailbox struct {
	mu     sync.Mutex
	closed bool
	queue  chan v2InputRequest
	last   int64
}

func newV2InputMailbox() *v2InputMailbox { return &v2InputMailbox{queue: make(chan v2InputRequest, 1)} }
func (m *v2InputMailbox) submit(i v2InputRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i.sequence <= m.last {
		return
	}
	m.last = i.sequence
	if !m.closed {
		select {
		case m.queue <- i:
			return
		default:
		}
	}
	i.reply(0, false)
}
func (m *v2InputMailbox) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.queue)
		for r := range m.queue {
			r.reply(0, false)
		}
	}
}

type v2InputAssembly struct {
	key     v2InputKey
	payload []byte
}
type v2InputKey struct {
	Sequence int64  `json:"input_sequence"`
	ID       string `json:"input_id"`
	Ref      string `json:"execution_id"`
	Command  string `json:"command_id"`
	SpecHash string `json:"spec_hash"`
	Receipt  string `json:"receipt_id"`
	Place    string `json:"placement_id"`
}

func (a *v2InputAssembly) receive(f v2Frame) (v2InputKey, []byte, bool, error) {
	k := v2InputKey{f.InputSequence, f.InputID, f.ExecutionID, f.CommandID, f.SpecHash, f.ReceiptID, f.PlacementID}
	if len(f.InputBytes) > base64.StdEncoding.EncodedLen(v2InputPart) {
		return k, nil, false, errors.New("oversized v2 input frame")
	}
	part, e := base64.StdEncoding.Strict().DecodeString(f.InputBytes)
	if !wssOperationID.MatchString(k.ID) || k.Sequence <= 0 || (a.key != (v2InputKey{}) && a.key != k) || e != nil || f.InputOffset != len(a.payload) || len(part) > v2InputPart || len(a.payload)+len(part) > v2InputLimit || (!f.InputFinal && (len(part) != v2InputPart || len(a.payload)+len(part) == v2InputLimit)) {
		return k, nil, false, errors.New("invalid v2 input frame sequence")
	}
	a.key = k
	a.payload = append(a.payload, part...)
	if !f.InputFinal {
		return k, nil, false, nil
	}
	b := a.payload
	*a = v2InputAssembly{}
	return k, b, true, nil
}

type v2InputACK struct {
	v2InputKey
	Type         string `json:"type"`
	Generation   int64  `json:"generation"`
	BytesWritten int    `json:"bytes_written"`
	Complete     bool   `json:"complete"`
}
