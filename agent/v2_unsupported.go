//go:build !linux && !darwin

package main

import (
	"context"
	"errors"
)

func runV2(context.Context, *Client, Store, *Identity) error {
	return errors.New("the v2 execution reporting pilot requires Linux or macOS")
}
