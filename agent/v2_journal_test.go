//go:build linux

package main

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"
)

func TestV2JournalRecoversInterruptedClaimAsUnknown(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	journal, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	spec := `{"argv":["/bin/true"]}`
	cmd := v2Command{
		ExecutionID: "WSE-0123456789abcdef01234567", CommandID: "WSOP-0123456789abcdef0123456789abcdef",
		PlacementID: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", SpecJSON: spec, SpecHash: fmt.Sprintf("%x", sha256.Sum256([]byte(spec))),
		AdmitBefore: time.Now().UTC().Round(0),
	}
	if claimed, err := journal.claim(cmd); err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	if second, err := openV2Journal(store); err == nil {
		second.lock.Close()
		t.Fatal("a second agent opened the same journal concurrently")
	}
	journal.lock.Close()

	recovered, err := openV2Journal(store)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.lock.Close()
	report, ok := recovered.nextReport()
	if !ok || report.Event != "unknown" || report.Revision != 1 || report.Reason != "agent_restarted" || report.StartedAt != nil {
		t.Fatalf("unexpected interrupted claim evidence: %#v", report)
	}
	if claimed, err := recovered.claim(cmd); err != nil || claimed {
		t.Fatalf("duplicate claim = %t, %v", claimed, err)
	}
	wrong := report
	wrong.ReportID = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"
	if err := recovered.acknowledge(wrong); err == nil || recovered.acked(report) {
		t.Fatal("wrong report ID retired evidence")
	}
	if err := recovered.acknowledge(report); err != nil || !recovered.acked(report) {
		t.Fatalf("exact ACK did not retire delivery: %v", err)
	}
	if claimed, err := recovered.claim(cmd); err != nil || claimed {
		t.Fatalf("acknowledged claim could be repeated: %t, %v", claimed, err)
	}
}
