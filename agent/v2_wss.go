//go:build linux || darwin || windows

package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	v2Protocol    = "later-bender-agent-runtime"
	v2MaxFrame    = 16 * 1024
	v2AckDeadline = 8 * time.Second
	v2MaxLease    = 20 * time.Second
	v2ClockMargin = 250 * time.Millisecond
)

type v2Frame struct {
	v2Command
	v2OutputACK
	updateTarget
	*Operation
	DestroyID     string    `json:"destroy_command_id"`
	Type          string    `json:"type"`
	Kind          string    `json:"kind"`
	Generation    int64     `json:"generation"`
	ServerTime    time.Time `json:"server_time"`
	JournalID     string    `json:"journal_id"`
	ReceiptID     string    `json:"receipt_id"`
	CancelID      string    `json:"cancel_command_id"`
	AuthorizedAt  time.Time `json:"authorized_at"`
	ReportID      string    `json:"report_id"`
	Revision      int       `json:"revision"`
	Disposition   string    `json:"disposition"`
	InputID       string    `json:"input_id"`
	InputSequence int64     `json:"input_sequence"`
	InputOffset   int       `json:"input_offset"`
	InputBytes    string    `json:"input_bytes"`
	InputFinal    bool      `json:"input_final"`
}

type v2ProtocolError struct{ reason string }

func (e v2ProtocolError) Error() string { return e.reason }

func runAgent(ctx context.Context, client *Client, store Store, identity *Identity) (result error) {
	if err := v2PlatformReady(); err != nil {
		return err
	}
	journal, err := openV2Journal(store)
	if err != nil {
		return err
	}
	defer journal.lock.Close()
	baseline, err := nativeLoginEnvironment(ctx)
	if err != nil {
		log.Printf("remote_agent event=login_environment_fallback reason=%v", err)
	}
	journal.loginEnvironment = baseline
	ctx, cancel := context.WithCancel(ctx)
	journal.client = client
	operations := &workspaceOperations{ctx: ctx, client: client, journal: journal, jobs: make(map[string]*workspaceJob)}
	commands := make(chan v2Command, 8)
	acks := make(chan v2Report, 1)
	failure := make(chan error, 1)
	fail := func(err error) {
		select {
		case failure <- err:
		default:
		}
		cancel()
	}
	supervisor := newV2Supervisor(ctx, journal, fail)
	var workers sync.WaitGroup
	workers.Add(3)
	go v2Worker(ctx, &workers, commands, journal.claim, fail)
	go v2Worker(ctx, &workers, acks, journal.acknowledge, fail)
	go v2Worker(ctx, &workers, supervisor.cleanups, func(request v2CleanupRequest) error {
		defer supervisor.cleanupWork.Add(-1)
		if request.socket.Err() == nil {
			drain, cancel := context.WithTimeout(request.socket, 2*time.Second)
			defer cancel()
			if operations.cancelPlacement(drain, request.command.Placement) {
				request.reply(supervisor.cleanup(request.socket, request.command))
			} else {
				request.reply("pending")
			}
		}
		return nil
	}, fail)
	defer func() {
		cancel()
		workers.Wait()
		supervisor.workers.Wait()
		operations.workers.Wait()
		select {
		case err := <-failure:
			if result == nil || errors.Is(result, context.Canceled) || errors.Is(result, errControlPlaneRestart) {
				result = err
			}
		default:
		}
	}()

	wasReady := false
	canRestart := func() bool {
		// With the socket closed, no new work can enter either supervisor.
		return wasReady && ctx.Err() == nil && supervisor.updateWork() == "idle" && !operations.running()
	}
	for ctx.Err() == nil {
		if err := authenticate(ctx, client, identity); err == nil {
			ready, err := connectV2(ctx, client, journal, commands, supervisor, acks, operations)
			var invalid v2ProtocolError
			if errors.Is(err, errUpdateActivated) || errors.As(err, &invalid) {
				return err
			}
			if ctx.Err() == nil {
				log.Printf("remote_agent event=disconnected error_type=%T", err)
			}
			if ready {
				wasReady = true
				continue // Give a lost usable connection one immediate reconnect attempt.
			}
		}
		if canRestart() {
			return errControlPlaneRestart
		}
		if err := waitBackoff(ctx, 2*time.Second); err != nil {
			return err
		}
		if canRestart() {
			return errControlPlaneRestart
		}
	}
	return ctx.Err()
}

