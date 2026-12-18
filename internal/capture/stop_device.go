package capture

import (
	"context"
	"errors"
)

// StopDevice only stops this manager's journaled process; other scrcpy owners
// are deliberately outside this operation.
func (m *Manager) StopDevice(ctx context.Context, deviceID string) error {
	if err := m.StopActiveDevice(ctx, deviceID); err != nil && !errors.Is(err, ErrCleanupDeferred) {
		return err
	}
	complete, err := m.Recover(ctx, deviceID)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("owned capture cleanup is not confirmed")
	}
	return nil
}

// StopActiveDevice joins the in-process stream, including a startup already
// being cancelled. Old journal entries can be checked separately on recovery.
func (m *Manager) StopActiveDevice(ctx context.Context, deviceID string) error {
	m.mu.Lock()
	current := m.streams[deviceID]
	m.mu.Unlock()
	if current == nil {
		return nil
	}
	return current.Stop(ctx)
}
