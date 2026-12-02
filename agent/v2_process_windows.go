//go:build windows

package main

import (
	"context"
	"os/exec"
	"time"
)

type v2ExitObservation struct {
	at  time.Time
	err error
}

func superviseV2Process(ctx context.Context, stopped <-chan struct{}, cmd *exec.Cmd, deadline time.Time, terminal *v2ProcessIO, input *v2InputMailbox) v2Report {
	defer terminal.closePipe()
	done := make(chan v2ExitObservation, 1)
	go func() {
		err := cmd.Wait()
		done <- v2ExitObservation{at: time.Now().UTC(), err: err}
	}()
	var cause string
	var timer <-chan time.Time
	if !deadline.IsZero() {
		t := time.NewTimer(time.Until(deadline))
		defer t.Stop()
		timer = t.C
	}
	if terminal.initial != "" {
		terminal.write([]byte(terminal.initial), deadline)
	}
	if !terminal.interactive {
		terminal.closePipe()
	}
	var observation v2ExitObservation
	select {
	case observation = <-done:
	case <-stopped:
		cause = "cancelled"
	case <-timer:
		cause = "timeout"
	case <-ctx.Done():
		cause = "agent_shutdown"
	}
	input.stop()
	if cause != "" && cmd.Process != nil {
		select {
		case observation = <-done:
			cause = "" // Preserve a natural exit racing with cancellation.
		default:
		}
	}
	if cause != "" && cmd.Process != nil {
		_ = terminateProcess(cmd.Process.Pid, false)
		select {
		case observation = <-done:
			// The leader may exit before the tree is fully stopped.
		default:
		}
		select {
		case observation = <-done:
		case <-time.After(v2TerminateGrace):
		}
		// Escalate the tree even if its root exited during the grace period.
		_ = terminateProcess(cmd.Process.Pid, true)
		if cmd.ProcessState == nil {
			observation = <-done
		}
	}
	if cmd.ProcessState != nil {
		if observation.at.IsZero() {
			observation.at = time.Now().UTC()
		}
		code := cmd.ProcessState.ExitCode()
		return v2Report{Event: "finished", FinishedAt: &observation.at, ExitCode: &code, StopCause: cause}
	}
	return v2Report{Event: "unknown", Reason: "wait_unconfirmed"}
}
