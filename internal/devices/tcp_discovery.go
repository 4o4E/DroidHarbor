package devices

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	legacyADBPort = 5555
	maxScanHosts  = 4096
)

// TCPDiscovery only probes the device networks configured at deployment. The
// browser cannot supply a scan range; only the explicit connect action uses ADB.
type TCPDiscovery struct {
	targets []netip.Addr
	active  sync.Mutex
}

type TCPCandidate struct {
	Endpoint   string `json:"endpoint"`
	Registered bool   `json:"registered"`
}

func NewTCPDiscovery(config string) (*TCPDiscovery, error) {
	if strings.TrimSpace(config) == "" {
		return nil, nil
	}
	seen := make(map[netip.Addr]struct{})
	var targets []netip.Addr
	for _, entry := range strings.Split(config, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(entry))
		if err != nil || !prefix.Addr().Is4() || prefix.Bits() < 20 || prefix != prefix.Masked() {
			return nil, fmt.Errorf("每项须为 IPv4 网段地址（/20 到 /32）")
		}
		count := 1 << (32 - prefix.Bits())
		for addr, i := prefix.Addr(), 0; i < count; addr, i = addr.Next(), i+1 {
			if !addr.IsPrivate() {
				return nil, fmt.Errorf("仅支持私有 IPv4 网段")
			}
			if count > 2 && (i == 0 || i == count-1) {
				continue
			}
			if _, ok := seen[addr]; ok {
				continue
			}
			if len(targets) == maxScanHosts {
				return nil, fmt.Errorf("扫描范围最多包含 %d 个不同主机地址", maxScanHosts)
			}
			seen[addr] = struct{}{}
			targets = append(targets, addr)
		}
	}
	slices.SortFunc(targets, netip.Addr.Compare)
	return &TCPDiscovery{targets: targets}, nil
}

func (s *TCPDiscovery) allows(endpoint string) bool {
	addr, err := netip.ParseAddrPort(endpoint)
	if s == nil || err != nil || addr.Port() != legacyADBPort {
		return false
	}
	_, found := slices.BinarySearchFunc(s.targets, addr.Addr(), netip.Addr.Compare)
	return found
}

func (s *TCPDiscovery) scan(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) ([]TCPCandidate, error) {
	if !s.active.TryLock() {
		return nil, &Error{Code: "WIRELESS_SCAN_BUSY", Message: "正在扫描设备网段，请等待本次扫描结束", Status: 409}
	}
	defer s.active.Unlock()
	responded := make([]bool, len(s.targets))
	workers := min(64, len(s.targets))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(s.targets) && ctx.Err() == nil; i += workers {
				endpoint := netip.AddrPortFrom(s.targets[i], legacyADBPort)
				if conn, err := dial(ctx, "tcp4", endpoint.String()); err == nil {
					_ = conn.Close()
					responded[i] = true
				}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	candidates := make([]TCPCandidate, 0)
	for i, ok := range responded {
		if ok {
			endpoint := netip.AddrPortFrom(s.targets[i], legacyADBPort)
			candidates = append(candidates, TCPCandidate{Endpoint: endpoint.String()})
		}
	}
	return candidates, nil
}

func (r *Registry) ScanTCP(ctx context.Context, scan *TCPDiscovery) ([]TCPCandidate, error) {
	if scan == nil {
		return []TCPCandidate{}, nil
	}
	dialer := net.Dialer{Timeout: 250 * time.Millisecond}
	candidates, err := scan.scan(ctx, dialer.DialContext)
	if err != nil || len(candidates) == 0 {
		return candidates, err
	}
	registered, err := r.registeredEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	for i := range candidates {
		candidates[i].Registered = registered[candidates[i].Endpoint]
	}
	return candidates, nil
}

func (r *Registry) ConnectTCP(ctx context.Context, actorID, endpoint string, scan *TCPDiscovery) ([]Discovered, error) {
	if !scan.allows(endpoint) {
		return nil, &Error{Code: "INVALID_REQUEST", Message: "该地址不在配置的 5555 扫描范围内", Status: 422}
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	registered, err := r.registeredEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	if registered[endpoint] {
		return nil, &Error{Code: "DEVICE_LINK_DUPLICATE", Message: "该地址已登记，请在设备池刷新原设备", Status: 409}
	}
	return r.connectDiscoveredWireless(ctx, actorID, endpoint)
}
