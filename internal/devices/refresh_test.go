package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/leases"
)

func TestManualRefreshPreservesNewerInventoryAndTrackerLifetime(t *testing.T) {
	for _, test := range []struct {
		name     string
		endEpoch bool
		code     string
	}{
		{name: "new transport wins", code: "DEVICE_STATE_CHANGED"},
		{name: "ended tracker stays ended", endEpoch: true, code: "ADB_UNAVAILABLE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			queried, respond, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(finished)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Error(err)
					return
				}
				var prefix [4]byte
				if _, err := io.ReadFull(conn, prefix[:]); err != nil {
					t.Error(err)
					return
				}
				n, err := strconv.ParseUint(string(prefix[:]), 16, 16)
				if err != nil {
					t.Error(err)
					return
				}
				service := make([]byte, int(n))
				if _, err := io.ReadFull(conn, service); err != nil {
					t.Error(err)
					return
				}
				if string(service) != "host:devices-l" {
					t.Error("manual refresh performed an unexpected ADB action")
					return
				}
				close(queried)
				select {
				case <-respond:
				case <-ctx.Done():
					return
				}
				payload := "phone\tdevice transport_id:7\n"
				if _, err := fmt.Fprintf(conn, "OKAY%04x%s", len(payload), payload); err != nil {
					t.Error(err)
				}
			}()
			t.Cleanup(func() { cancel(); listener.Close(); <-finished })
			client, err := adb.NewClient(listener.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			registry := New(ctx, nil, client, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
			defer registry.Close()
			epoch, endEpoch := context.WithCancel(ctx)
			defer endEpoch()
			registry.publish([]adb.Device{{Serial: "phone", State: "device", TransportID: 1}}, epoch)
			result := make(chan error, 1)
			go func() { result <- registry.refreshInventory(ctx) }()
			select {
			case <-queried:
			case err := <-result:
				t.Fatalf("query ended before the guarded interval: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var current context.Context
			if test.endEpoch {
				endEpoch()
			} else {
				registry.publish([]adb.Device{{Serial: "phone", State: "device", TransportID: 2}}, epoch)
				link := leases.Link{DeviceID: "device", LinkID: "link", TransportID: 2, Generation: 2}
				liveCtx, stop := context.WithCancel(epoch)
				defer stop()
				registry.mu.Lock()
				registry.live[link.LinkID] = &liveLink{link: link, serial: "phone", ctx: liveCtx, cancel: stop}
				registry.mu.Unlock()
				current = liveCtx
			}
			close(respond)
			var failure *Error
			select {
			case err := <-result:
				if !errors.As(err, &failure) || failure.Code != test.code {
					t.Fatalf("guard returned %v, want %s", err, test.code)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			registry.mu.RLock()
			transport := registry.discovered["phone"].TransportID
			registry.mu.RUnlock()
			if test.endEpoch {
				if transport != 1 || registry.epoch.Err() == nil {
					t.Fatal("one-shot query revived an ended tracker")
				}
			} else if transport != 2 || current.Err() != nil {
				t.Fatal("stale query replaced the current transport or canceled its authorization")
			}
		})
	}
}

func TestManualRefreshReconnectsSavedPhoneWithoutRebindingOrAllocating(t *testing.T) {
	for _, wrongPhone := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrongPhone=%t", wrongPhone), func(t *testing.T) {
			const endpoint = "192.0.2.8:43217"
			connected := false
			registry := wirelessRegistry(t, func(request string) string {
				switch request {
				case "host:devices-l":
					if connected {
						return endpoint + " device product:product model:Phone transport_id:8\n"
					}
					return ""
				case "host:connect:" + endpoint:
					connected = true
					return "connected to " + endpoint
				default:
					t.Errorf("unexpected ADB request %q", request)
					return ""
				}
			})
			ctx := context.Background()
			registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "saved phone", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
			if err != nil {
				t.Fatal(err)
			}
			evidence := Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"}
			if wrongPhone {
				evidence.Serial = "original-phone"
			}
			encoded, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=? WHERE id=?`, string(encoded), registered.LinkID); err != nil {
				t.Fatal(err)
			}
			err = registry.Refresh(ctx, "admin", registered.DeviceID)
			if wrongPhone {
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != "IDENTITY_CONFLICT" {
					t.Fatalf("saved address rebound to a different phone: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			views, _, err := registry.List(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			view := views[0]
			if !*view.MaintenanceRequested || view.AllocationState != "maintenance" {
				t.Fatalf("refresh enabled AI allocation: %+v", view)
			}
			if !wrongPhone && !view.Links[0].IdentityVerified {
				t.Fatal("reconnected phone was not identity-verified")
			}
			var saved string
			if err = registry.db.QueryRow(`SELECT identity_evidence FROM device_links WHERE id=?`, registered.LinkID).Scan(&saved); err != nil {
				t.Fatal(err)
			}
			var retained Evidence
			if err = json.Unmarshal([]byte(saved), &retained); err != nil || !retained.SameHardware(evidence) {
				t.Fatalf("refresh replaced the saved hardware identity: err=%v saved=%+v", err, retained)
			}
		})
	}
}

func TestManualRefreshRepairsOnlineDisplayMetadataWithoutInterruptingLiveLink(t *testing.T) {
	const serial = "saved-usb"
	registry := wirelessRegistry(t, func(request string) string {
		if request != "host:devices-l" {
			t.Errorf("unexpected ADB request %q", request)
		}
		return serial + " device product:product model:Phone transport_id:8\n"
	})
	ctx := context.Background()
	registry.publish([]adb.Device{{Serial: serial, State: "device", TransportID: 8}}, ctx)
	registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "phone", LinkRequest: LinkRequest{Kind: "usb", Endpoint: serial}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.Verify(ctx, "admin", registered.DeviceID, registered.LinkID); err != nil {
		t.Fatal(err)
	}
	if _, err = registry.verifySnapshot(inventoryUpdate{version: registry.version, epoch: ctx}); err != nil {
		t.Fatal(err)
	}
	links := registry.OnlineLinks()
	if len(links) != 1 {
		t.Fatalf("expected verified online device: %+v", links)
	}
	before := links[0]
	linkCtx, err := registry.LinkContext(before)
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce an online identity with a failed initial display observation.
	if _, err = registry.db.Exec(`UPDATE devices SET display_info=NULL WHERE id=?`, registered.DeviceID); err != nil {
		t.Fatal(err)
	}
	registry.mu.Lock()
	registry.issues[registered.LinkID] = "读取屏幕尺寸失败"
	registry.mu.Unlock()
	if err = registry.Refresh(ctx, "admin", registered.DeviceID); err != nil {
		t.Fatal(err)
	}
	if linkCtx.Err() != nil {
		t.Fatal("metadata refresh interrupted the current live context")
	}
	if _, err = registry.LinkContext(before); err != nil {
		t.Fatalf("metadata refresh replaced the current live generation: %v", err)
	}
	views, _, err := registry.List(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if views[0].ConnectionState != "online" || views[0].Links[0].LastError != "" || views[0].AllocationState != "maintenance" {
		t.Fatalf("metadata recovery lost online state, retained the error or changed allocation intent: %+v", views[0])
	}
	var width, height int
	if err = registry.db.QueryRow(`SELECT json_extract(display_info,'$.screen.width'),json_extract(display_info,'$.screen.height') FROM devices WHERE id=?`, registered.DeviceID).Scan(&width, &height); err != nil {
		t.Fatal(err)
	}
	if width != 1080 || height != 2400 {
		t.Fatalf("missing recovered screen geometry: %dx%d", width, height)
	}
}

func TestManualRefreshDisconnectsStaleOfflineWifiBeforeReconnecting(t *testing.T) {
	const endpoint = "192.0.2.9:5555"
	var disconnected bool
	var connectCalls int
	state := "offline"
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			return endpoint + " " + state + " product:product model:Phone transport_id:9\n"
		case "host:disconnect:" + endpoint:
			disconnected = true
			return "disconnected " + endpoint
		case "host:connect:" + endpoint:
			connectCalls++
			if !disconnected {
				return "already connected to " + endpoint
			}
			state = "device"
			return "connected to " + endpoint
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	ctx := context.Background()
	registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "stale wifi", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=? WHERE id=?`, string(encoded), registered.LinkID); err != nil {
		t.Fatal(err)
	}
	if err = registry.Refresh(ctx, "admin", registered.DeviceID); err != nil {
		t.Fatalf("refresh failed on stale offline wifi link: %v", err)
	}
	if !disconnected || connectCalls != 1 {
		t.Fatalf("expected targeted disconnect then single connect: disconnected=%t connectCalls=%d", disconnected, connectCalls)
	}
}

func TestManualRefreshWaitsForHandshakeAfterWifiConnect(t *testing.T) {
	const endpoint = "192.0.2.10:5555"
	connected := false
	readsAfterConnect := 0
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if !connected {
				return ""
			}
			readsAfterConnect++
			if readsAfterConnect == 1 {
				return endpoint + " authorizing transport_id:10\n"
			}
			return endpoint + " device product:product model:Phone transport_id:10\n"
		case "host:connect:" + endpoint:
			connected = true
			return "connected to " + endpoint
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	ctx := context.Background()
	registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "handshaking wifi", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	if err = registry.Refresh(ctx, "admin", registered.DeviceID); err != nil {
		t.Fatalf("refresh did not wait for post-connect handshake: %v", err)
	}
	if readsAfterConnect < 2 {
		t.Fatalf("expected handshake poll after authorizing state, got %d reads", readsAfterConnect)
	}
}

func TestManualRefreshTriesMultipleWifiLinksByLastSeenAndRecoversViaMDNS(t *testing.T) {
	const deadEndpoint = "192.0.2.11:40001"
	const newEndpoint = "192.0.2.11:49999"
	for _, wrongPhone := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrongPhone=%t", wrongPhone), func(t *testing.T) {
			connectedNew := false
			disconnectedNew := false
			registry := wirelessRegistry(t, func(request string) string {
				switch request {
				case "host:devices-l":
					if connectedNew && !disconnectedNew {
						return newEndpoint + " device product:product model:Phone transport_id:11\n"
					}
					return ""
				case "host:connect:" + deadEndpoint:
					return "unable to connect to " + deadEndpoint + ": Connection refused"
				case "host:mdns:services":
					return "adb-phone-1 _adb-tls-connect._tcp " + newEndpoint + "\n"
				case "host:connect:" + newEndpoint:
					connectedNew = true
					return "connected to " + newEndpoint
				case "host:disconnect:" + newEndpoint:
					disconnectedNew = true
					return "disconnected " + newEndpoint
				default:
					t.Errorf("unexpected ADB request %q", request)
					return ""
				}
			})
			ctx := context.Background()
			registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "mdns wifi", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: deadEndpoint}})
			if err != nil {
				t.Fatal(err)
			}
			expected := Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"}
			if wrongPhone {
				expected.Serial = "different-phone"
			}
			encoded, err := json.Marshal(expected)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=? WHERE id=?`, string(encoded), registered.LinkID); err != nil {
				t.Fatal(err)
			}
			err = registry.Refresh(ctx, "admin", registered.DeviceID)
			var endpoint string
			if scanErr := registry.db.QueryRow(`SELECT endpoint FROM device_links WHERE id=?`, registered.LinkID).Scan(&endpoint); scanErr != nil {
				t.Fatal(scanErr)
			}
			if wrongPhone {
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != "IDENTITY_CONFLICT" {
					t.Fatalf("mDNS mismatch error = %v, want IDENTITY_CONFLICT", err)
				}
				if !disconnectedNew {
					t.Fatal("mismatched mDNS candidate was not disconnected")
				}
				if endpoint != deadEndpoint {
					t.Fatalf("mismatched mDNS candidate overwrote endpoint to %q", endpoint)
				}
			} else {
				if err != nil {
					t.Fatalf("mDNS port recovery failed: %v", err)
				}
				if endpoint != newEndpoint {
					t.Fatalf("recovered endpoint = %q, want %q", endpoint, newEndpoint)
				}
			}
		})
	}
}

func TestManualRefreshTriesSecondaryWifiLinkWhenFirstFails(t *testing.T) {
	const oldEndpoint = "192.0.2.12:40001"
	const liveEndpoint = "192.0.2.12:5555"
	connectedLive := false
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if connectedLive {
				return liveEndpoint + " device product:product model:Phone transport_id:12\n"
			}
			return ""
		case "host:connect:" + oldEndpoint:
			return "unable to connect to " + oldEndpoint
		case "host:connect:" + liveEndpoint:
			connectedLive = true
			return "connected to " + liveEndpoint
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	ctx := context.Background()
	first, err := registry.Register(ctx, "admin", Registration{DisplayName: "dual wifi", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: oldEndpoint}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := registry.AddLink(ctx, "admin", first.DeviceID, LinkRequest{Kind: "wifi", Endpoint: liveEndpoint})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET last_seen_at=100 WHERE id=?`, first.LinkID); err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET last_seen_at=50 WHERE id=?`, second.LinkID); err != nil {
		t.Fatal(err)
	}
	if err = registry.Refresh(ctx, "admin", first.DeviceID); err != nil {
		t.Fatalf("refresh did not fall through to second saved Wi-Fi link: %v", err)
	}
	if !connectedLive {
		t.Fatal("secondary saved Wi-Fi link was never connected")
	}
}

func TestManualRefreshRelocatesToAlreadyConnectedWifiEndpointWithSameHardware(t *testing.T) {
	const oldEndpoint = "192.0.2.50:5555"
	const newEndpoint = "192.0.2.130:5555"
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			return newEndpoint + " device product:OP model:Phone device:product transport_id:26\n"
		default:
			t.Errorf("unexpected ADB request %q (should match already-connected transport without connecting dead IP)", request)
			return ""
		}
	})
	ctx := context.Background()
	registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "dhcp wifi", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: oldEndpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=? WHERE id=?`, string(encoded), registered.LinkID); err != nil {
		t.Fatal(err)
	}
	if err = registry.Refresh(ctx, "admin", registered.DeviceID); err != nil {
		t.Fatalf("refresh did not relocate to already-connected Wi-Fi endpoint: %v", err)
	}
	var endpoint, serial string
	if err = registry.db.QueryRow(`SELECT endpoint,coalesce(observed_serial,'') FROM device_links WHERE id=?`, registered.LinkID).Scan(&endpoint, &serial); err != nil {
		t.Fatal(err)
	}
	if endpoint != newEndpoint || serial != newEndpoint {
		t.Fatalf("relocated link = %q/%q, want %q", endpoint, serial, newEndpoint)
	}
}

