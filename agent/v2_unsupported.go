//go:build !linux && !darwin

package main

import (
	"context"
	"errors"
	"time"
)

func runAgent(context.Context, *Client, Store, *Identity, time.Duration) error {
	return errors.New("the Remote Agent runtime requires Linux or macOS")
}
