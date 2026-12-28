package devices

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"droidharbor/internal/diagnostics"
)

const (
	defaultAutoRefreshReboot  = 4 * time.Second
	defaultAutoRefreshInitial = 5 * time.Second
	defaultAutoRefreshMax     = 60 * time.Second
)

type refreshSlot struct {
	auto   bool
	cancel context.CancelFunc
	done   chan struct{}
}

type autoRefreshTarget struct {
	fast bool
}

type autoRefreshWorker struct {
	cancel context.CancelFunc
	wake   chan struct{}
	fast   atomic.Bool
}

func (r *Registry) wakeAutoRefreshSignal() {
	if r.autoRefreshWake == nil {
		return
	}
	select {
	case r.autoRefreshWake <- struct{}{}:
	default:
	}
}

func (r *Registry) resetAutoRefresh(deviceID string) {
	if deviceID != "" {
		r.refreshMu.Lock()
		r.resetBackoff[deviceID] = true
		r.refreshMu.Unlock()
	}
	r.wakeAutoRefreshSignal()
}

func (r *Registry) cancelAutoRefresh(deviceID string) {
	r.refreshMu.Lock()
	if slot := r.activeRefreshes[deviceID]; slot != nil && slot.auto && slot.cancel != nil {
		slot.cancel()
	}
	delete(r.resetBackoff, deviceID)
	r.refreshMu.Unlock()
	r.wakeAutoRefreshSignal()
}

func (r *Registry) onRuntimePublished(deviceID string) {
	if r.rebootView != nil && r.rebootView(deviceID) == "rebooting" {
		r.resetAutoRefresh(deviceID)
		return
	}
	r.wakeAutoRefreshSignal()
}