func TestManualRefreshRecoversViaMDNSWhenBothIPAndPortChangedBySerialPrefix(t *testing.T) {
	const deadEndpoint = "192.0.2.50:40001"
	const newEndpoint = "192.0.2.99:49999"
	connectedNew := false
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if connectedNew {
				return newEndpoint + " device product:product model:Phone device:product transport_id:27\n"
			}
			return ""
		case "host:connect:" + deadEndpoint:
			return "unable to connect to " + deadEndpoint
		case "host:mdns:services":
			return "adb-hardware-one-abc123 _adb-tls-connect._tcp " + newEndpoint + "\n"
		case "host:connect:" + newEndpoint:
			connectedNew = true
			return "connected to " + newEndpoint
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	ctx := context.Background()
	registered, err := registry.Register(ctx, "admin", Registration{DisplayName: "dhcp mdns", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: deadEndpoint}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product", Android: "15", SDK: "35"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = registry.db.Exec(`UPDATE device_links SET identity_evidence=? WHERE id=?`, string(encoded), registered.LinkID); err != nil {
		t.Fatal(err)
	}
	if err = registry.Refresh(ctx, "admin", registered.DeviceID); err != nil {
		t.Fatalf("refresh did not recover changed IP+port via serial-prefixed mDNS: %v", err)
	}
	var endpoint string
	if err = registry.db.QueryRow(`SELECT endpoint FROM device_links WHERE id=?`, registered.LinkID).Scan(&endpoint); err != nil {
		t.Fatal(err)
	}
	if endpoint != newEndpoint {
		t.Fatalf("recovered endpoint = %q, want %q", endpoint, newEndpoint)
	}
}

