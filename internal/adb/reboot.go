package adb

import (
	"context"
	"errors"
	"fmt"

	"droidharbor/internal/diagnostics"
)

var (
	ErrRebootRejected = errors.New("ADB rejected reboot")
	ErrRebootUnknown  = errors.New("ADB reboot acknowledgement was not received")
)

// Reboot sends the same service as adb reboot. OKAY confirms acceptance, not
// a completed boot. Loss of the reply after dispatch must never cause a retry.
func (c *Client) Reboot(ctx context.Context, transportID uint64, authorize func() error) error {
	if transportID == 0 || authorize == nil {
		return errors.New("ADB reboot requires a transport and authorization")
	}
	conn, err := c.openTransport(ctx, transportID, authorize)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Keep authorization on the actual payload write, not just its prefix.
	if _, err = conn.Write([]byte("0007")); err != nil {
		return diagnostics.WrapStage("adb.reboot.write_length", err)
	}
	n, err := conn.Write([]byte("reboot:"))
	if err != nil && n < len("reboot:") {
		return diagnostics.WrapStage("adb.reboot.write_service", err)
	}
	if err == nil {
		err = readStatus(conn)
	}
	if err == nil {
		return nil
	}
	var rejected requestRejected
	if errors.As(err, &rejected) {
		return fmt.Errorf("%w: %w", ErrRebootRejected, err)
	}
	return fmt.Errorf("%w: %w", ErrRebootUnknown, err)
}
