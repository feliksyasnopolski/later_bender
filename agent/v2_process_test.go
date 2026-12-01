//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestV2EscalationCoversDescendantAfterLeaderExitsOnTERM(t *testing.T) {
	stdout, pipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer pipe.Close()
	cmd := exec.Command("/bin/sh", "-c", `trap 'exit 9' TERM; (trap '' TERM; echo ready; exec /bin/sleep 15) & wait`)
	cmd.Stdout = pipe
	if _, err := startNativeCommand(cmd, false); err != nil {
		t.Fatal(err)
	}
	_ = pipe.Close()
	stopped := make(chan struct{})
	result := make(chan v2Report, 1)
	go func() {
		result <- superviseV2Process(context.Background(), stopped, cmd, time.Now().Add(5*time.Second), &v2ProcessIO{}, newV2InputMailbox())
	}()
	if err := stdout.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	if line, err := reader.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("descendant did not reach its TERM handler: %q, %v", line, err)
	}
	close(stopped)
	report := <-result
	if report.Event != "finished" || report.ExitCode == nil || *report.ExitCode != 9 || report.StopCause != "cancelled" || report.TerminatingSignal != "" {
		t.Fatalf("leader's observed exit was replaced with the descendant's signal: %+v", report)
	}
	if err := stdout.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("TERM-ignoring descendant still holds the pipe after escalation: %v", err)
	}
}

func TestV2LateStopPreservesNaturalExit(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 17")
	if _, err := startNativeCommand(cmd, false); err != nil {
		t.Fatal(err)
	}
	if exited, err := observeV2Exit(cmd.Process.Pid, 0); err != nil || !exited {
		_ = cmd.Wait()
		t.Fatalf("child was not waitable: %t, %v", exited, err)
	}
	stopped := make(chan struct{})
	close(stopped)
	report := superviseV2Process(context.Background(), stopped, cmd, time.Now(), &v2ProcessIO{}, newV2InputMailbox())
	if report.Event != "finished" || report.ExitCode == nil || *report.ExitCode != 17 || report.StopCause != "" || report.TerminatingSignal != "" {
		t.Fatalf("a pending cancel or timeout relabeled an already exited process: %+v", report)
	}
}

func TestV2ExecutionWithoutTimeoutSupervisesUntilExit(t *testing.T) {
	spec := v2ExecutionSpec{Stdin: "ready\n"}
	deadline := spec.deadline(time.Now())
	if !deadline.IsZero() {
		t.Fatalf("execution without a requested timeout has deadline %v", deadline)
	}
	cmd := exec.Command("/bin/sh", "-c", `read -r line && [ "$line" = ready ]`)
	terminal, err := prepareV2ProcessIO(cmd, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.close()
	if err := terminal.start(cmd); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	report := superviseV2Process(ctx, nil, cmd, deadline, terminal, newV2InputMailbox())
	if report.Event != "finished" || report.ExitCode == nil || *report.ExitCode != 0 || report.StopCause != "" || report.TerminatingSignal != "" {
		t.Fatalf("execution did not complete normally after receiving stdin: %+v", report)
	}
}