func v2Worker[T any](ctx context.Context, workers *sync.WaitGroup, input <-chan T, perform func(T) error, fail func(error)) {
	defer workers.Done()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case item := <-input:
			if err := perform(item); err != nil {
				fail(err)
				return
			}
		}
	}
}

func connectV2(ctx context.Context, client *Client, journal *v2Journal, commands chan<- v2Command, supervisor *v2Supervisor, acks chan<- v2Report, operations *workspaceOperations) (bool, error) {
	dialAt := time.Now()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Subprotocols: []string{v2Protocol}}
	url := websocketURL(client.Base)
	headers := http.Header{"Authorization": {"Bearer " + client.session()}, "X-Remote-Agent-Journal-Id": {journal.id}}
	client.updates.advertise(headers)
	conn, response, err := dialer.DialContext(ctx, url, headers)
	if err != nil {
		if response != nil && (response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusBadRequest) {
			return false, v2ProtocolError{"Remote Agent session or subprotocol rejected"}
		}
		return false, err
	}
	defer conn.Close()
	if conn.Subprotocol() != v2Protocol {
		return false, v2ProtocolError{"v2 subprotocol was not negotiated"}
	}
	socket, endSocket := context.WithCancel(ctx)
	defer endSocket()
	conn.SetReadLimit(v2MaxFrame)
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	frames := make(chan v2Frame, 8)
	go func() {
		defer endSocket()
		for first := true; ; first = false {
			var frame v2Frame
			if conn.ReadJSON(&frame) != nil {
				return
			}
			if first {
				// Pings only extend the read deadline after the first frame,
				// so a peer that never sends ready cannot stall admission.
				_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
				pong := conn.PingHandler()
				conn.SetPingHandler(func(data string) error {
					_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
					return pong(data)
				})
			}
			select {
			case frames <- frame:
			case <-socket.Done():
				return
			default:
				return // Bound queued protocol messages; reconnect for replay.
			}
		}
	}()
	var ready v2Frame
	select {
	case <-socket.Done():
		return false, socket.Err()
	case ready = <-frames:
		if ready.Type != "ready" || ready.Generation <= 0 || ready.ServerTime.IsZero() {
			return false, v2ProtocolError{"invalid v2 ready frame"}
		}
		if ready.JournalID != journal.id {
			return false, v2ProtocolError{"v2 journal admission was not negotiated"}
		}
	}
	return true, exchangeV2(socket, conn, journal, commands, supervisor, acks, ready, dialAt, frames, client.updates, operations)
}

