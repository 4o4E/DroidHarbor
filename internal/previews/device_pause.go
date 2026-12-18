package previews

import "context"

// BlockDevice interrupts only this device's shared screenshot flights and
// discards its old previews, including when the same ADB link is still visible.
func (m *Manager) BlockDevice(ctx context.Context, deviceID string) (func(), error) {
	m.mu.Lock()
	m.blocked[deviceID] = true
	var pending []*flight
	for key, active := range m.flights {
		if key.link.DeviceID == deviceID {
			active.cancel()
			pending = append(pending, active)
		}
	}
	for key, entry := range m.entries {
		if key.link.DeviceID == deviceID {
			m.cacheSize -= len(entry.snapshot.JPEG)
			delete(m.entries, key)
		}
	}
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		for key := range m.lastStart {
			if key.link.DeviceID == deviceID {
				delete(m.lastStart, key)
			}
		}
		delete(m.blocked, deviceID)
		m.mu.Unlock()
	}
	for _, active := range pending {
		select {
		case <-active.done:
		case <-ctx.Done():
			return release, ctx.Err()
		}
	}
	return release, nil
}
