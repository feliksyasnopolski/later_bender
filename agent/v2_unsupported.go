//go:build !linux && !darwin && !windows

package main

import (
	"context"
	"errors"
)

func runAgent(context.Context, *Client, Store, *Identity) error {
	return errors.New("the Remote Agent runtime requires Linux, macOS, or Windows")
}
