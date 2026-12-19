package deviceruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/devices"
	"droidharbor/internal/diagnostics"
	"droidharbor/internal/leases"
)

const (
	rebooting           = "rebooting"
	waitingForUnlock    = "waiting_for_unlock"
	recoveryUnconfirmed = "recovery_unconfirmed"
	rebootNotObserved   = "not_observed"
	bootProbe           = "cat /proc/sys/kernel/random/boot_id && getprop sys.boot_completed"
	lockProbe           = "dumpsys -t 2 window policy"
)

type rebootADB interface {
	Reboot(context.Context, uint64, func() error) error
	RunShell(context.Context, uint64, string, int64, func() error) (adb.ShellResult, error)
}

type rebootLinks interface {
	ReadLink(context.Context, string) (leases.Link, context.Context, error)
	HasLink(leases.Link) bool
	PublishRuntime(string)
}

type RebootManager struct {
	ctx                          context.Context
	cancel                       context.CancelFunc
	links                        rebootLinks
	adb                          rebootADB
	leases                       *leases.Manager
	quiesce                      func(context.Context, string) (func(), error)
	logger                       *slog.Logger
	pollInterval, observeTimeout time.Duration
	mu                           sync.Mutex
	states                       map[string]string
	workers                      sync.WaitGroup
}

func NewRebootManager(ctx context.Context, registry *devices.Registry, client *adb.Client, leaseManager *leases.Manager, quiesce func(context.Context, string) (func(), error), logger *slog.Logger) *RebootManager {
	m := newRebootManager(ctx, registry, client, leaseManager, quiesce, logger)
	registry.BindRebootView(m.view)
	return m
}

func newRebootManager(ctx context.Context, links rebootLinks, client rebootADB, leaseManager *leases.Manager, quiesce func(context.Context, string) (func(), error), logger *slog.Logger) *RebootManager {
	lifetime, cancel := context.WithCancel(ctx)
	return &RebootManager{ctx: lifetime, cancel: cancel, links: links, adb: client, leases: leaseManager, quiesce: quiesce, logger: logger,
		pollInterval: 3 * time.Second, observeTimeout: 2 * time.Minute, states: make(map[string]string)}
}

func (m *RebootManager) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.workers.Wait()
}

func (m *RebootManager) view(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.states[id]
}

func (m *RebootManager) setState(id, state string) {
	m.mu.Lock()
	changed := m.states[id] != state
	if state == "" {
		delete(m.states, id)
	} else {
		m.states[id] = state
	}
	m.mu.Unlock()
	if changed {
		m.links.PublishRuntime(id)
	}
}

// Reboot is synchronous through the ADB acknowledgement. After a request could
// have reached Android, reconciliation belongs to the platform, not the HTTP caller.
func (m *RebootManager) Reboot(ctx context.Context, id string, generation int64, leased bool, authorizeAdmin func(context.Context) error) error {
	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return leases.ErrClosed
	}
	m.workers.Add(1)
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	stop := context.AfterFunc(m.ctx, cancel)
	defer func() { stop(); cancel() }()

	reservation, err := m.leases.ReserveDeviceReboot(ctx, id, generation, leased)
	if err != nil {
		m.workers.Done()
		return err
	}
	var resume func()
	stateChanged, observing := false, false
	defer func() {
		if !observing {
			if resume != nil && m.ctx.Err() == nil {
				resume()
			}
			if stateChanged {
				m.setState(id, "")
			}
			reservation.Release()
			m.workers.Done()
		}
	}()
	link, linkCtx, err := m.links.ReadLink(ctx, id)
	if err != nil {
		return err
	}
	checkLink := func() error {
		if linkCtx.Err() != nil || !m.links.HasLink(link) {
			return leases.ErrDeviceOffline
		}
		return ctx.Err()
	}
	boot, _, err := m.readBoot(ctx, link, checkLink)
	if err != nil {
		return rebootError("ADB_UNAVAILABLE", "无法读取当前 ADB 链路的 Android 启动标识", err)
	}
	if err = authorizeAdmin(ctx); err != nil {
		return err
	}
	if err = reservation.BeginCleanup(); err != nil {
		return err
	}
	m.setState(id, rebooting)
	stateChanged = true
	resume, err = m.quiesce(ctx, id)
	if err != nil {
		return rebootError("REBOOT_CLEANUP_FAILED", "未能结束设备现有会话，未发送重启指令", err)
	}
	var authErr error
	authorize := func() error {
		if authErr = checkLink(); authErr == nil {
			authErr = authorizeAdmin(ctx)
		}
		if authErr == nil {
			authErr = reservation.Check()
		}
		return authErr
	}
	err = m.adb.Reboot(ctx, link.TransportID, authorize)
	if authErr != nil {
		return authErr
	}
	if err != nil && !errors.Is(err, adb.ErrRebootUnknown) {
		if errors.Is(err, adb.ErrRebootRejected) {
			return rebootError("ADB_REBOOT_REJECTED", "ADB 拒绝设备重启", err)
		}
		return rebootError("ADB_UNAVAILABLE", "当前 ADB 链路无法派发重启指令", err)
	}

	observing = true
	go func() {
		defer m.workers.Done()
		state := m.observe(id, boot)
		if m.ctx.Err() == nil {
			resume()
			m.setState(id, state)
		}
		reservation.Release()
	}()
	if err != nil {
		return rebootError("ADB_RESULT_UNKNOWN", "未收到 ADB 重启确认，平台正在核对设备状态，请勿重复提交", err)
	}
	m.logger.Info("device_reboot_accepted", "deviceId", id, "linkId", link.LinkID)
	return nil
}

