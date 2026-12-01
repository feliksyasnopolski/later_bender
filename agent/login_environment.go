//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type nativeAccount struct {
	name, home, shell string
}

func nativeDefaultEnvironment() map[string]string {
	return map[string]string{"PATH": "/usr/bin:/bin", "LANG": "C"}
}

func environmentEntries(environment map[string]string) []string {
	entries := make([]string, 0, len(environment))
	for key, value := range environment {
		entries = append(entries, key+"="+value)
	}
	return entries
}

func nativeLoginEnvironment(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	uid := strconv.Itoa(os.Geteuid())
	account, err := lookupNativeAccount(ctx, uid)
	if err != nil {
		// Launcher-provided identity variables need not describe this UID.
		fallback := nativeAccount{name: uid, home: "/", shell: "/bin/sh"}
		return fallback.environment(), fmt.Errorf("look up account for effective UID %s: %w", uid, err)
	}
	return account.loginEnvironment(ctx)
}

func lookupNativeAccount(ctx context.Context, uid string) (nativeAccount, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "linux" {
		cmd = exec.CommandContext(ctx, "/usr/bin/getent", "passwd", uid)
	} else {
		cmd = exec.CommandContext(ctx, "/usr/bin/dscacheutil", "-q", "user", "-a", "uid", uid)
	}
	cmd.Env = environmentEntries(nativeDefaultEnvironment())
	output, err := loginCommandOutput(ctx, cmd)
	if err != nil {
		return nativeAccount{}, err
	}

	var account nativeAccount
	var foundUID string
	if runtime.GOOS == "linux" {
		fields := strings.Split(strings.TrimSuffix(string(output), "\n"), ":")
		if len(fields) == 7 {
			account = nativeAccount{name: fields[0], home: fields[5], shell: fields[6]}
			foundUID = fields[2]
		}
	} else {
		fields := make(map[string]string)
		for line := range strings.SplitSeq(string(output), "\n") {
			key, value, ok := strings.Cut(line, ": ")
			if ok {
				fields[key] = value
			}
		}
		account = nativeAccount{name: fields["name"], home: fields["dir"], shell: fields["shell"]}
		foundUID = fields["uid"]
	}
	if account.shell == "" {
		account.shell = "/bin/sh"
	}
	if foundUID != uid || account.name == "" || !filepath.IsAbs(account.home) || !filepath.IsAbs(account.shell) {
		return nativeAccount{}, errors.New("account lookup did not return valid login fields")
	}
	return account, nil
}

func (account nativeAccount) environment() map[string]string {
	environment := nativeDefaultEnvironment()
	environment["HOME"] = account.home
	environment["USER"] = account.name
	environment["LOGNAME"] = account.name
	environment["SHELL"] = account.shell
	return environment
}

func (account nativeAccount) loginEnvironment(ctx context.Context) (map[string]string, error) {
	baseline := account.environment()
	// Frame the NUL-delimited environment so banners on stdout don't become
	// variables and values containing newlines survive intact.
	cmd := exec.CommandContext(ctx, account.shell, "-l", "-c", `/usr/bin/printf '\000LB_LOGIN_ENV\000'; exec /usr/bin/env -0`)
	cmd.Env = environmentEntries(baseline)
	cmd.Dir = account.home
	output, err := loginCommandOutput(ctx, cmd)
	if err != nil {
		return baseline, fmt.Errorf("capture environment from account login shell: %w", err)
	}
	_, entries, framed := strings.Cut(string(output), "\x00LB_LOGIN_ENV\x00")
	if !framed || entries == "" || !strings.HasSuffix(entries, "\x00") {
		return baseline, errors.New("account login shell did not emit an environment")
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(entries, "\x00"), "\x00") {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		// Bash exports functions under decorated names, including on macOS.
		if strings.HasPrefix(value, "() {") && (strings.HasPrefix(key, "BASH_FUNC_") || strings.HasPrefix(key, "__BASH_FUNC<")) {
			continue
		}
		switch key {
		case "PWD", "OLDPWD", "SHLVL", "_":
			continue // Shell state from the probe, not the Workspace execution.
		case "HOME", "USER", "LOGNAME", "SHELL":
			if value == "" {
				continue
			}
		}
		baseline[key] = value
	}
	return baseline, nil
}

func loginCommandOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return terminateProcess(cmd.Process.Pid, true)
	}
	// A descendant can inherit the output pipe even if the shell exits.
	cmd.WaitDelay = 250 * time.Millisecond
	var stdout loginOutput
	cmd.Stdout = &stdout
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return stdout.buffer.Bytes(), err
}

type loginOutput struct{ buffer bytes.Buffer }

func (output *loginOutput) Write(p []byte) (int, error) {
	if output.buffer.Len()+len(p) > 1024*1024 {
		return 0, errors.New("account login output exceeded 1 MiB")
	}
	return output.buffer.Write(p)
}
