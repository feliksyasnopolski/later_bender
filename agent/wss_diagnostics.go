package main

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
)

const wssSlowThreshold = 250 * time.Millisecond

var (
	wssConnectionID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	wssOperationID  = regexp.MustCompile(`^WSOP-[0-9a-f]{32}$`)
	wssExecutionID  = regexp.MustCompile(`^WSE-[0-9a-f]{24}$`)
)

type wssDiagnostics struct {
	log   *slog.Logger
	trace bool
}

type sentWSSResult struct {
	op     Operation
	status string
	sentAt time.Time
}

func newWSSDiagnostics(id *Identity, response *http.Response) wssDiagnostics {
	var connectionID string
	var generation uint64
	if response != nil {
		connectionID = wssConnectionID.FindString(response.Header.Get("X-Remote-Agent-Connection-Id"))
		generation, _ = strconv.ParseUint(response.Header.Get("X-Remote-Agent-Generation"), 10, 64)
	}
	return wssDiagnostics{
		log:   slog.With("transport", "remote_agent_wss", "agent", id.Ref, "connection_id", connectionID, "generation", generation),
		trace: os.Getenv("REMOTE_AGENT_WSS_TRACE") == "1",
	}
}

func (d wssDiagnostics) traceEvent(event string, fields ...any) {
	if d.trace {
		d.log.Info(event, fields...)
	}
}

func (d wssDiagnostics) executionEvent(event string, op Operation, status string, important bool, fields ...any) {
	execution := wssExecutionID.FindString(op.Execution)
	if execution == "" || (!important && !d.trace) {
		return
	}
	kind := "other"
	switch op.Type {
	case "start_execution", "poll_execution", "cancel_execution":
		kind = op.Type
	}
	d.log.With("execution", execution, "operation_id", wssOperationID.FindString(op.OperationID), "kind", kind, "status", status).Info(event, fields...)
}

func wssResultStatus(value any) string {
	switch status := stringValue(value); status {
	case "running", "exited", "timed_out", "cancelled", "failed", "lost":
		return status
	default:
		return "other"
	}
}

func wssAge(at time.Time) int64 {
	if at.IsZero() {
		return -1
	}
	return time.Since(at).Milliseconds()
}

func websocketClose(err error) (code int, abnormal bool) {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		return closeErr.Code, closeErr.Code == websocket.CloseAbnormalClosure
	}
	return 0, false
}
