//go:build linux || darwin

package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"testing"
)

func TestPrintVersionIncludesVersionAndCommit(t *testing.T) {
	oldVersion, oldCommit := Version, Commit
	Version, Commit = "v0.1.0", "0123456789abcdef"
	t.Cleanup(func() { Version, Commit = oldVersion, oldCommit })
	var out bytes.Buffer
	printVersion(&out)
	if got, want := out.String(), "Later Bender Remote Agent v0.1.0 (commit 0123456789abcdef)\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}

func TestRewriteNativePathsKeepsLogicalWorkspacePathsAgentOwned(t *testing.T) {
	root := "/private/var/felix/workspaces/WS-1/root"
	got := rewriteNativePaths("cat /workspace/input && test -f /root/id_ed25519", root)
	want := "cat /private/var/felix/workspaces/WS-1/root/input && test -f /root/id_ed25519"
	if got != want {
		t.Fatalf("rewritten command = %q, want %q", got, want)
	}
	shell := rewriteShellNativePaths("sha256sum /workspace/input && test -f /root/ad-secrets/samba-admin-auth", root)
	if shell != "sha256sum '/private/var/felix/workspaces/WS-1/root'/input && test -f /root/ad-secrets/samba-admin-auth" {
		t.Fatalf("shell rewrite = %q", shell)
	}
}

func TestExternalRootPreservesLiteralNativeCommandAndArgvPaths(t *testing.T) {
	root := "/Users/felix/rails/later_bender"
	command := "sed -n '1,20p' mcp/src'/Users/felix/rails/later_bender'.ts; printf ''/Users/felix/rails/later_bender' '/Users/felix/rails/later_bender/root'\\n'"
	if got := nativeShellCommand(command, root, true); got != command {
		t.Fatalf("external shell command was rewritten: %q", got)
	}
	arg := "'/Users/felix/rails/later_bender'/should-be-literal"
	if got := nativeArgValue(arg, root, true); got != arg {
		t.Fatalf("external argv path was rewritten: %q", got)
	}
	if got := nativeShellCommand("cat '/Users/felix/rails/later_bender'/input", root, false); got != "cat '"+root+"'/input" {
		t.Fatalf("internal Workspace alias mapping changed: %q", got)
	}
}

func TestIdentityRoundTripAndRestrictiveMode(t *testing.T) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := Store{Dir: t.TempDir()}
	id := &Identity{Ref: "RA-1", ServerURL: "https://example.test", PrivateKey: base64.StdEncoding.EncodeToString(private)}
	if err := s.saveIdentity(id); err != nil {
		t.Fatal(err)
	}
	got, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Ref != id.Ref || got.PrivateKey != id.PrivateKey {
		t.Fatal("identity did not round trip")
	}
	info, err := os.Stat(s.identityPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("identity mode %o is not private", info.Mode().Perm())
	}
}
