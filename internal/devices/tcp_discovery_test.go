package devices

import (
	"context"
	"errors"
	"net"
	"reflect"
	"sort"
	"sync"
	"testing"
)

func TestTCPDiscoveryScansEveryConfiguredHostOnce(t *testing.T) {
	scanner, err := NewTCPDiscovery("192.168.67.22/31, 192.168.66.144/30, 192.168.66.145/32")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var dialed []string
	found, err := scanner.scan(context.Background(), func(_ context.Context, network, endpoint string) (net.Conn, error) {
		if network != "tcp4" {
			t.Errorf("unexpected protocol %s", network)
		}
		mu.Lock()
		dialed = append(dialed, endpoint)
		mu.Unlock()
		if endpoint == "192.168.66.146:5555" || endpoint == "192.168.67.22:5555" {
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		}
		return nil, errors.New("no listener")
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(dialed)
	if want := []string{"192.168.66.145:5555", "192.168.66.146:5555", "192.168.67.22:5555", "192.168.67.23:5555"}; !reflect.DeepEqual(dialed, want) {
		t.Fatalf("dialed %v, want %v", dialed, want)
	}
	if want := []TCPCandidate{{Endpoint: "192.168.66.146:5555"}, {Endpoint: "192.168.67.22:5555"}}; !reflect.DeepEqual(found, want) {
		t.Fatalf("found %v, want %v", found, want)
	}
}

func TestTCPDiscoveryRejectsConfiguredRangesOutsideBounds(t *testing.T) {
	for _, input := range []string{"8.8.8.0/24", "192.168.66.145/24", "192.168.0.0/19", "192.168.0.0/20,192.168.16.0/29", "fd00::/120", "10.0.0.0/24,"} {
		t.Run(input, func(t *testing.T) {
			if _, err := NewTCPDiscovery(input); err == nil {
				t.Fatalf("accepted a disallowed scan range %q", input)
			}
		})
	}
}

func TestTCPDiscoveryConnectsOnlyRequestedInRangeEndpoint(t *testing.T) {
	const endpoint = "192.168.66.145:5555"
	scanner, err := NewTCPDiscovery("192.168.66.0/24")
	if err != nil {
		t.Fatal(err)
	}
	var reads int
	registry := wirelessRegistry(t, func(request string) string {
		switch request {
		case "host:connect:" + endpoint:
			return "connected to " + endpoint
		case "host:devices-l":
			reads++
			if reads == 1 {
				return endpoint + " offline transport_id:5\n"
			}
			return endpoint + " device device:product transport_id:5\n"
		default:
			t.Errorf("unexpected ADB request %q", request)
			return ""
		}
	})
	ctx := context.Background()
	for _, forbidden := range []string{"192.168.67.145:5555", "192.168.66.145:5556", "192.168.66.255:5555"} {
		_, err := registry.ConnectTCP(ctx, "admin", forbidden, scanner)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "INVALID_REQUEST" {
			t.Fatalf("out of scope %s: %v", forbidden, err)
		}
	}
	found, err := registry.ConnectTCP(ctx, "admin", endpoint, scanner)
	if err != nil || len(found) != 1 || found[0].Serial != endpoint || found[0].State != "device" {
		t.Fatalf("explicit connection did not discover the selected transport: found=%+v err=%v", found, err)
	}
	entry, err := registry.Register(ctx, "admin", Registration{DisplayName: "known", LinkRequest: LinkRequest{Kind: "wifi", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.ConnectTCP(ctx, "admin", endpoint, scanner); err == nil {
		t.Fatalf("scan connection offered duplicate registration of %s", entry.DeviceID)
	}
}
