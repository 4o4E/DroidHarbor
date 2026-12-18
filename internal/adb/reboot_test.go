package adb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
)

func TestRebootUsesSelectedTransportAndClassifiesReply(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		want           error
	}{
		{"accepted", "OKAY", nil},
		{"rejected", "FAIL000edevice offline", ErrRebootRejected},
		{"lost acknowledgement", "", ErrRebootUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient(t, func(conn net.Conn) {
				if got := readTestService(t, conn); got != "host:transport-id:42" {
					t.Errorf("transport = %q", got)
					return
				}
				_, _ = io.WriteString(conn, "OKAY")
				if got := readTestService(t, conn); got != "reboot:" {
					t.Errorf("service = %q; expected native reboot", got)
					return
				}
				_, _ = io.WriteString(conn, tc.response)
			})
			if err := client.Reboot(context.Background(), 42, func() error { return nil }); !errors.Is(err, tc.want) {
				t.Fatalf("Reboot = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRebootRechecksAuthorizationBeforePayload(t *testing.T) {
	denied := errors.New("authorization revoked")
	observed := make(chan error, 1)
	client := testClient(t, func(conn net.Conn) {
		_ = readTestService(t, conn)
		_, _ = io.WriteString(conn, "OKAY")
		var request [11]byte
		n, err := io.ReadFull(conn, request[:])
		if n != 4 || err != io.ErrUnexpectedEOF || string(request[:n]) != "0007" {
			observed <- fmt.Errorf("unexpected request %q, %v", request[:n], err)
			return
		}
		observed <- nil
	})
	checks := 0
	err := client.Reboot(context.Background(), 42, func() error {
		checks++
		if checks == 5 { // initial, transport length/payload, service length/payload
			return denied
		}
		return nil
	})
	if !errors.Is(err, denied) || errors.Is(err, ErrRebootUnknown) {
		t.Fatalf("dispatch returned %v", err)
	}
	if err := <-observed; err != nil {
		t.Fatal(err)
	}
}
