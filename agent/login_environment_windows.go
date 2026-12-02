//go:build windows

package main

import (
	"context"
	"os"
)

func nativeDefaultEnvironment() map[string]string {
	e := map[string]string{}
	for _, k := range []string{"PATH", "SystemRoot", "TEMP", "TMP", "USERPROFILE"} {
		if v := os.Getenv(k); v != "" {
			e[k] = v
		}
	}
	if e["USERPROFILE"] != "" {
		e["HOME"] = e["USERPROFILE"]
	}
	return e
}
func nativeLoginEnvironment(context.Context) (map[string]string, error) {
	return nativeDefaultEnvironment(), nil
}
