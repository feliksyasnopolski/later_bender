//go:build linux

package main

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestV2CancelWithBackpressuredInput(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "20")
	terminal, err := prepareV2ProcessIO(cmd, v2ExecutionSpec{Interactive: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.close()
	reader, err := terminal.child.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var capacity int
	var pipeErr error
	if err := reader.Control(func(fd uintptr) {
		capacity, pipeErr = unix.FcntlInt(fd, unix.F_SETPIPE_SZ, 4096)
	}); err != nil || pipeErr != nil {
		t.Fatalf("setting pipe capacity: %v, %v", err, pipeErr)
	}
	writer, err := terminal.input.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := terminal.start(cmd); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	mailbox := newV2InputMailbox()
	result := make(chan v2Report, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- superviseV2Process(context.Background(), stopped, cmd, time.Now().Add(5*time.Second), terminal, mailbox)
	}()
	defer func() {
		// Join even if an assertion fails while the process still owns its pipe.
		select {
		case <-stopped:
		default:
			close(stopped)
		}
		<-done
	}()

	type receipt struct {
		count    int
		complete bool
	}
	submit := func(sequence int64) <-chan receipt {
		ack := make(chan receipt, 1)
		mailbox.submit(v2InputRequest{sequence: sequence, data: make([]byte, capacity+4096), reply: func(n int, complete bool) {
			ack <- receipt{n, complete}
		}})
		return ack
	}
	first := submit(1)
	for deadline := time.Now().Add(time.Second); ; {
		var available int
		if err := writer.Control(func(fd uintptr) {
			available, pipeErr = unix.IoctlGetInt(int(fd), unix.TIOCINQ)
		}); err != nil || pipeErr != nil {
			t.Fatalf("observing pending pipe bytes: %v, %v", err, pipeErr)
		}
		if available == capacity {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("owner never attempted the write")
		}
		time.Sleep(time.Millisecond)
	}
	second := submit(2)
	if got := <-submit(3); got != (receipt{}) {
		t.Fatalf("overflow should be rejected without a write: %+v", got)
	}
	duplicate := submit(1)
	close(stopped)
	select {
	case ack := <-first:
		if ack != (receipt{capacity, false}) {
			t.Fatalf("backpressured write falsely acknowledged: %+v", ack)
		}
	case <-time.After(time.Second):
		t.Fatal("a full pipe pinned the process owner")
	}
	if ack := <-second; ack != (receipt{}) {
		t.Fatalf("queued bytes accepted after cancellation: %+v", ack)
	}
	select {
	case ack := <-duplicate:
		t.Fatalf("duplicate input acquired a second receipt: %+v", ack)
	default:
	}
	select {
	case report := <-result:
		if report.StopCause != "cancelled" || report.TerminatingSignal != "SIGTERM" {
			t.Fatalf("cancel did not retain the child's actual exit evidence: %+v", report)
		}
	case <-time.After(v2TerminateGrace + time.Second):
		t.Fatal("backpressured input prevented cancellation and reap")
	}
}
