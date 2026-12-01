package main

import "regexp"

const agentStreamPath = "/api/remote-agent/stream"

var (
	v2UUID         = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	wssOperationID = regexp.MustCompile(`^WSOP-[0-9a-f]{32}$`)
	wssExecutionID = regexp.MustCompile(`^WSE-[0-9a-f]{24}$`)
)
