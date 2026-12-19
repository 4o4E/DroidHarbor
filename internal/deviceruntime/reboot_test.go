package deviceruntime

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/devices"
	"droidharbor/internal/leases"
	"droidharbor/internal/storage"
)

const oldBoot = "12345678-1111-2222-3333-123456789abc"
const newBoot = "12345678-1111-2222-3333-123456789def"

type rebootFixture struct {
	phase   atomic.Int32
	calls   atomic.Int32
	change  chan struct{}
	command func(uint64) error
}

func (f *rebootFixture) ReadLink(ctx context.Context, id string) (leases.Link, context.Context, error) {
	phase := f.phase.Load()
	if phase == 1 {
		return leases.Link{}, nil, leases.ErrDeviceOffline
	}
	transport := uint64(42)
	if phase >= 2 {
		transport = 56
	}
	return leases.Link{DeviceID: id, LinkID: "usb", TransportID: transport, Generation: transport}, context.Background(), ctx.Err()
}
func (f *rebootFixture) HasLink(link leases.Link) bool {
	live, _, err := f.ReadLink(context.Background(), link.DeviceID)
	return err == nil && live == link
}
func (f *rebootFixture) PublishRuntime(string) {
	select {
	case f.change <- struct{}{}:
	default:
	}
}
func (f *rebootFixture) OnlineLinks() []leases.Link                    { return nil }
func (f *rebootFixture) Recover(context.Context, string) (bool, error) { return true, nil }
func (f *rebootFixture) Reboot(_ context.Context, transport uint64, authorize func() error) error {
	if err := authorize(); err != nil {
		return err
	}
	f.calls.Add(1)
	return f.command(transport)
}
func (f *rebootFixture) RunShell(_ context.Context, transport uint64, cmd string, _ int64, authorize func() error) (adb.ShellResult, error) {
	if err := authorize(); err != nil {
		return adb.ShellResult{}, err
	}
	phase := f.phase.Load()
	switch cmd {
	case bootProbe:
		boot, ready := oldBoot, "1"
		if transport == 56 {
			boot = newBoot
		}
		if phase == 2 {
			ready = ""
		}
		return adb.ShellResult{Stdout: []byte(boot + "\n" + ready + "\n")}, nil
	case lockProbe:
		switch phase {
		case 3:
			return adb.ShellResult{Stdout: []byte("    KeyguardServiceDelegate\n      showing=true\n")}, nil
		case 4:
			return adb.ShellResult{Stdout: []byte("    KeyguardServiceDelegate\n      showing=false\n")}, nil
		}
	}
	return adb.ShellResult{}, errors.New("unexpected diagnostic command")
}

func newRebootTest(t *testing.T, f *rebootFixture, quiesce func(context.Context, string) (func(), error)) *RebootManager {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "reboot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.Exec(`INSERT INTO devices(id,display_name,allocation_state,maintenance_requested) VALUES('phone','Fixture','available',0)`); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	leaseManager, err := leases.New(ctx, db, f, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leaseManager.Close() })
	m := newRebootManager(ctx, f, f, leaseManager, quiesce, logger)
	m.pollInterval = 5 * time.Millisecond
	t.Cleanup(m.Close)
	return m
}

func awaitRebootState(t *testing.T, m *RebootManager, f *rebootFixture, want string) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for m.view("phone") != want {
		select {
		case <-f.change:
		case <-timer.C:
			t.Fatalf("reboot state = %q, want %q", m.view("phone"), want)
		}
	}
}

