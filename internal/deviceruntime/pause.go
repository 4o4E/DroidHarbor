package deviceruntime

import "context"

func (m *Manager) PauseDevice(ctx context.Context, deviceID string) (func(), error) {
	m.mu.Lock()
	m.paused[deviceID]++
	w := m.workers[deviceID]
	if w != nil {
		w.cancel()
	}
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		if m.paused[deviceID]--; m.paused[deviceID] == 0 {
			delete(m.paused, deviceID)
		}
		m.mu.Unlock()
		m.Notify()
	}
	if w != nil {
		select {
		case <-w.done:
			return release, w.powerStopErr
		case <-ctx.Done():
			return release, ctx.Err()
		}
	}
	return release, nil
}
