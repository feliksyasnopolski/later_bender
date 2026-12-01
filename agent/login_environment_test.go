//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeLoginEnvironmentSharedByShellAndArgv(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(home, "login-shell")
	if err := os.WriteFile(shell, []byte(`#!/bin/bash
test "$1" = -l && test "$2" = -c && test . -ef "$HOME" || exit 1
printf 'LOGIN_BANNER=not-an-environment-variable\n'
export PATH="$HOME/bin:$PATH"
export LOGIN_VALUE='first line
second=line'
export OVERRIDE=profile
login_helper() { :; }
export -f login_helper
exec /bin/bash -c "$3"
`), 0700); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(bin, "login-env-test-tool")
	if err := os.WriteFile(tool, []byte(`#!/bin/sh
printf '%s\n' "$HOME" "$USER" "$LOGNAME" "$SHELL" "$PATH" "$LOGIN_VALUE" "$OVERRIDE"
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "/wrong-home")
	t.Setenv("USER", "wrong-user")
	t.Setenv("AGENT_LAUNCHER_ONLY", "not-for-workspaces")
	account := nativeAccount{name: "login-user", home: home, shell: shell}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	baseline, err := account.loginEnvironment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"LOGIN_BANNER", "AGENT_LAUNCHER_ONLY", "PWD"} {
		if _, present := baseline[key]; present {
			t.Errorf("unexpected baseline entry %s", key)
		}
	}
	for key := range baseline {
		if strings.Contains(key, "login_helper") {
			t.Errorf("unexpected exported function %s", key)
		}
	}
	if err := os.Remove(shell); err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	cwd, err := os.Open(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer cwd.Close()
	shellCommand := `tool=login-env-test-tool; "$tool"`
	for _, invocation := range []*v2Invocation{
		{Kind: "shell", Command: &shellCommand},
		{Kind: "argv", Argv: []string{"login-env-test-tool"}},
	} {
		t.Run(invocation.Kind, func(t *testing.T) {
			spec := v2ExecutionSpec{Invocation: invocation, Env: map[string]string{"OVERRIDE": "execution"}}
			cmd := spec.command(workspace, cwd, false, baseline)
			var stdout bytes.Buffer
			cmd.Stdout = &stdout
			if err := v2WithSpawnCwd(cwd, cmd.Start); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			want := home + "\nlogin-user\nlogin-user\n" + shell + "\n" + bin + ":/usr/bin:/bin\nfirst line\nsecond=line\nexecution\n"
			if got := stdout.String(); got != want {
				t.Errorf("tool environment output = %q, want %q", got, want)
			}
		})
	}
	if got := baseline["OVERRIDE"]; got != "profile" {
		t.Errorf("execution mutated the snapshot: OVERRIDE=%q", got)
	}
	spec := v2ExecutionSpec{
		Invocation: &v2Invocation{Kind: "argv", Argv: []string{"login-env-test-tool"}},
		Env:        map[string]string{"PATH": "/usr/bin:/bin"},
	}
	if err := spec.command(workspace, cwd, false, baseline).Err; !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("argv lookup ignored execution PATH override: %v", err)
	}
}

func TestNativeLoginEnvironmentFallsBackOnFailureOrTimeout(t *testing.T) {
	for _, test := range []struct {
		name, script string
		wantTimeout  bool
	}{
		{name: "failed login shell", script: "exit 7"},
		{name: "no environment emitted", script: "exit 0"},
		{name: "hung login shell", script: "/bin/sleep 30 & wait", wantTimeout: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			shell := filepath.Join(home, "login-shell")
			if err := os.WriteFile(shell, []byte("#!/bin/sh\n"+test.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			timeout := 5 * time.Second
			if test.wantTimeout {
				timeout = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			account := nativeAccount{name: "login-user", home: home, shell: shell}
			environment, err := account.loginEnvironment(ctx)
			if err == nil || errors.Is(err, context.DeadlineExceeded) != test.wantTimeout {
				t.Fatalf("login capture error = %v", err)
			}
			if environment["HOME"] != home || environment["USER"] != account.name || environment["LOGNAME"] != account.name ||
				environment["SHELL"] != shell || environment["PATH"] != "/usr/bin:/bin" || environment["LANG"] != "C" {
				t.Errorf("fallback environment = %v", environment)
			}
		})
	}
}
