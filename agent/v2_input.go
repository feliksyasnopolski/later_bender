//go:build linux || darwin

package main

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const (
	v2InputPart  = 8 * 1024
	v2InputLimit = 64 * 1024
	v2WriteLimit = 250 * time.Millisecond
)

type v2ProcessIO struct {
	child, input *os.File
	initial      string
	interactive  bool
	terminal     bool
}

func prepareV2ProcessIO(cmd *exec.Cmd, spec v2ExecutionSpec, stdout *v2Capture) (*v2ProcessIO, error) {
	io := &v2ProcessIO{initial: spec.Stdin, interactive: spec.Interactive || spec.PTY, terminal: spec.PTY}
	if spec.PTY {
		master, slave, err := pty.Open()
		if err != nil {
			return nil, err
		}
		// os.NewFile registers a nonblocking fd with Go's poller. Both the
		// output drain and the input owner need working deadlines on the master.
		fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		_ = master.Close()
		if err != nil {
			_ = slave.Close()
			return nil, err
		}
		if err := unix.SetNonblock(fd, true); err != nil {
			_ = unix.Close(fd)
			_ = slave.Close()
			return nil, err
		}
		io.input, io.child = os.NewFile(uintptr(fd), "v2 PTY master"), slave
		if err := io.input.SetDeadline(time.Time{}); err != nil {
			io.input.Close()
			slave.Close()
			return nil, err
		}
		stdout.writer.Close()
		stdout.reader.Close()
		stdout.reader, stdout.terminal = io.input, true
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	} else if spec.Interactive || spec.Stdin != "" {
		var err error
		io.child, io.input, err = os.Pipe()
		if err != nil {
			return nil, err
		}
		cmd.Stdin = io.child
	}
	return io, nil
}

func (io *v2ProcessIO) start(cmd *exec.Cmd) error {
	if io.child != nil {
		defer io.child.Close()
	}
	if io.terminal {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		return cmd.Start()
	}
	_, err := startNativeCommand(cmd, false)
	return err
}

func (io *v2ProcessIO) closePipe() {
	// The PTY master belongs to this job's output drain until it has read
	// the tail, even when the owner has stopped accepting further writes.
	if io.input != nil && !io.terminal {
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

func (io *v2ProcessIO) write(data []byte, deadline time.Time) (int, bool) {
	writeDeadline := time.Now().Add(v2WriteLimit)
	if !deadline.IsZero() && deadline.Before(writeDeadline) {
		writeDeadline = deadline
	}
	if io.input == nil || io.input.SetWriteDeadline(writeDeadline) != nil {
		return 0, false
	}
	n, err := io.input.Write(data)
	return n, err == nil // Includes partial acceptance on timeout or close.
}

type v2InputRequest struct {
	sequence int64
	data     []byte
	reply    func(int, bool)
	socket   <-chan struct{}
}

// Only the process owner takes requests. The socket can offer at most one
// waiting write per process, and stop closes admission before it drains it.
type v2InputMailbox struct {
	mu     sync.Mutex
	closed bool
	queue  chan v2InputRequest
	last   int64
}

func newV2InputMailbox() *v2InputMailbox {
	return &v2InputMailbox{queue: make(chan v2InputRequest, 1)}
}

func (m *v2InputMailbox) submit(input v2InputRequest) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// This owner survives reconnect. Do not write old identities or send a
	// zero-byte ACK that could contradict their original, possibly lost ACK.
	if input.sequence <= m.last {
		return
	}
	m.last = input.sequence
	if !m.closed {
		select {
		case m.queue <- input:
			return
		default:
		}
	}
	input.reply(0, false)
}

func (m *v2InputMailbox) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.queue)
		for request := range m.queue {
			request.reply(0, false)
		}
	}
}

// One contiguous operation may be assembled on a socket at a time. Rails
// dispatches IDs in ascending order, once, in the generation that queued them.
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
	key := v2InputKey{f.InputSequence, f.InputID, f.ExecutionID, f.CommandID, f.SpecHash, f.ReceiptID, f.PlacementID}
	if len(f.InputBytes) > base64.StdEncoding.EncodedLen(v2InputPart) {
		return key, nil, false, errors.New("oversized v2 input frame")
	}
	part, err := base64.StdEncoding.Strict().DecodeString(f.InputBytes)
	if !wssOperationID.MatchString(key.ID) || key.Sequence <= 0 || (a.key != (v2InputKey{}) && a.key != key) ||
		err != nil || f.InputOffset != len(a.payload) || len(part) > v2InputPart || len(a.payload)+len(part) > v2InputLimit ||
		(!f.InputFinal && (len(part) != v2InputPart || len(a.payload)+len(part) == v2InputLimit)) {
		return key, nil, false, errors.New("invalid v2 input frame sequence")
	}
	a.key = key
	a.payload = append(a.payload, part...)
	if !f.InputFinal {
		return key, nil, false, nil
	}
	data := a.payload
	*a = v2InputAssembly{}
	return key, data, true, nil
}

type v2InputACK struct {
	v2InputKey
	Type         string `json:"type"`
	Generation   int64  `json:"generation"`
	BytesWritten int    `json:"bytes_written"`
	Complete     bool   `json:"complete"`
}
