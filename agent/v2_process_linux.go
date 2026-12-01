//go:build linux

package main

import (
	"context"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const v2TerminateGrace = 2 * time.Second

type v2ExitObservation struct {
	at  time.Time
	err error
}

// Observe without reaping: the unreaped child pins its PID (also the PGID)
// until all group signaling is done. Never do this with a PID from the journal.
func observeV2Exit(pid, options int) (bool, error) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT|options, nil)
		if err != unix.EINTR {
			return info.Signo != 0, err
		}
	}
}

func superviseV2Process(ctx context.Context, stopped <-chan struct{}, cmd *exec.Cmd, deadline time.Time, terminal *v2ProcessIO, input *v2InputMailbox) v2Report {
	pid := cmd.Process.Pid
	exit := make(chan v2ExitObservation, 1)
	go func() {
		_, err := observeV2Exit(pid, 0)
		exit <- v2ExitObservation{time.Now().UTC(), err}
	}()
	var observation v2ExitObservation
	var cause string
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	defer terminal.closePipe()
	stopping := func() bool {
		return v2Stopped(stopped) || ctx.Err() != nil || !time.Now().Before(deadline)
	}
	mayWrite := func() bool {
		if stopping() {
			return false
		}
		exited, err := observeV2Exit(pid, unix.WNOHANG)
		return !exited && err == nil
	}
	if terminal.initial != "" && mayWrite() {
		terminal.write([]byte(terminal.initial), deadline)
	}
	if !terminal.interactive && !stopping() {
		terminal.closePipe() // One-shot piped stdin ends with EOF, even on a short write.
	}
observe:
	for {
		select {
		case observation = <-exit:
			break observe
		case <-stopped:
			cause = "cancelled"
			break observe
		case <-timer.C:
			cause = "timeout"
			break observe
		case <-ctx.Done():
			cause = "agent_shutdown"
			break observe
		case request := <-input.queue:
			if !terminal.interactive || v2Stopped(request.socket) || !mayWrite() {
				request.reply(0, false)
				continue
			}
			request.reply(terminal.write(request.data, deadline))
		}
	}
	input.stop()
	if cause != "" {
		cause = stopV2Process(pid, cause)
		observation = <-exit
	}
	_ = cmd.Wait() // Sole reaper, after the last possible group signal.
	if cmd.ProcessState == nil {
		return v2Report{Event: "unknown", Reason: "wait_unconfirmed"}
	}
	if observation.err != nil {
		observation.at = time.Now().UTC() // Wait itself provided the evidence.
	}
	code := cmd.ProcessState.ExitCode()
	report := v2Report{Event: "finished", FinishedAt: &observation.at, ExitCode: &code, StopCause: cause}
	if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signaled() {
		report.TerminatingSignal = unix.SignalName(status.Signal())
		if report.TerminatingSignal == "" {
			report.TerminatingSignal = fmt.Sprintf("SIG%d", status.Signal())
		}
	}
	return report
}

func stopV2Process(pid int, cause string) string {
	// An exit and a stop request may both be ready. Check kernel state before
	// signaling so a child that already exited isn't relabeled as stopped.
	if exited, err := observeV2Exit(pid, unix.WNOHANG); exited || err != nil {
		return ""
	}
	term := terminateProcess(pid, false)
	if term == unix.ESRCH {
		return ""
	}
	// The leader may exit on TERM while a descendant ignores it. Keep the
	// group ID pinned and escalate even when the leader exits during grace.
	time.Sleep(v2TerminateGrace)
	kill := terminateProcess(pid, true)
	if term == nil || kill == nil {
		return cause
	}
	return ""
}
