package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowsReplacementWithRunningImage(t *testing.T) {
	const child = "LB_TEST_RUNNING_UPDATE_IMAGE"
	if os.Getenv(child) == "1" {
		fmt.Println("ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	installed, candidate := filepath.Join(dir, "agent.exe"), filepath.Join(dir, "candidate")
	if err := os.WriteFile(installed, old, 0700); err != nil {
		t.Fatal(err)
	}
	newImage := []byte("replacement bytes")
	if err := os.WriteFile(candidate, newImage, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, installed, "-test.run=^TestWindowsReplacementWithRunningImage$")
	cmd.Env = append(os.Environ(), child+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		t.Fatal("test image did not start")
	}
	if err := replaceAgentBinary(candidate, installed, previousAgentBinary(installed)); err != nil {
		t.Fatal(err)
	}
	assertUpdateFile(t, installed, newImage)
	assertUpdateFile(t, previousAgentBinary(installed), old)
}
