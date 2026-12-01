//go:build linux || darwin

package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const v2ProcessSlots = 8

type v2ExecutionJob struct {
	placement string
	pending   *v2Offer
	stopped   chan struct{}
	input     *v2InputMailbox
}

// The socket queues work without touching disk or waiting for the OS. There is
// at most one owner per journal claim, including during preflight. A new
// generation can replace a pending grant while an old one unwinds.
type v2Supervisor struct {
	ctx         context.Context
	journal     *v2Journal
	fail        func(error)
	slots       chan struct{}
	cleanups    chan v2CleanupRequest
	cleanupWork atomic.Int32
	workers     sync.WaitGroup
	mu          sync.Mutex
	jobs        map[string]*v2ExecutionJob
}

func (s *v2Supervisor) updateWork() string {
	s.mu.Lock()
	busy := len(s.jobs) > 0
	s.mu.Unlock()
	if busy || s.cleanupWork.Load() > 0 {
		return "active"
	}
	s.journal.mu.RLock()
	defer s.journal.mu.RUnlock()
	for _, entry := range s.journal.items {
		if entry.SpawnIntent && !entry.terminal() || len(entry.Reports) > 0 && entry.Reports[len(entry.Reports)-1].Event == "unknown" {
			return "unknown"
		}
	}
	return "idle"
}

func newV2Supervisor(ctx context.Context, journal *v2Journal, fail func(error)) *v2Supervisor {
	return &v2Supervisor{ctx: ctx, journal: journal, fail: fail, slots: make(chan struct{}, v2ProcessSlots),
		cleanups: make(chan v2CleanupRequest, 1), jobs: make(map[string]*v2ExecutionJob)}
}

func v2Stopped(stopped <-chan struct{}) bool {
	select {
	case <-stopped:
		return true
	default:
		return false
	}
}

func (s *v2Supervisor) queue(offer v2Offer, cancel bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := offer.claim.Command.ExecutionID
	job := s.jobs[ref]
	if job == nil {
		// Only durable claims reach this point, so the journal also bounds
		// the number of owners waiting for a slot.
		job = &v2ExecutionJob{placement: offer.claim.Command.PlacementID, stopped: make(chan struct{}), input: newV2InputMailbox()}
		s.jobs[ref] = job
		s.workers.Add(1)
		go s.run(ref, job)
	}
	if cancel && !v2Stopped(job.stopped) {
		close(job.stopped)
	}
	job.pending = &offer
}

func (s *v2Supervisor) ownsPlacement(placement string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, job := range s.jobs {
		if job.placement == placement {
			return true
		}
	}
	return false
}

func (s *v2Supervisor) queueInput(ref string, request v2InputRequest) {
	s.mu.Lock()
	job := s.jobs[ref]
	s.mu.Unlock()
	if job == nil {
		request.reply(0, false)
		return
	}
	job.input.submit(request)
}

func (s *v2Supervisor) run(ref string, job *v2ExecutionJob) {
	defer s.workers.Done()
	s.mu.Lock()
	for job.pending != nil && s.ctx.Err() == nil {
		offer := *job.pending
		job.pending = nil
		s.mu.Unlock()
		if err := s.execute(offer, job); err != nil {
			s.fail(err)
		}
		s.mu.Lock()
	}
	delete(s.jobs, ref)
	s.mu.Unlock()
	job.input.stop()
}

func (s *v2Supervisor) execute(offer v2Offer, job *v2ExecutionJob) error {
	stopped := job.stopped
	if offer.expired || v2Stopped(stopped) {
		return s.journal.execute(s.ctx, offer, stopped, job.input)
	}
	// Waiting for capacity cannot prolong a lease or pin a grant from a
	// retired socket; stops and expiry can settle without a process slot.
	lease := time.NewTimer(time.Until(offer.deadline))
	defer lease.Stop()
	select {
	case <-s.ctx.Done():
		return nil
	case <-offer.socket.Done():
		return nil
	case <-stopped:
	case <-lease.C:
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	}
	return s.journal.execute(s.ctx, offer, stopped, job.input)
}
