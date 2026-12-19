//go:build !windows

package main

import (
	"context"
	"log/slog"

	"droidharbor/internal/adb"
)

func startPlatformADB(context.Context, serveOptions, *adb.Client, *slog.Logger) (func() error, error) {
	return nil, nil
}
