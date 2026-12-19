package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"droidharbor/internal/adb"
)

func TestLocalADBDoesNotLaunchWhenPortIsAlreadyListening(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		wantErr        bool
	}{
			{"reuse ADB", "OKAY00040029", false},
			{"reject invalid version", "OKAY00040000", true},
			{"preserve foreign listener", "NOPE", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			client, err := adb.NewClient(listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				var request [16]byte
				if _, err := io.ReadFull(conn, request[:]); err == nil {
					_, _ = io.WriteString(conn, tc.response)
				}
			}()
			unexpected := errors.New("must not launch adb")
			stop, err := ensureLocalADB(context.Background(), client, time.Second, slog.Default(), func(context.Context, func()) error { return unexpected })
			if stop != nil || (err != nil) != tc.wantErr || errors.Is(err, unexpected) {
				t.Fatalf("occupied endpoint reached launch path or returned wrong result: %v", err)
			}
		})
	}
}

func TestLocalADBStartsOnRefusalAndWaitsForOwnedShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	client, err := adb.NewClient(address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	startupFailure := errors.New("adb failed before readiness")
	if stop, err := ensureLocalADB(context.Background(), client, time.Second, slog.Default(), func(context.Context, func()) error { return startupFailure }); stop != nil || !errors.Is(err, startupFailure) {
		t.Fatalf("startup failure not returned: %v", err)
	}
	retired := make(chan struct{})
	stop, err := ensureLocalADB(context.Background(), client, time.Second, slog.Default(), func(ctx context.Context, ready func()) error {
		ready()
		<-ctx.Done()
		close(retired)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if stop == nil {
		t.Fatal("launch has no owned cleanup")
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-retired:
	default:
		t.Fatal("returned before owned ADB stopped")
	}
}
