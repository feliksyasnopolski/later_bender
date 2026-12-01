//go:build linux || darwin

package main

import (
	"context"
	"testing"
	"time"
)

func TestV2QueuedGrantSettlesWithoutProcessSlot(t *testing.T) {
	for _, reason := range []string{"cancelled", "lease_expired"} {
		t.Run(reason, func(t *testing.T) { testV2QueuedGrant(t, reason) })
	}
}

func testV2QueuedGrant(t *testing.T, reason string) {
	t.Helper()
	journal, err := openV2Journal(Store{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer journal.lock.Close()
	if err := journal.claim(fixtureV2Command()); err != nil {
		t.Fatal(err)
	}
	claim, _ := journal.nextClaim(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	failure := make(chan error, 1)
	supervisor := newV2Supervisor(ctx, journal, func(err error) { failure <- err })
	for i := 0; i < cap(supervisor.slots); i++ {
		supervisor.slots <- struct{}{}
	}
	ttl := 20 * time.Second
	if reason == "lease_expired" {
		ttl = 100 * time.Millisecond
	}
	grant := v2Offer{claim: claim, socket: ctx, deadline: time.Now().Add(ttl)}
	supervisor.queue(grant, false)
	if reason == "cancelled" {
		supervisor.queue(v2Offer{claim: claim}, true)
		supervisor.queue(grant, false) // Even a delayed authorized grant cannot override the stop.
	}
	supervisor.workers.Wait()
	select {
	case err := <-failure:
		t.Fatal(err)
	default:
	}
	report, ok := journal.nextReport()
	if !ok || report.Event != "not_started" || report.Reason != reason || report.Revision != 1 || journal.items[claim.Command.ExecutionID].SpawnIntent {
		t.Fatalf("grant did not settle without a slot or spawn intent: %+v", report)
	}
}