func (m *RebootManager) observe(id, oldBoot string) string {
	deadline := time.Now().Add(m.observeTimeout)
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return ""
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(m.ctx, 4*time.Second)
		boot, complete, locked, err := m.probeRecovery(ctx, id, oldBoot)
		cancel()
		var missing *devices.Error
		if errors.As(err, &missing) && missing.Status == http.StatusNotFound {
			return ""
		}
		switch {
		case err == nil && boot != oldBoot && complete && !locked:
			m.logger.Info("device_reboot_recovered", "deviceId", id)
			return ""
		case err == nil && boot != oldBoot && complete && locked:
			m.setState(id, waitingForUnlock)
		case time.Now().Before(deadline):
			m.setState(id, rebooting)
		case err == nil && boot == oldBoot && complete:
			m.logger.Warn("device_reboot_not_observed", "deviceId", id)
			return rebootNotObserved
		default:
			if m.view(id) != recoveryUnconfirmed {
				m.logger.Warn("device_reboot_recovery_unconfirmed", "deviceId", id, "cause", diagnostics.Cause(err))
			}
			m.setState(id, recoveryUnconfirmed)
		}
	}
}

func (m *RebootManager) probeRecovery(ctx context.Context, id, oldBoot string) (boot string, complete, locked bool, err error) {
	link, linkCtx, err := m.links.ReadLink(ctx, id)
	if err != nil {
		return "", false, false, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(linkCtx, cancel)
	defer func() { stop(); cancel() }()
	check := func() error {
		if !m.links.HasLink(link) {
			return leases.ErrDeviceOffline
		}
		return ctx.Err()
	}
	boot, complete, err = m.readBoot(ctx, link, check)
	if err != nil || !complete || boot == oldBoot {
		return boot, complete, false, err
	}
	out, err := m.adb.RunShell(ctx, link.TransportID, lockProbe, 256<<10, check)
	if err != nil {
		return boot, complete, false, err
	}
	if out.ExitCode != 0 {
		return boot, complete, false, errors.New("Android keyguard query failed")
	}
	locked, err = parseKeyguard(string(out.Stdout))
	if err == nil {
		err = check()
	}
	return boot, complete, locked, err
}

func (m *RebootManager) readBoot(ctx context.Context, link leases.Link, check func() error) (string, bool, error) {
	out, err := m.adb.RunShell(ctx, link.TransportID, bootProbe, 128, check)
	if err != nil {
		return "", false, err
	}
	boot, ready, _ := strings.Cut(strings.TrimSpace(string(out.Stdout)), "\n")
	var uuid [16]byte
	if out.ExitCode != 0 || len(boot) != 36 || boot[8] != '-' || boot[13] != '-' || boot[18] != '-' || boot[23] != '-' {
		return "", false, errors.New("Android boot identifier is unavailable")
	}
	if n, err := hex.Decode(uuid[:], []byte(strings.ReplaceAll(boot, "-", ""))); err != nil || n != len(uuid) {
		return "", false, errors.New("Android boot identifier is invalid")
	}
	return boot, strings.TrimSpace(ready) == "1", check()
}

// KeyguardServiceDelegate reports the displayed lock screen even for a device
// that only requires a swipe. A missing field is unknown, never unlocked.
func parseKeyguard(output string) (bool, error) {
	indent := -1
	for line := range strings.SplitSeq(output, "\n") {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		width := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent < 0 {
			if text == "KeyguardServiceDelegate" {
				indent = width
			}
			continue
		}
		if width <= indent {
			break
		}
		switch text {
		case "showing=true":
			return true, nil
		case "showing=false":
			return false, nil
		}
	}
	return false, errors.New("Android keyguard state is unrecognized")
}

func rebootError(code, message string, cause error) error {
	return &devices.Error{Code: code, Message: message, Status: http.StatusServiceUnavailable, Cause: cause}
}
