//go:build linux || darwin

package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureV2Command() v2Command {
	spec := `{"argv":["/bin/true"]}`
	return v2Command{
		ExecutionID: "WSE-0123456789abcdef01234567", CommandID: "WSOP-0123456789abcdef0123456789abcdef",
		PlacementID: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", SpecJSON: spec, SpecHash: fmt.Sprintf("%x", sha256.Sum256([]byte(spec))),
		AdmitBefore: time.Now().UTC().Round(0),
	}
}

func TestV2JournalKeepsCappedInvocationReadable(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	journal, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	command := fixtureV2Command()
	const prefix = `{"invocation":{"kind":"shell","command":"cat"},"stdin":"`
	const suffix = `"}`
	command.SpecJSON = prefix + strings.Repeat("<", v2MaxSpec-len(prefix)-len(suffix)) + suffix
	command.SpecHash = fmt.Sprintf("%x", sha256.Sum256([]byte(command.SpecJSON)))
	claimErr := journal.claim(command)
	_ = journal.lock.Close()
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	journal, err = openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.lock.Close()
	if claim, found := journal.nextClaim(nil); !found || claim.Command != command {
		t.Fatal("an accepted start spec did not survive journal reopen")
	}
}

func TestV2JournalRecoversClaimButNeverRetriesSpawnIntent(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	journal, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	cmd := fixtureV2Command()
	if err := journal.claim(cmd); err != nil {
		t.Fatal(err)
	}
	claim, _ := journal.nextClaim(nil)
	if second, err := openV2Journal(store); err == nil {
		second.lock.Close()
		t.Fatal("a second agent opened the same journal concurrently")
	}
	journal.lock.Close()

	recovered, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	replay, ok := recovered.nextClaim(nil)
	if !ok || replay.ReceiptID != claim.ReceiptID || recovered.id != journal.id || !recovered.claimUnattempted(replay) {
		t.Fatal("an intact pre-spawn claim did not survive restart")
	}
	if spawned, err := recovered.beginSpawn(replay); err != nil || !spawned {
		t.Fatalf("spawn intent = %t, %v", spawned, err)
	}
	if spawned, err := recovered.beginSpawn(replay); err != nil || spawned {
		t.Fatalf("duplicate spawn intent = %t, %v", spawned, err)
	}
	recovered.lock.Close()
	recovered, err = openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.lock.Close()
	report, ok := recovered.nextReport()
	if !ok || report.Event != "unknown" || report.Revision != 1 || report.Reason != "agent_restarted" || report.StartedAt != nil {
		t.Fatalf("unexpected interrupted claim evidence: %#v", report)
	}
	if err := recovered.claim(cmd); err != nil || recovered.claimUnattempted(replay) {
		t.Fatalf("duplicate claim could attempt spawn: %v", err)
	}
	wrong := report
	wrong.ReportID = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"
	if err := recovered.acknowledge(wrong); err == nil || recovered.acked(report) {
		t.Fatal("wrong report ID retired evidence")
	}
	if err := recovered.acknowledge(report); err != nil || !recovered.acked(report) {
		t.Fatalf("exact ACK did not retire delivery: %v", err)
	}
	if err := recovered.claim(cmd); err != nil || recovered.claimUnattempted(replay) {
		t.Fatalf("acknowledged claim could attempt spawn: %v", err)
	}
}

func TestV2ClaimConflictsAndMissingIdentityFailClosed(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	journal, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	cmd := fixtureV2Command()
	if err := journal.claim(cmd); err != nil {
		t.Fatal(err)
	}
	cmd.AdmitBefore = cmd.AdmitBefore.Add(time.Second)
	if err := journal.claim(cmd); err == nil {
		t.Fatal("a replay extended the immutable admission window")
	}
	journal.lock.Close()
	if err := os.Rename(filepath.Join(journal.root, "journal-id"), filepath.Join(store.Dir, "retired-id")); err != nil {
		t.Fatal(err)
	}
	if replacement, err := openV2Journal(store); err == nil {
		replacement.lock.Close()
		t.Fatal("replaced identity while durable claims existed")
	}
}

func TestV2UpgradeDoesNotRetryStage3Claim(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	journal, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	cmd := fixtureV2Command()
	if err := journal.save(v2Entry{Command: cmd}); err != nil {
		t.Fatal(err)
	}
	journal.lock.Close()
	if err := os.Rename(filepath.Join(journal.root, "journal-id"), filepath.Join(store.Dir, "unused-id")); err != nil {
		t.Fatal(err)
	}
	upgraded, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.lock.Close()
	if _, ok := upgraded.nextClaim(nil); ok {
		t.Fatal("an ambiguous Stage 3 claim became eligible for a new grant")
	}
	if unknown, ok := upgraded.nextReport(); !ok || unknown.Event != "unknown" || unknown.ExecutionID != cmd.ExecutionID {
		t.Fatalf("upgrade lost the Stage 3 claim's unknown outcome: %#v", unknown)
	}
}

func TestV2DisconnectedPreflightCanRetryButExpiryIsDefinitive(t *testing.T) {
	journal, err := openV2Journal(Store{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.lock.Close()
	if err := journal.claim(fixtureV2Command()); err != nil {
		t.Fatal(err)
	}
	claim, _ := journal.nextClaim(nil)
	socket, cancel := context.WithCancel(context.Background())
	cancel()
	if err := journal.execute(context.Background(), v2Offer{claim: claim, socket: socket}, nil, newV2InputMailbox()); err != nil || !journal.claimUnattempted(claim) {
		t.Fatalf("pre-spawn disconnect discarded retryable claim: %v", err)
	}
	if err := journal.execute(context.Background(), v2Offer{claim: claim, socket: context.Background(), expired: true}, nil, newV2InputMailbox()); err != nil {
		t.Fatal(err)
	}
	report, ok := journal.nextReport()
	if !ok || report.Event != "not_started" || report.Reason != "lease_expired" || journal.claimUnattempted(claim) {
		t.Fatalf("expiry was not definitive: %#v", report)
	}
}
