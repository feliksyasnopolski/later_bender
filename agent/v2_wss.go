//go:build linux

package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	v2Path        = "/api/remote-agent/v2/stream"
	v2Protocol    = "later-bender-agent-v2"
	v2MaxFrame    = 16 * 1024
	v2AckDeadline = 8 * time.Second
	v2MaxLease    = 20 * time.Second
	v2ClockMargin = 250 * time.Millisecond
)

type v2Frame struct {
	v2Command
	v2OutputACK
	Type         string    `json:"type"`
	Kind         string    `json:"kind"`
	Generation   int64     `json:"generation"`
	ServerTime   time.Time `json:"server_time"`
	JournalID    string    `json:"journal_id"`
	ReceiptID    string    `json:"receipt_id"`
	AuthorizedAt time.Time `json:"authorized_at"`
	ReportID     string    `json:"report_id"`
	Revision     int       `json:"revision"`
	Disposition  string    `json:"disposition"`
	OutputChunks bool      `json:"output_chunks"`
}

type v2ProtocolError struct{ reason string }

func (e v2ProtocolError) Error() string { return e.reason }

func runV2(ctx context.Context, client *Client, store Store, identity *Identity) error {
	journal, err := openV2Journal(store)
	if err != nil {
		return err
	}
	defer journal.lock.Close()
	ctx, cancel := context.WithCancel(ctx)
	commands := make(chan v2Command, 8)
	grants := make(chan v2Offer, 8)
	acks := make(chan v2Report, 1)
	failure := make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(3)
	go v2Worker(ctx, &workers, commands, journal.claim, failure, cancel)
	go v2Worker(ctx, &workers, grants, func(offer v2Offer) error { return journal.execute(ctx, offer) }, failure, cancel)
	go v2Worker(ctx, &workers, acks, journal.acknowledge, failure, cancel)
	defer func() { cancel(); workers.Wait() }()

	for ctx.Err() == nil {
		if _, err := authenticate(ctx, client, identity); err == nil {
			err = connectV2(ctx, client, journal, commands, grants, acks)
			var invalid v2ProtocolError
			if errors.As(err, &invalid) {
				return invalid
			}
			if ctx.Err() == nil {
				log.Printf("remote_agent_v2 event=disconnected error_type=%T", err)
			}
		}
		_ = waitBackoff(ctx, 2*time.Second)
	}
	select {
	case err := <-failure:
		return err
	default:
		return ctx.Err()
	}
}

func v2Worker[T any](ctx context.Context, workers *sync.WaitGroup, input <-chan T, perform func(T) error, failure chan<- error, cancel context.CancelFunc) {
	defer workers.Done()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case item := <-input:
			if err := perform(item); err != nil {
				select {
				case failure <- err:
				default:
				}
				cancel()
				return
			}
		}
	}
}

func connectV2(ctx context.Context, client *Client, journal *v2Journal, commands chan<- v2Command, grants chan<- v2Offer, acks chan<- v2Report) error {
	dialAt := time.Now()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Subprotocols: []string{v2Protocol}}
	url := strings.TrimSuffix(websocketURL(client.Base), "/api/remote-agent/stream") + v2Path
	headers := http.Header{"Authorization": {"Bearer " + client.Session}, "X-Remote-Agent-Journal-Id": {journal.id}}
	conn, response, err := dialer.DialContext(ctx, url, headers)
	if err != nil {
		if response != nil && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusBadRequest) {
			return v2ProtocolError{"v2 pilot or subprotocol unavailable"}
		}
		return err
	}
	defer conn.Close()
	if conn.Subprotocol() != v2Protocol {
		return v2ProtocolError{"v2 subprotocol was not negotiated"}
	}
	socket, endSocket := context.WithCancel(ctx)
	defer endSocket()
	conn.SetReadLimit(v2MaxFrame)
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	pong := conn.PingHandler()
	conn.SetPingHandler(func(data string) error {
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		return pong(data)
	})
	frames := make(chan v2Frame, 8)
	go func() {
		defer endSocket()
		for {
			var frame v2Frame
			if conn.ReadJSON(&frame) != nil {
				return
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
		return socket.Err()
	case ready = <-frames:
		if ready.Type != "ready" || ready.Generation <= 0 || ready.ServerTime.IsZero() {
			return v2ProtocolError{"invalid v2 ready frame"}
		}
		if ready.JournalID != journal.id {
			return v2ProtocolError{"v2 journal admission was not negotiated"}
		}
	}
	return exchangeV2(socket, conn, journal, commands, grants, acks, ready, dialAt, frames)
}

func exchangeV2(socket context.Context, conn *websocket.Conn, journal *v2Journal, commands chan<- v2Command, grants chan<- v2Offer, acks chan<- v2Report, ready v2Frame, dialAt time.Time, frames <-chan v2Frame) error {
	var outputSends chan v2OutputPiece
	var outputReplies chan v2Frame
	var outputErrors chan error
	if ready.OutputChunks {
		ctx, cancel := context.WithCancel(socket)
		outputSends = make(chan v2OutputPiece)
		outputReplies = make(chan v2Frame, 1)
		outputErrors = make(chan error, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			outputErrors <- journal.streamOutput(ctx, outputSends, outputReplies)
		}()
		defer func() { cancel(); <-done }()
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var pending v2Report
	var sentAt time.Time
	ackQueued := false
	sentClaims := make(map[string]bool)
	var claim v2Entry
	var claimSentAt time.Time
	for socket.Err() == nil {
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
		if claim.ReceiptID == "" {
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
			case "output_ack":
				if outputReplies == nil {
					continue
				}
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
				if !journal.claimUnattempted(claim) {
					// An older grant can resolve locally while this receipt is in
					// flight. A late reply cannot make that claim retryable.
					sentClaims[claim.Command.ExecutionID] = true
					claim = v2Entry{}
					continue
				}
				offer, err := admissionFromACK(socket, claim, frame, ready.ServerTime, dialAt)
				if err != nil {
					return err
				}
				select {
				case grants <- offer:
					sentClaims[claim.Command.ExecutionID] = true
					claim = v2Entry{}
				default:
					return errors.New("v2 admission queue full; reconnect to reconcile")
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
					log.Printf("remote_agent_v2 event=ack_ignored generation=%d revision=%d", ready.Generation, frame.Revision)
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
