package leases

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
)

var (
	ErrDeviceRebooting    = &Error{Code: "DEVICE_REBOOT_IN_PROGRESS", Message: "设备重启或恢复尚未结束", HTTPStatus: http.StatusConflict}
	ErrRebootLeaseChanged = &Error{Code: "REBOOT_LEASE_CHANGED", Message: "设备租约状态已变化，请重新确认重启", HTTPStatus: http.StatusConflict}
)

// RebootReservation separates non-disruptive preflight from retiring live ADB
// grants. Both cleanup and dispatch check the administrator's lease snapshot.
type RebootReservation struct {
	BeginCleanup func() error
	Check        func() error
	Release      func()
}

// ReserveDeviceReboot fences new claims and ADB grants without ending the
// lease or interrupting active connections if the boot probe fails.
func (m *Manager) ReserveDeviceReboot(ctx context.Context, deviceID string, generation int64, leased bool) (*RebootReservation, error) {
	validate := func() error {
		if m.closed || m.ctx.Err() != nil {
			return ErrClosed
		}
		m.expireLocked(ctx)
		var currentGeneration int64
		var currentLeased bool
		err := m.db.QueryRowContext(ctx, `SELECT generation, allocation_state='leased' FROM devices WHERE id=? AND removed_at IS NULL`, deviceID).Scan(&currentGeneration, &currentLeased)
		if errors.Is(err, sql.ErrNoRows) {
			return &Error{Code: "DEVICE_NOT_FOUND", Message: "设备不存在", HTTPStatus: http.StatusNotFound}
		}
		if err != nil {
			return domain(ErrStorage, err)
		}
		if currentGeneration != generation || currentLeased != leased {
			return ErrRebootLeaseChanged
		}
		if leased {
			for _, state := range m.leases {
				if state.lease.DeviceID == deviceID && state.lease.Generation == generation && state.lease.Status == LeaseActive {
					return nil
				}
			}
			return ErrRebootLeaseChanged
		}
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, inProgress := m.rebootingDevices[deviceID]; inProgress {
		return nil, ErrDeviceRebooting
	}
	if err := validate(); err != nil {
		return nil, err
	}
	m.rebootingDevices[deviceID] = struct{}{}
	return &RebootReservation{
		BeginCleanup: func() error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if err := validate(); err != nil {
				return err
			}
			for _, state := range m.leases {
				if state.lease.DeviceID == deviceID {
					cancelGrantContexts(state)
				}
			}
			return nil
		},
		Check: func() error {
			m.mu.Lock()
			defer m.mu.Unlock()
			return validate()
		},
		Release: func() {
			m.mu.Lock()
			delete(m.rebootingDevices, deviceID)
			m.mu.Unlock()
		},
	}, nil
}