func (r *Registry) acquireManualRefresh(ctx context.Context, deviceID string) (func(), error) {
	for {
		r.refreshMu.Lock()
		existing := r.activeRefreshes[deviceID]
		if existing == nil {
			slot := &refreshSlot{auto: false, done: make(chan struct{})}
			r.activeRefreshes[deviceID] = slot
			r.refreshMu.Unlock()
			return func() {
				r.refreshMu.Lock()
				if r.activeRefreshes[deviceID] == slot {
					delete(r.activeRefreshes, deviceID)
				}
				r.refreshMu.Unlock()
				close(slot.done)
				r.resetAutoRefresh(deviceID)
			}, nil
		}
		if existing.auto && existing.cancel != nil {
			existing.cancel()
		}
		done := existing.done
		r.refreshMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (r *Registry) tryAcquireAutoRefresh(parent context.Context, deviceID string) (context.Context, func(), bool) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	if r.activeRefreshes[deviceID] != nil {
		return nil, nil, false
	}
	attemptCtx, cancel := context.WithCancel(parent)
	slot := &refreshSlot{auto: true, cancel: cancel, done: make(chan struct{})}
	r.activeRefreshes[deviceID] = slot
	return attemptCtx, func() {
		cancel()
		r.refreshMu.Lock()
		if r.activeRefreshes[deviceID] == slot {
			delete(r.activeRefreshes, deviceID)
		}
		r.refreshMu.Unlock()
		close(slot.done)
	}, true
}

func (r *Registry) takeBackoffReset(deviceID string) bool {
	r.refreshMu.Lock()
	reset := r.resetBackoff[deviceID]
	if reset {
		delete(r.resetBackoff, deviceID)
	}
	r.refreshMu.Unlock()
	return reset
}

func (r *Registry) pruneBackoffResets(targets map[string]autoRefreshTarget) {
	r.refreshMu.Lock()
	for id := range r.resetBackoff {
		if _, needed := targets[id]; !needed {
			delete(r.resetBackoff, id)
		}
	}
	r.refreshMu.Unlock()
}

// autoRefreshLoop maintains one bounded background recovery worker per verified
// offline or degraded device so wireless reconnections and reboot recovery do
// not depend on a manual click.
func (r *Registry) autoRefreshLoop() {
	defer r.wg.Done()
	workers := make(map[string]*autoRefreshWorker)
	defer func() {
		for _, w := range workers {
			w.cancel()
		}
	}()
	for {
		r.syncAutoRefreshWorkers(workers)
		select {
		case <-r.ctx.Done():
			return
		case <-r.autoRefreshWake:
		}
	}
}

func (r *Registry) syncAutoRefreshWorkers(workers map[string]*autoRefreshWorker) {
	targets, err := r.autoRefreshTargets()
	if err != nil {
		if r.ctx.Err() == nil {
			r.logger.Error("device_auto_refresh_scan_failed", "cause", diagnostics.Cause(err))
		}
		return
	}
	for id, w := range workers {
		if _, needed := targets[id]; !needed {
			w.cancel()
			delete(workers, id)
		}
	}
	r.pruneBackoffResets(targets)
	for id, target := range targets {
		reset := r.takeBackoffReset(id)
		if existing := workers[id]; existing != nil {
			changed := existing.fast.Swap(target.fast) != target.fast
			if changed || reset {
				select {
				case existing.wake <- struct{}{}:
				default:
				}
			}
			continue
		}
		workerCtx, cancel := context.WithCancel(r.ctx)
		w := &autoRefreshWorker{cancel: cancel, wake: make(chan struct{}, 1)}
		w.fast.Store(target.fast)
		workers[id] = w
		r.wg.Add(1)
		go r.runAutoRefreshDevice(workerCtx, id, w)
	}
}

func (r *Registry) autoRefreshTargets() (map[string]autoRefreshTarget, error) {
	if r.db == nil {
		return nil, nil
	}
	r.mu.RLock()
	ready := r.ready
	r.mu.RUnlock()
	if !ready {
		return nil, nil
	}
	rows, err := r.db.QueryContext(r.ctx, `SELECT d.id,d.allocation_state,l.id,l.enabled,l.identity_evidence IS NOT NULL FROM devices d LEFT JOIN device_links l ON l.device_id=d.id WHERE d.removed_at IS NULL ORDER BY d.id,l.id`)
	if err != nil {
		return nil, err
	}
	type linkState struct {
		id          string
		enabled     bool
		hasEvidence bool
	}
	type deviceEntry struct {
		allocation string
		links      []linkState
	}
	entries := make(map[string]*deviceEntry)
	for rows.Next() {
		var deviceID, allocation string
		var linkID sql.NullString
		var enabled, hasEvidence sql.NullBool
		if err = rows.Scan(&deviceID, &allocation, &linkID, &enabled, &hasEvidence); err != nil {
			rows.Close()
			return nil, err
		}
		entry := entries[deviceID]
		if entry == nil {
			entry = &deviceEntry{allocation: allocation}
			entries[deviceID] = entry
		}
		if linkID.Valid {
			entry.links = append(entry.links, linkState{id: linkID.String, enabled: enabled.Bool, hasEvidence: hasEvidence.Bool})
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}

	targets := make(map[string]autoRefreshTarget)
	r.mu.RLock()
	stillReady := r.ready
	for deviceID, entry := range entries {
		if !stillReady {
			break
		}
		hasVerified, online, onlineIssue := false, false, false
		for _, link := range entry.links {
			if link.enabled && link.hasEvidence {
				hasVerified = true
			}
			if current := r.live[link.id]; current != nil && current.ctx.Err() == nil {
				online = true
				if r.issues[link.id] != "" && !current.displayPending {
					onlineIssue = true
				}
			}
		}
		if !hasVerified {
			continue
		}
		if !online || onlineIssue || entry.allocation == "reclaiming" {
			targets[deviceID] = autoRefreshTarget{}
		}
	}
	r.mu.RUnlock()
	if !stillReady {
		return nil, nil
	}
	if r.rebootView != nil {
		for deviceID := range targets {
			if r.rebootView(deviceID) == "rebooting" {
				targets[deviceID] = autoRefreshTarget{fast: true}
			}
		}
	}
	return targets, nil
}

func (r *Registry) runAutoRefreshDevice(ctx context.Context, deviceID string, w *autoRefreshWorker) {
	defer r.wg.Done()
	initial := r.autoRefreshInitial
	if initial <= 0 {
		initial = defaultAutoRefreshInitial
	}
	maxDelay := r.autoRefreshMax
	if maxDelay < initial {
		maxDelay = max(defaultAutoRefreshMax, initial)
	}
	rebootDelay := r.autoRefreshReboot
	if rebootDelay <= 0 {
		rebootDelay = defaultAutoRefreshReboot
	}

	backoff := initial
	nextWait := func() time.Duration {
		if w.fast.Load() {
			return rebootDelay
		}
		return backoff
	}
	timer := time.NewTimer(nextWait())
	defer timer.Stop()
	resetTimer := func(d time.Duration) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	lastFailureCode := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
			backoff = initial
			resetTimer(nextWait())
			continue
		case <-timer.C:
		}
		attemptCtx, release, ok := r.tryAcquireAutoRefresh(ctx, deviceID)
		if !ok {
			resetTimer(nextWait())
			continue
		}
		err := r.refreshDevice(attemptCtx, "", deviceID, true)
		preempted := attemptCtx.Err() != nil && ctx.Err() == nil
		release()
		if ctx.Err() != nil {
			return
		}
		if preempted {
			resetTimer(nextWait())
			continue
		}
		if err == nil {
			r.logger.Info("device_auto_refreshed", "deviceId", deviceID)
			lastFailureCode = ""
			backoff = initial
			r.wakeAutoRefreshSignal()
			resetTimer(nextWait())
			continue
		}
		code := "AUTO_REFRESH_FAILED"
		var devErr *Error
		if errors.As(err, &devErr) && devErr.Code != "" {
			code = devErr.Code
		}
		if code != lastFailureCode {
			r.logger.Warn("device_auto_refresh_failed", "deviceId", deviceID, "code", code, "cause", diagnostics.Cause(err))
			lastFailureCode = code
		}
		switch {
		case code == "IDENTITY_CONFLICT":
			backoff = maxDelay
			resetTimer(maxDelay)
		case w.fast.Load() && code != "DEVICE_UNAUTHORIZED":
			resetTimer(rebootDelay)
		default:
			backoff = min(backoff*2, maxDelay)
			resetTimer(backoff)
		}
	}
}
