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
	Type        string    `json:"type"`
	Kind        string    `json:"kind"`
	Generation  int64     `json:"generation"`
	ServerTime  time.Time `json:"server_time"`
	OfferedAt   time.Time `json:"offered_at"`
	ReportID    string    `json:"report_id"`
	Revision    int       `json:"revision"`
	Disposition string    `json:"disposition"`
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
	commands := make(chan v2Offer, 4)
	acks := make(chan v2Report, 1)
	failure := make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(2)
	go v2Worker(ctx, &workers, commands, func(offer v2Offer) error { return journal.execute(ctx, offer) }, failure, cancel)
	go v2Worker(ctx, &workers, acks, journal.acknowledge, failure, cancel)
	defer func() { cancel(); workers.Wait() }()

	for ctx.Err() == nil {
		if _, err := authenticate(ctx, client, identity); err == nil {
			err = connectV2(ctx, client, journal, commands, acks)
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

func connectV2(ctx context.Context, client *Client, journal *v2Journal, commands chan<- v2Offer, acks chan<- v2Report) error {
	dialAt := time.Now()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Subprotocols: []string{v2Protocol}}
	url := strings.TrimSuffix(websocketURL(client.Base), "/api/remote-agent/stream") + v2Path
	conn, response, err := dialer.DialContext(ctx, url, http.Header{"Authorization": []string{"Bearer " + client.Session}})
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
	}
	return exchangeV2(socket, conn, journal, commands, acks, ready, dialAt, frames)
}

func exchangeV2(socket context.Context, conn *websocket.Conn, journal *v2Journal, commands chan<- v2Offer, acks chan<- v2Report, ready v2Frame, dialAt time.Time, frames <-chan v2Frame) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var pending v2Report
	var sentAt time.Time
	ackQueued := false
	for socket.Err() == nil {
		if ackQueued && journal.acked(pending) {
			pending, ackQueued = v2Report{}, false
		}
		if pending.ReportID != "" && time.Since(sentAt) > v2AckDeadline {
			return errors.New("v2 report ACK deadline")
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
		select {
		case <-socket.Done():
			return socket.Err()
		case <-journal.ready:
		case <-tick.C:
		case frame := <-frames:
			if frame.Generation != ready.Generation {
				continue
			}
			switch frame.Type {
			case "report_error":
				return v2ProtocolError{"Rails rejected v2 evidence; journal retained"}
			case "command":
				if frame.Kind != "start_execution" {
					return v2ProtocolError{"unsupported v2 command"}
				}
				// Use elapsed monotonic time since before dial as an upper
				// bound on time elapsed since the server sent ready. Do not
				// compare client and server wall-clock timestamps.
				frame.AdmitBefore = frame.AdmitBefore.UTC()
				remaining := frame.AdmitBefore.Sub(frame.OfferedAt)
				if frame.OfferedAt.IsZero() || remaining <= 0 || remaining > v2MaxLease {
					return v2ProtocolError{"invalid v2 admission window"}
				}
				deadline := dialAt.Add(frame.AdmitBefore.Sub(ready.ServerTime) - v2ClockMargin)
				if latest := time.Now().Add(remaining - v2ClockMargin); latest.Before(deadline) {
					deadline = latest
				}
				select {
				case commands <- v2Offer{command: frame.v2Command, socket: socket, deadline: deadline}:
				default:
					return errors.New("v2 command queue full; outstanding offers may be unknown")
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