func TestManualRefreshReconnectsSavedAddressWhenTentativeCandidateHasNoIdentity(t *testing.T) {
	const saved = "192.0.2.10:5555"
	const candidate = "192.0.2.11:5555"
	var connected bool
	registry := wirelessRegistryWithTransport(t, func(request string) string {
		switch request {
		case "host:devices-l":
			if connected {
				return saved + " device device:product transport_id:10\n"
			}
			return candidate + " device device:product transport_id:11\n"
		case "host:connect:" + saved:
			connected = true
			return "connected to " + saved
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	}, func(transport, _ string, output string) string {
		if transport == "host:transport-id:11" {
			return ""
		}
		return output
	})
	ctx := context.Background()
	entry, err := registry.Register(ctx, "admin", Registration{DisplayName: "saved phone", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: saved}})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := json.Marshal(Evidence{Serial: "hardware-one", Manufacturer: "Maker", Model: "Phone", Product: "product"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.db.Exec(`UPDATE device_links SET identity_evidence=? WHERE id=?`, string(evidence), entry.LinkID); err != nil {
		t.Fatal(err)
	}
	if err := registry.Refresh(ctx, "admin", entry.DeviceID); err != nil {
		t.Fatalf("tentative candidate stopped recovery of the saved address: %v", err)
	}
	link, _, err := registry.registered(ctx, entry.DeviceID, entry.LinkID)
	if err != nil || link.endpoint != saved || link.serial != saved {
		t.Fatalf("saved device did not reconnect at %s: link=%+v err=%v", saved, link, err)
	}
}

func TestSlowIdentityProbeDoesNotBlockAnotherDeviceChange(t *testing.T) {
	probing, release := make(chan struct{}), make(chan struct{})
	registry := wirelessRegistryWithTransport(t, func(request string) string {
		t.Errorf("unexpected ADB request %q", request)
		return ""
	}, func(_, command, output string) string {
		if command == identityService {
			close(probing)
			<-release
		}
		return output
	})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	slow, err := registry.Register(ctx, "admin", Registration{DisplayName: "slow USB", LinkRequest: LinkRequest{Kind: "usb", Endpoint: "slow"}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := registry.Register(ctx, "admin", Registration{DisplayName: "other USB", LinkRequest: LinkRequest{Kind: "usb", Endpoint: "other"}})
	if err != nil {
		t.Fatal(err)
	}
	registry.publish([]adb.Device{{Serial: "slow", State: "device", TransportID: 20}}, context.Background())
	verified := make(chan error, 1)
	go func() {
		_, err := registry.Verify(ctx, "admin", slow.DeviceID, slow.LinkID)
		verified <- err
	}()
	select {
	case <-probing:
	case err := <-verified:
		t.Fatalf("verification returned before the probe: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	added := make(chan error, 1)
	go func() {
		_, err := registry.AddLink(ctx, "admin", other.DeviceID, LinkRequest{Kind: "wifi", Endpoint: "192.0.2.12:5555"})
		added <- err
	}()
	select {
	case err := <-added:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("a slow probe blocked another device's link change")
	}
	select {
	case err := <-verified:
		t.Fatalf("verification escaped the gated probe: %v", err)
	default:
	}
	close(release)
	select {
	case err := <-verified:
		if err != nil {
			t.Fatalf("unrelated link change invalidated a still-current transport: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestRefreshLinkHandshakeDeadlineIsNotADBUnavailable(t *testing.T) {
	const endpoint = "192.0.2.12:5555"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// The ADB socket accepts TCP but never answers the first inventory query.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client, err := adb.NewClient(listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	registry := New(ctx, nil, client, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
	defer registry.Close()
	registry.publish(nil, ctx)
	observed, _, err := registry.waitForLinkReady(ctx, endpoint, endpoint, 40*time.Millisecond)
	if err != nil || observed.State == "device" || ctx.Err() != nil {
		t.Fatalf("only this link's handshake should time out: observed=%+v err=%v parent=%v", observed, err, ctx.Err())
	}
}