func exchangeV2(socket context.Context, conn *websocket.Conn, journal *v2Journal, commands chan<- v2Command, supervisor *v2Supervisor, acks chan<- v2Report, ready v2Frame, dialAt time.Time, frames <-chan v2Frame, updates *agentUpdater, operations *workspaceOperations) error {
	ctx, cancel := context.WithCancel(socket)
	outputSends := make(chan v2OutputPiece)
	outputReplies := make(chan v2Frame, 1)
	outputErrors := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		outputErrors <- journal.streamOutput(ctx, outputSends, outputReplies)
	}()
	defer func() { cancel(); <-done }()
	sentOperations := make(map[string]time.Time)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var pending v2Report
	var sentAt time.Time
	ackQueued := false
	sentClaims := make(map[string]bool)
	var claim v2Entry
	var claimSentAt time.Time
	var retryClaimAt time.Time
	var input v2InputAssembly
	inputReplies := make(chan v2InputACK, v2ProcessSlots*2)
	cleanupReplies := make(chan v2CleanupResult, 1)
	for socket.Err() == nil {
		results, err := operations.results(ready.Generation, sentOperations)
		if err != nil {
			return err
		}
		for _, result := range results {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if err := conn.WriteJSON(result); err != nil {
				return err
			}
			sentOperations[result["operation_id"].(string)] = time.Now()
		}
		if ackQueued && journal.acked(pending) {
			pending, ackQueued = v2Report{}, false
		}
		if pending.ReportID != "" && time.Since(sentAt) > v2AckDeadline {
			return errors.New("v2 report ACK deadline")
		}
		if claim.ReceiptID != "" && time.Since(claimSentAt) > v2AckDeadline {
			return errors.New("v2 command ACK deadline")
		}
		if pending.ReportID == "" {
			if report, ok := journal.nextReport(); ok {
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				if err := conn.WriteJSON(struct {
					v2Report
					Type       string `json:"type"`
					Generation int64  `json:"generation"`
				}{report, "report", ready.Generation}); err != nil {
					return err
				}
				pending, sentAt = report, time.Now()
			}
		}
		if claim.ReceiptID == "" && time.Now().After(retryClaimAt) {
			if candidate, ok := journal.nextClaim(sentClaims); ok {
				cmd := candidate.Command
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				if err := conn.WriteJSON(map[string]any{
					"type": "command_receipt", "generation": ready.Generation, "execution_id": cmd.ExecutionID,
					"command_id": cmd.CommandID, "placement_id": cmd.PlacementID, "spec_hash": cmd.SpecHash, "receipt_id": candidate.ReceiptID,
				}); err != nil {
					return err
				}
				claim, claimSentAt = candidate, time.Now()
			}
		}
		select {
		case <-socket.Done():
			return socket.Err()
		case <-journal.ready:
		case <-tick.C:
		case err := <-outputErrors:
			return err
		case reply := <-inputReplies:
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if err := conn.WriteJSON(reply); err != nil {
				return err
			}
		case reply := <-cleanupReplies:
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if err := conn.WriteJSON(reply); err != nil {
				return err
			}
		case piece := <-outputSends:
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			if err := conn.WriteJSON(piece.frame(ready.Generation)); err != nil {
				return err
			}
		case frame := <-frames:
			if frame.Generation != ready.Generation {
				continue
			}
			switch frame.Type {
			case "prepare_workspace", "put_file", "read_file", "promote_file":
				if frame.JournalID != journal.id || frame.Operation == nil {
					return v2ProtocolError{"Workspace operation journal mismatch"}
				}
				op := *frame.Operation
				op.Type, op.Placement, op.Digest = frame.Type, frame.PlacementID, frame.SpecHash
				if err := operations.submit(op); err != nil {
					return err
				}
			case "workspace_operation_ack":
				if frame.Operation == nil {
					return v2ProtocolError{"Workspace operation ACK has no identity"}
				}
				if _, sent := sentOperations[frame.OperationID]; sent {
					operations.acknowledge(frame.OperationID)
					delete(sentOperations, frame.OperationID)
				}
			case "update_target":
				work := func() string {
					if operations.busy() {
						return "active"
					}
					return supervisor.updateWork()
				}
				if err := updates.handleTarget(frame.updateTarget, ready.Generation, work, func(status map[string]any) error {
					_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
					return conn.WriteJSON(status)
				}); err != nil {
					return err
				}
			case "output_ack":
				select {
				case outputReplies <- frame:
				default:
					return errors.New("v2 output ACK queue full")
				}
			case "report_error":
				return v2ProtocolError{"Rails rejected v2 evidence; journal retained"}
			case "command":
				if frame.Kind != "start_execution" || frame.JournalID != journal.id {
					return v2ProtocolError{"unsupported v2 command"}
				}
				select {
				case commands <- frame.v2Command:
				default:
					return errors.New("v2 command queue full; reconnect to reconcile")
				}
			case "command_ack":
				if claim.ReceiptID == "" || frame.ReceiptID != claim.ReceiptID || frame.ExecutionID != claim.Command.ExecutionID || frame.CommandID != claim.Command.CommandID {
					continue
				}
				if frame.Disposition == "deferred" {
					claim = v2Entry{}
					retryClaimAt = time.Now().Add(2 * time.Second)
					continue
				}
				sentClaims[claim.Command.ExecutionID] = true
				if frame.Disposition == "cancelled" {
					supervisor.queue(v2Offer{claim: claim}, true)
				} else if journal.claimUnattempted(claim) {
					// An older grant can resolve while this receipt is in flight.
					// A late reply cannot make an attempted claim retryable.
					offer, err := admissionFromACK(socket, claim, frame, ready.ServerTime, dialAt)
					if err != nil {
						return err
					}
					supervisor.queue(offer, false)
				}
				claim = v2Entry{}
			case "cancel_execution":
				if frame.JournalID == journal.id && wssOperationID.MatchString(frame.CancelID) {
					if target, ok := journal.boundClaim(frame); ok {
						supervisor.queue(v2Offer{claim: target}, true)
					}
				}
			case "cleanup_workspace":
				if frame.JournalID != journal.id || !v2UUID.MatchString(frame.PlacementID) || !wssOperationID.MatchString(frame.DestroyID) {
					return v2ProtocolError{"invalid v2 cleanup command"}
				}
				command := v2Cleanup{frame.PlacementID, frame.DestroyID}
				reply := func(outcome string) {
					select {
					case cleanupReplies <- v2CleanupResult{command, "cleanup_result", ready.Generation, journal.id, outcome}:
					default: // Rails times out and replays the durable request.
					}
				}
				supervisor.cleanupWork.Add(1)
				select {
				case supervisor.cleanups <- v2CleanupRequest{socket, command, reply}:
				default:
					supervisor.cleanupWork.Add(-1)
					reply("pending")
				}
			case "input_execution":
				if frame.JournalID != journal.id {
					return errors.New("v2 input journal mismatch")
				}
				key, data, final, err := input.receive(frame)
				if err != nil {
					return err
				}
				if final {
					reply := func(n int, complete bool) {
						select {
						case inputReplies <- v2InputACK{key, "input_ack", ready.Generation, n, complete}:
						default: // Rails will retire the unacknowledged operation as unknown.
						}
					}
					if target, ok := journal.boundClaim(frame); ok && len(target.Reports) == 1 {
						supervisor.queueInput(key.Ref, v2InputRequest{sequence: key.Sequence, data: data, reply: reply, socket: socket.Done()})
					} else {
						reply(0, false)
					}
				}
			case "report_ack":
				if !ackQueued && frame.Disposition == "committed" && pending.ReportID != "" &&
					frame.ReportID == pending.ReportID && frame.ExecutionID == pending.ExecutionID && frame.Revision == pending.Revision {
					select {
					case acks <- pending:
						ackQueued = true
					default:
						return errors.New("v2 ACK queue full")
					}
				} else {
					log.Printf("remote_agent event=ack_ignored generation=%d revision=%d", ready.Generation, frame.Revision)
				}
			}
		}
	}
	return socket.Err()
}

func admissionFromACK(socket context.Context, claim v2Entry, frame v2Frame, serverTime, dialAt time.Time) (v2Offer, error) {
	offer := v2Offer{claim: claim, socket: socket}
	switch frame.Disposition {
	case "expired":
		offer.expired = true
		return offer, nil
	case "authorized":
		remaining := frame.AdmitBefore.Sub(frame.AuthorizedAt)
		if !frame.AdmitBefore.Equal(claim.Command.AdmitBefore) || frame.AuthorizedAt.IsZero() || remaining <= 0 || remaining > v2MaxLease {
			return v2Offer{}, v2ProtocolError{"invalid v2 admission window"}
		}
		// Elapsed monotonic time before dial includes the initial transit to
		// ready. The grant can tighten, but never extend, the original deadline.
		offer.deadline = dialAt.Add(frame.AdmitBefore.Sub(serverTime) - v2ClockMargin)
		if latest := time.Now().Add(remaining - v2ClockMargin); latest.Before(offer.deadline) {
			offer.deadline = latest
		}
		return offer, nil
	default:
		return v2Offer{}, v2ProtocolError{"Rails refused the v2 claim; journal retained"}
	}
}