func TestRebootKeepsSessionsPausedAcrossOfflineStartupAndLock(t *testing.T) {
	f := &rebootFixture{change: make(chan struct{}, 1)}
	cleanupStarted, allowDispatch, dispatched, resumed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.command = func(transport uint64) error {
		if transport != 42 {
			t.Errorf("sent reboot to transport %d", transport)
		}
		close(dispatched)
		f.phase.Store(1)
		return nil
	}
	m := newRebootTest(t, f, func(ctx context.Context, id string) (func(), error) {
		if id != "phone" {
			t.Errorf("quiescing wrong device %q", id)
		}
		close(cleanupStarted)
		select {
		case <-allowDispatch:
			return func() { close(resumed) }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	auth := func(context.Context) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- m.Reboot(ctx, "phone", 0, false, auth) }()
	<-cleanupStarted
	select {
	case <-dispatched:
		t.Fatal("dispatched before cleanup completed")
	default:
	}
	if err := m.Reboot(context.Background(), "phone", 0, false, auth); !errors.Is(err, leases.ErrDeviceRebooting) {
		t.Fatalf("parallel request: %v", err)
	}
	close(allowDispatch)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := m.Reboot(context.Background(), "phone", 0, false, auth); !errors.Is(err, leases.ErrDeviceRebooting) {
		t.Fatalf("request while offline: %v", err)
	}
	f.phase.Store(2)
	awaitRebootState(t, m, f, rebooting)
	f.phase.Store(3)
	awaitRebootState(t, m, f, waitingForUnlock)
	select {
	case <-resumed:
		t.Fatal("resumed before unlocking")
	default:
	}
	f.phase.Store(4)
	awaitRebootState(t, m, f, "")
	select {
	case <-resumed:
	default:
		t.Fatal("state cleared without resuming subsystems")
	}
	if got := f.calls.Load(); got != 1 {
		t.Fatalf("reboot commands sent: %d", got)
	}
}

func TestRebootStopsBeforeDispatchIfPowerCleanupFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	power := &worker{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	runtime := &Manager{
		workers: map[string]*worker{"phone": power},
		paused:  make(map[string]int),
		changes: make(chan struct{}, 1),
	}
	cleanupErr := errors.New("power process cleanup incomplete")
	go func() {
		<-ctx.Done()
		power.powerStopErr = cleanupErr
		close(power.done)
	}()
	fixture := &rebootFixture{command: func(uint64) error { return nil }}
	m := newRebootTest(t, fixture, runtime.PauseDevice)
	err := m.Reboot(context.Background(), "phone", 0, false, func(context.Context) error { return nil })
	var failure *devices.Error
	if !errors.As(err, &failure) || failure.Code != "REBOOT_CLEANUP_FAILED" || !errors.Is(failure.Cause, cleanupErr) {
		t.Fatalf("power cleanup failure lost: %v", err)
	}
	if fixture.calls.Load() != 0 || m.view("phone") != "" || runtime.paused["phone"] != 0 {
		t.Fatal("incomplete cleanup dispatched reboot or left device suspended")
	}
}

func TestRebootReportsFailureWithoutDispatchOrReplay(t *testing.T) {
	for _, tc := range []struct {
		name               string
		phase              int32
		cleanupErr, adbErr error
		code               string
		calls              int32
	}{
		{name: "offline", phase: 1, code: "DEVICE_DISCONNECTED"},
		{name: "cleanup", cleanupErr: errors.New("stuck diagnostic"), code: "REBOOT_CLEANUP_FAILED"},
		{name: "ADB unavailable", adbErr: errors.New("cannot dial"), code: "ADB_UNAVAILABLE", calls: 1},
		{name: "ADB rejection", adbErr: adb.ErrRebootRejected, code: "ADB_REBOOT_REJECTED", calls: 1},
		{name: "ADB missing acknowledgement", adbErr: adb.ErrRebootUnknown, code: "ADB_RESULT_UNKNOWN", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &rebootFixture{change: make(chan struct{}, 1), command: func(uint64) error { return tc.adbErr }}
			f.phase.Store(tc.phase)
			m := newRebootTest(t, f, func(context.Context, string) (func(), error) { return func() {}, tc.cleanupErr })
			auth := func(context.Context) error { return nil }
			err := m.Reboot(context.Background(), "phone", 0, false, auth)
			var deviceErr *devices.Error
			var leaseErr *leases.Error
			if !(errors.As(err, &deviceErr) && deviceErr.Code == tc.code || errors.As(err, &leaseErr) && leaseErr.Code == tc.code) {
				t.Fatalf("reboot = %v, want %s", err, tc.code)
			}
			if tc.adbErr == adb.ErrRebootUnknown {
				if err = m.Reboot(context.Background(), "phone", 0, false, auth); !errors.Is(err, leases.ErrDeviceRebooting) {
					t.Fatalf("unknown result did not block a second dispatch: %v", err)
				}
				f.phase.Store(4)
			}
			awaitRebootState(t, m, f, "")
			if f.calls.Load() != tc.calls {
				t.Fatalf("reboot command count = %d", f.calls.Load())
			}
		})
	}
}

func TestRebootWatchDoesNotTreatOldBootOrUnknownKeyguardAsRecovered(t *testing.T) {
	f := &rebootFixture{change: make(chan struct{}, 1), command: func(uint64) error { return nil }}
	m := newRebootTest(t, f, func(context.Context, string) (func(), error) { return func() {}, nil })
	m.observeTimeout = 20 * time.Millisecond
	if err := m.Reboot(context.Background(), "phone", 0, false, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	awaitRebootState(t, m, f, rebootNotObserved)
	if _, err := parseKeyguard("  KeyguardServiceDelegate\n    secure=false\n  trailing\n    showing=false\n"); err == nil {
		t.Fatal("unrelated showing field accepted as unlocked")
	}
	if err := m.Reboot(context.Background(), "missing", 0, false, func(context.Context) error { return nil }); err == nil {
		t.Fatal("reboot accepted for unregistered device")
	} else if e, ok := err.(*leases.Error); !ok || e.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unregistered device: %v", err)
	}
}
