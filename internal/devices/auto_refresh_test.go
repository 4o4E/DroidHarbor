package devices

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/storage"
)

func startBackgroundWorkers(r *Registry) {
	r.wg.Add(2)
	go r.verifyInventory()
	go r.autoRefreshLoop()
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestAutoRefreshReconnectsOfflineWifiAndPreservesIntentAndAudit(t *testing.T) {
	const endpoint = "192.0.2.31:5555"
	var connected atomic.Bool
	var attempts atomic.Int32
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if connected.Load() {
				return endpoint + " device product:product model:Phone transport_id:31\n"
			}
			return ""
		case "host:connect:" + endpoint:
			if attempts.Add(1) < 3 {
				return "unable to connect to " + endpoint + ": Connection refused"
			}
			connected.Store(true)
			return "connected to " + endpoint
		case "host:mdns:services":
			return ""
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	registry.autoRefreshReboot = 20 * time.Millisecond
	registry.autoRefreshInitial = 25 * time.Millisecond
	registry.autoRefreshMax = 80 * time.Millisecond

	ctx := context.Background()
	entry, err := registry.Register(ctx, "admin", Registration{DisplayName: "rebooted wifi", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=?,observed_serial=?,enabled=1 WHERE id=?`, string(encoded), endpoint, entry.LinkID); err != nil {
		t.Fatal(err)
	}

	var initialAudit int
	if err = registry.db.QueryRow(`SELECT count(*) FROM operation_records`).Scan(&initialAudit); err != nil {
		t.Fatal(err)
	}
	viewsBefore, _, err := registry.List(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	versionBefore := viewsBefore[0].Version

	startBackgroundWorkers(registry)
	registry.wakeAutoRefreshSignal()

	waitForCondition(t, 2*time.Second, func() bool {
		views, _, err := registry.List(ctx, true)
		return err == nil && len(views) == 1 && views[0].ConnectionState == "online"
	}, "offline Wi-Fi device to auto-reconnect")

	views, _, err := registry.List(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	view := views[0]
	if !*view.MaintenanceRequested || view.AllocationState != "maintenance" {
		t.Fatalf("auto-refresh changed allocation intent: %+v", view)
	}
	if view.Version != versionBefore {
		t.Fatalf("same-endpoint auto-refresh bumped config version: got %q, want %q", view.Version, versionBefore)
	}
	var auditAfter int
	if err = registry.db.QueryRow(`SELECT count(*) FROM operation_records`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter != initialAudit {
		t.Fatalf("auto-refresh wrote %d audit rows", auditAfter-initialAudit)
	}
	afterCount := attempts.Load()
	time.Sleep(100 * time.Millisecond)
	if got := attempts.Load(); got != afterCount {
		t.Fatalf("auto-refresh kept connecting after device came online: %d -> %d", afterCount, got)
	}
}

func TestAutoRefreshUsesFastCadenceDuringRebootAndRelocatesMDNS(t *testing.T) {
	const oldEndpoint = "192.0.2.32:40001"
	const newEndpoint = "192.0.2.32:49999"
	var connectedNew atomic.Bool
	var advertiseNew atomic.Bool
	var oldAttempts atomic.Int32
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if connectedNew.Load() {
				return newEndpoint + " device product:product model:Phone transport_id:32\n"
			}
			return ""
		case "host:connect:" + oldEndpoint:
			if oldAttempts.Add(1) >= 2 {
				advertiseNew.Store(true)
			}
			return "unable to connect to " + oldEndpoint + ": Connection refused"
		case "host:mdns:services":
			if advertiseNew.Load() {
				return "adb-hardware-one-xyz _adb-tls-connect._tcp " + newEndpoint + "\n"
			}
			return ""
		case "host:connect:" + newEndpoint:
			connectedNew.Store(true)
			return "connected to " + newEndpoint
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	registry.autoRefreshReboot = 20 * time.Millisecond
	registry.autoRefreshInitial = 5 * time.Second
	registry.autoRefreshMax = 10 * time.Second

	var rebootState atomic.Value
	rebootState.Store("rebooting")
	registry.BindRebootView(func(id string) string {
		v, _ := rebootState.Load().(string)
		return v
	})

	ctx := context.Background()
	entry, err := registry.Register(ctx, "admin", Registration{DisplayName: "mdns reboot", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: oldEndpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=?,observed_serial=?,enabled=1 WHERE id=?`, string(encoded), oldEndpoint, entry.LinkID); err != nil {
		t.Fatal(err)
	}

	startBackgroundWorkers(registry)
	registry.PublishRuntime(entry.DeviceID)

	// Must recover well within the 5s normal initial interval because rebooting uses 20ms fast cadence.
	waitForCondition(t, 1500*time.Millisecond, func() bool {
		views, _, err := registry.List(ctx, true)
		return err == nil && len(views) == 1 && views[0].ConnectionState == "online"
	}, "rebooting Wi-Fi device to relocate via mDNS at fast cadence")

	var savedEndpoint string
	if err = registry.db.QueryRow(`SELECT endpoint FROM device_links WHERE id=?`, entry.LinkID).Scan(&savedEndpoint); err != nil {
		t.Fatal(err)
	}
	if savedEndpoint != newEndpoint {
		t.Fatalf("endpoint = %q, want %q", savedEndpoint, newEndpoint)
	}
}

func TestAutoRefreshIgnoresUnverifiedAndDoesNotUnquarantine(t *testing.T) {
	const unverifiedEndpoint = "192.0.2.33:5555"
	const quarantinedEndpoint = "192.0.2.34:5555"
	var unverifiedConnects atomic.Int32
	var quarantinedConnected atomic.Bool
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if quarantinedConnected.Load() {
				return quarantinedEndpoint + " device product:product model:Phone transport_id:34\n"
			}
			return ""
		case "host:connect:" + unverifiedEndpoint:
			unverifiedConnects.Add(1)
			return "connected to " + unverifiedEndpoint
		case "host:connect:" + quarantinedEndpoint:
			quarantinedConnected.Store(true)
			return "connected to " + quarantinedEndpoint
		case "host:mdns:services":
			return ""
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	registry.autoRefreshReboot = 20 * time.Millisecond
	registry.autoRefreshInitial = 20 * time.Millisecond
	registry.autoRefreshMax = 60 * time.Millisecond

	ctx := context.Background()
	if _, err := registry.Register(ctx, "admin", Registration{DisplayName: "unverified", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: unverifiedEndpoint}}); err != nil {
		t.Fatal(err)
	}
	quarantined, err := registry.Register(ctx, "admin", Registration{DisplayName: "quarantined", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: quarantinedEndpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=?,observed_serial=?,enabled=1 WHERE id=?`, string(encoded), quarantinedEndpoint, quarantined.LinkID); err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE devices SET allocation_state='quarantined' WHERE id=?`, quarantined.DeviceID); err != nil {
		t.Fatal(err)
	}

	startBackgroundWorkers(registry)
	registry.wakeAutoRefreshSignal()

	waitForCondition(t, 2*time.Second, func() bool {
		views, _, err := registry.List(ctx, true)
		if err != nil {
			return false
		}
		for _, v := range views {
			if v.ID == quarantined.DeviceID && v.ConnectionState == "online" {
				return true
			}
		}
		return false
	}, "quarantined device link to reconnect")

	time.Sleep(80 * time.Millisecond)
	if got := unverifiedConnects.Load(); got != 0 {
		t.Fatalf("auto-refresh connected unverified registration %d times", got)
	}
	var allocation string
	if err = registry.db.QueryRow(`SELECT allocation_state FROM devices WHERE id=?`, quarantined.DeviceID).Scan(&allocation); err != nil {
		t.Fatal(err)
	}
	if allocation != "quarantined" {
		t.Fatalf("auto-refresh changed quarantined allocation to %q", allocation)
	}
}

func TestManualRefreshPreemptsInFlightAutoRefresh(t *testing.T) {
	const endpoint = "192.0.2.35:5555"
	firstConnectStarted := make(chan struct{})
	firstConnectClosed := make(chan struct{})
	var connectCalls atomic.Int32
	var connected atomic.Bool

	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "preempt.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var serverWG sync.WaitGroup
	serverWG.Add(1)
	go func() {
		defer serverWG.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serverWG.Add(1)
			go func(c net.Conn) {
				defer serverWG.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				readService := func() (string, error) {
					var prefix [4]byte
					if _, err := io.ReadFull(c, prefix[:]); err != nil {
						return "", err
					}
					n, err := strconv.ParseUint(string(prefix[:]), 16, 16)
					if err != nil {
						return "", err
					}
					body := make([]byte, int(n))
					if _, err := io.ReadFull(c, body); err != nil {
						return "", err
					}
					return string(body), nil
				}
				service, err := readService()
				if err != nil {
					return
				}
				if strings.HasPrefix(service, "host:transport-id:") {
					_, _ = io.WriteString(c, "OKAY")
					cmd, err := readService()
					if err != nil {
						return
					}
					out := "hardware-one\nMaker\nPhone\nproduct\n15\n35\n"
					if cmd == "exec:dumpsys display" {
						out = "Logical Displays:\n  Display 0:\n    mBaseDisplayInfo=DisplayInfo{real 1080 x 2400, rotation 0}\n    mOverrideDisplayInfo=null\n"
					}
					_, _ = io.WriteString(c, "OKAY"+out)
					return
				}
				var payload string
				switch service {
				case "host:devices-l":
					if connected.Load() {
						payload = endpoint + " device product:product model:Phone transport_id:35\n"
					}
				case "host:connect:" + endpoint:
					if connectCalls.Add(1) == 1 {
						close(firstConnectStarted)
						// Block until the client closes this socket due to preemption cancellation.
						var buf [1]byte
						_, _ = c.Read(buf[:])
						close(firstConnectClosed)
						return
					}
					connected.Store(true)
					payload = "connected to " + endpoint
				}
				_, _ = fmt.Fprintf(c, "OKAY%04x%s", len(payload), payload)
			}(conn)
		}
	}()
	t.Cleanup(func() { listener.Close(); serverWG.Wait() })
	client, err := adb.NewClient(listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	registry := New(context.Background(), db, client, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
	t.Cleanup(func() { registry.Close() })
	registry.publish(nil, context.Background())
	registry.autoRefreshInitial = 15 * time.Millisecond
	registry.autoRefreshMax = 100 * time.Millisecond

	ctx := context.Background()
	entry, err := registry.Register(ctx, "admin", Registration{DisplayName: "preempted", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=?,observed_serial=?,enabled=1 WHERE id=?`, string(encoded), endpoint, entry.LinkID); err != nil {
		t.Fatal(err)
	}

	startBackgroundWorkers(registry)
	registry.wakeAutoRefreshSignal()

	select {
	case <-firstConnectStarted:
	case <-time.After(time.Second):
		t.Fatal("auto-refresh did not start")
	}

	manualCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err = registry.Refresh(manualCtx, "admin", entry.DeviceID); err != nil {
		t.Fatalf("manual refresh failed while preempting auto-refresh: %v", err)
	}
	select {
	case <-firstConnectClosed:
	case <-time.After(time.Second):
		t.Fatal("in-flight auto-refresh socket was not canceled on manual preemption")
	}
	if connectCalls.Load() < 2 {
		t.Fatalf("expected manual refresh to run its own connect, got %d calls", connectCalls.Load())
	}
}

func TestAutoRefreshBacksOffForUnreachableDevice(t *testing.T) {
	const endpoint = "192.0.2.36:5555"
	var mu sync.Mutex
	var timestamps []time.Time
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			return ""
		case "host:connect:" + endpoint:
			mu.Lock()
			timestamps = append(timestamps, time.Now())
			mu.Unlock()
			return "unable to connect to " + endpoint + ": Connection refused"
		case "host:mdns:services":
			return ""
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	registry.autoRefreshInitial = 30 * time.Millisecond
	registry.autoRefreshMax = 120 * time.Millisecond

	ctx := context.Background()
	entry, err := registry.Register(ctx, "admin", Registration{DisplayName: "unreachable", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=?,observed_serial=?,enabled=1 WHERE id=?`, string(encoded), endpoint, entry.LinkID); err != nil {
		t.Fatal(err)
	}

	startBackgroundWorkers(registry)
	registry.wakeAutoRefreshSignal()

	waitForCondition(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(timestamps) >= 3
	}, "three backoff attempts")

	mu.Lock()
	gap1 := timestamps[1].Sub(timestamps[0])
	gap2 := timestamps[2].Sub(timestamps[1])
	mu.Unlock()
	if gap2 <= gap1 {
		t.Fatalf("expected exponential backoff: gap1=%v gap2=%v", gap1, gap2)
	}
}
