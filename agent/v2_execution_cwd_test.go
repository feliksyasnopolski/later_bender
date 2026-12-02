//go:build linux || darwin

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV2ExecutionCwd(t *testing.T) {
	home := t.TempDir()
	resource := t.TempDir()
	journal := &v2Journal{root: t.TempDir(), loginEnvironment: map[string]string{"HOME": home}}
	const placement = "workspace-id"
	managed := filepath.Join(journal.root, "workspaces", placement)
	if err := os.MkdirAll(filepath.Join(managed, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	spec := v2ExecutionSpec{
		Invocation: &v2Invocation{Kind: "argv", Argv: []string{"/bin/pwd", "-P"}},
		Env:        map[string]string{"HOME": resource}, // A command override must not choose the default cwd.
	}
	for _, test := range []struct{ name, binding, cwd, want string }{
		{name: "HOME by default", want: home},
		{name: "bound resource by default", binding: resource, want: resource},
		{name: "explicit logical root", cwd: "/workspace", want: managed},
		{name: "explicit relative directory", cwd: "child", want: filepath.Join(managed, "child")},
		{name: "explicit host directory with a binding", binding: resource, cwd: home, want: home},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace, cwd, err := journal.executionCwd(placement, test.binding, test.cwd)
			if err != nil {
				t.Fatal(err)
			}
			defer cwd.Close()
			cmd := spec.command(workspace, cwd, test.binding != "", journal.loginEnvironment)
			var stdout bytes.Buffer
			cmd.Stdout = &stdout
			if err := v2WithSpawnCwd(cwd, cmd.Start); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			want, err := filepath.EvalSymlinks(test.want)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(stdout.String()); got != want {
				t.Errorf("pwd = %q, want %q", got, want)
			}
		})
	}
	if err := os.WriteFile(filepath.Join(resource, "file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"missing": "cwd_not_found", "file": "cwd_not_traversable"} {
		_, cwd, err := journal.executionCwd(placement, resource, path)
		if err == nil {
			cwd.Close()
			t.Fatalf("opened invalid cwd %q", path)
		}
		if got := v2CwdFailureReason(err); got != want {
			t.Errorf("cwd failure for %q = %q, want %q", path, got, want)
		}
	}
}
