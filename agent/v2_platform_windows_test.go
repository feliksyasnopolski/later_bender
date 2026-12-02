//go:build windows

package main

import (
	"os/exec"
	"reflect"
	"testing"
)

func TestWindowsNativeInvocationAndPTYLimit(t *testing.T) {
	args := shellInvocation("echo /workspace", `C:\Agent\workspaces\id`, false)
	want := []string{"cmd.exe", "/D", "/S", "/C", `echo "C:\Agent\workspaces\id"`}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("shell invocation = %#v, want %#v", args, want)
	}
	cmd := exec.Command("cmd.exe", "/C", "exit 0")
	if _, err := startNativeCommand(cmd, true); err == nil {
		t.Fatal("PTY execution unexpectedly supported on Windows")
	}
}
