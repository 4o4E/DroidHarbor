//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/diagnostics"
	"golang.org/x/sys/windows"
)

func startPlatformADB(ctx context.Context, options serveOptions, client *adb.Client, logger *slog.Logger) (func() error, error) {
	if options.adbAddress != defaultADBAddress {
		return nil, nil
	}
	return ensureLocalADB(ctx, client, options.adbTimeout, logger, func(ctx context.Context, ready func()) error {
		path, err := exec.LookPath("adb")
		if err != nil {
			return fmt.Errorf("本机 ADB 未运行，无法从运行账户的 PATH 找到 adb：%w", err)
		}
		// Use the default ADB profile and discovery environment. Running the
		// daemon directly will not replace another server that wins the bind.
		return runOwnedADB(ctx, path, defaultADBAddress, "", "", os.Environ(), options.adbTimeout, ready)
	})
}

func ensureLocalADB(ctx context.Context, client *adb.Client, timeout time.Duration, logger *slog.Logger, launch func(context.Context, func()) error) (func() error, error) {
	probe, cancel := context.WithTimeout(ctx, min(timeout, time.Second))
	version, err := client.Version(probe)
	cancel()
	if err == nil {
		if version == 0 {
			return nil, errors.New("默认本机 ADB 端口返回了无效协议版本")
		}
		return nil, nil
	}
	if !errors.Is(err, windows.WSAECONNREFUSED) {
		return nil, fmt.Errorf("无法核验默认本机 ADB 端口，未启动新的 ADB：%w", err)
	}
	lifetime, stop := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		started := false
		result := launch(lifetime, func() {
			started = true
			logger.Info("local_adb_started", "listen", defaultADBAddress)
			close(ready)
		})
		if started && lifetime.Err() == nil && result != nil {
			logger.Error("local_adb_exited", "cause", diagnostics.Cause(result))
		}
		done <- result
	}()
	select {
	case err := <-done:
		stop()
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), err)
		}
		return nil, err
	case <-ctx.Done():
		stop()
		return nil, errors.Join(ctx.Err(), <-done)
	case <-ready:
		return func() error { stop(); return <-done }, nil
	}
}
