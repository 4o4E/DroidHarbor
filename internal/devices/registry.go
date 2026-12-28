// Package devices maintains verified device links; discovery alone never grants allocation.
package devices

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/diagnostics"
	"droidharbor/internal/events"
	"droidharbor/internal/leases"
)

type Evidence struct {
	Serial       string `json:"serial"`
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Product      string `json:"product"`
	Android      string `json:"android"`
	SDK          string `json:"sdk"`
}

// Hardware identity is the serial, model and product code. Manufacturer and
// Android version fields are informational, not proof of link ownership.
// Addresses and transport IDs are routing information, never device identity.
func (e Evidence) SameHardware(other Evidence) bool {
	return e.Serial == other.Serial && e.Model == other.Model && e.Product == other.Product
}

type Error struct {
	Code    string
	Message string
	Status  int
	Cause   error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Cause }

type liveLink struct {
	link           leases.Link
	serial         string
	evidence       Evidence
	ctx            context.Context
	cancel         context.CancelFunc
	displayPending bool
}

type inventoryUpdate struct {
	version uint64
	epoch   context.Context
}

type registeredLink struct {
	id, deviceID, endpoint, serial string
	evidence                       sql.NullString
	enabled                        bool
}

type Registry struct {
	db             *sql.DB
	client         *adb.Client
	logger         *slog.Logger
	timeout        time.Duration
	ctx            context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	updates        chan inventoryUpdate
	manager        *leases.Manager
	taskCleanup    func(context.Context, string) (bool, error)
	removalCleanup func(context.Context, string) (func(), error)
	events         *events.Bus
	runtimeView    func(string) *RuntimeInfo
	runtimeNotify  func()
	rebootView     func(string) string

	mutations            sync.Mutex
	displayMu            sync.Mutex
	displayReads         map[string]chan struct{}
	autoRefreshWake      chan struct{}
	autoRefreshReboot    time.Duration
	autoRefreshInitial   time.Duration
	autoRefreshMax       time.Duration
	refreshMu            sync.Mutex
	activeRefreshes      map[string]*refreshSlot
	resetBackoff         map[string]bool
	mu                   sync.RWMutex
	bootID               string
	version              uint64
	nextLink             uint64
	ready                bool
	epoch                context.Context
	unavailableAnnounced bool
	discovered           map[string]adb.Device
	ambiguous            map[string]bool
	live                 map[string]*liveLink
	issues               map[string]string
	configVersions       map[string]uint64
	linkStates           map[string]string
}

func New(ctx context.Context, db *sql.DB, client *adb.Client, logger *slog.Logger, timeout time.Duration) *Registry {
	lifetime, cancel := context.WithCancel(ctx)
	return &Registry{db: db, client: client, logger: logger, timeout: timeout, ctx: lifetime, cancel: cancel,
		updates: make(chan inventoryUpdate, 1), autoRefreshWake: make(chan struct{}, 1),
		autoRefreshReboot: defaultAutoRefreshReboot, autoRefreshInitial: defaultAutoRefreshInitial, autoRefreshMax: defaultAutoRefreshMax,
		activeRefreshes: make(map[string]*refreshSlot), resetBackoff: make(map[string]bool),
		discovered: make(map[string]adb.Device), ambiguous: make(map[string]bool),
		live: make(map[string]*liveLink), issues: make(map[string]string), configVersions: make(map[string]uint64), linkStates: make(map[string]string)}
}

// SetTaskCleanup must be called before constructing the lease authority, whose
// startup recovery can run before Registry.Start. A false completion result
// keeps allocation recovery pending without converting it to an error.
func (r *Registry) SetTaskCleanup(cleanup func(context.Context, string) (bool, error)) {
	r.taskCleanup = cleanup
}

// SetEvents binds the notification bus used for device snapshot invalidation.
func (r *Registry) SetEvents(bus *events.Bus) {
	r.mu.Lock()
	r.events = bus
	r.mu.Unlock()
}

// Start is called once after the lease authority is constructed, before HTTP is served.
func (r *Registry) Start(manager *leases.Manager) {
	r.mu.Lock()
	r.manager = manager
	r.bootID = manager.BootID()
	r.mu.Unlock()
	r.wg.Add(3)
	go r.watch()
	go r.verifyInventory()
	go r.autoRefreshLoop()
}

func (r *Registry) Close() error {
	r.cancel()
	r.wg.Wait()
	return nil
}

func (r *Registry) OnlineLinks() []leases.Link {
	r.mu.RLock()
	defer r.mu.RUnlock()
	links := make([]leases.Link, 0, len(r.live))
	for _, current := range r.live {
		if current.ctx.Err() == nil {
			links = append(links, current.link)
		}
	}
	return links
}

func (r *Registry) HasLink(link leases.Link) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	current := r.live[link.LinkID]
	return current != nil && current.link == link && current.ctx.Err() == nil
}

func (r *Registry) LinkContext(link leases.Link) (context.Context, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	current := r.live[link.LinkID]
	if current == nil || current.link != link || current.ctx.Err() != nil {
		return nil, &Error{Code: "DEVICE_DISCONNECTED", Message: "指定链路代次已失效", Status: 503}
	}
	return current.ctx, nil
}

func (r *Registry) Recover(ctx context.Context, deviceID string) (bool, error) {
	if r.taskCleanup != nil {
		complete, err := r.taskCleanup(ctx, deviceID)
		if err != nil {
			return false, err
		}
		if !complete {
			return false, nil
		}
	}
	r.mu.RLock()
	bootID := r.bootID
	r.mu.RUnlock()
	// Current-boot human/capture ownership is independent of AI leases and is
	// checked by the composite hook. Old-boot and task resources are never
	// assumed cleaned. Device presence is not itself a cleanup prerequisite.
	includeCapture := 0
	if r.taskCleanup == nil {
		includeCapture = 1
	}
	var outstanding bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM owned_resources WHERE device_id=? AND state!='cleaned' AND (owner_kind='task' OR boot_id!=? OR (?=1 AND owner_kind='device-capture')))`, deviceID, bootID, includeCapture).Scan(&outstanding); err != nil {
		return false, err
	}
	if outstanding {
		return false, &Error{Code: "RESOURCE_RECOVERY_REQUIRED", Message: "设备仍有尚未确认清理的平台资源", Status: 503}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, current := range r.live {
		if current.link.DeviceID == deviceID && current.ctx.Err() == nil {
			return true, nil
		}
	}
	return true, nil
}

func (r *Registry) watch() {
	defer r.wg.Done()
	for r.ctx.Err() == nil {
		epoch, cancel := context.WithCancel(r.ctx)
		tracker, err := r.client.Track(epoch)
		if err == nil {
			for {
				devices, nextErr := tracker.Next()
				if nextErr != nil {
					err = nextErr
					break
				}
				r.publish(devices, epoch)
			}
			err = errors.Join(err, tracker.Close())
		}
		cancel()
		r.mu.Lock()
		wasReady := r.ready
		r.ready = false
		announce := !r.unavailableAnnounced
		r.unavailableAnnounced = true
		r.version++
		r.epoch = r.ctx
		for id, current := range r.live {
			current.cancel()
			delete(r.live, id)
		}
		clear(r.discovered)
		clear(r.ambiguous)
		r.enqueueLocked()
		r.mu.Unlock()
		if r.ctx.Err() != nil {
			return
		}
		if wasReady {
			r.logger.Warn("adb_inventory_disconnected", "code", "ADB_UNAVAILABLE", "cause", diagnostics.Cause(err))
		} else if err != nil && announce {
			r.logger.Warn("adb_inventory_unavailable", "code", "ADB_UNAVAILABLE", "cause", diagnostics.Cause(err))
		}
		// Resubscription observes server state only; it never reconnects a
		// device, renews a lease, or replays an Android operation.
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (r *Registry) publish(devices []adb.Device, epoch context.Context) {
	r.mu.Lock()
	r.publishLocked(devices, epoch)
	r.mu.Unlock()
}

func (r *Registry) publishLocked(devices []adb.Device, epoch context.Context) {
	r.version++
	r.ready = true
	r.epoch = epoch
	r.unavailableAnnounced = false
	clear(r.discovered)
	clear(r.ambiguous)
	for _, device := range devices {
		if _, duplicate := r.discovered[device.Serial]; duplicate {
			r.ambiguous[device.Serial] = true
		}
		r.discovered[device.Serial] = device
	}
	// Invalidation happens in the reader, before any SQL or identity probes.
	// Slow metadata work cannot retain a known-dead transport generation.
	for id, current := range r.live {
		observed, found := r.discovered[current.serial]
		if !found || r.ambiguous[current.serial] || observed.State != "device" || observed.TransportID != current.link.TransportID {
			current.cancel()
			delete(r.live, id)
		}
	}
	r.enqueueLocked()
}

// A manual refresh keeps the tracker's lifetime and never overwrites a newer
// inventory generation with the result of a slower one-shot query.
func (r *Registry) refreshInventory(ctx context.Context) error {
	r.mu.RLock()
	ready, epoch, version := r.ready, r.epoch, r.version
	r.mu.RUnlock()
	if !ready {
		return &Error{Code: "ADB_UNAVAILABLE", Message: "ADB 设备发现尚未就绪", Status: 503}
	}
	devices, err := r.client.Devices(ctx)
	if err != nil {
		return &Error{Code: "ADB_UNAVAILABLE", Message: "无法读取 ADB 最新设备状态", Status: 503, Cause: err}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ready || epoch.Err() != nil {
		return &Error{Code: "ADB_UNAVAILABLE", Message: "ADB 设备发现连接已中断", Status: 503}
	}
	if r.version != version {
		return &Error{Code: "DEVICE_STATE_CHANGED", Message: "设备状态已变化，请重新同步", Status: 409}
	}
	r.publishLocked(devices, epoch)
	return nil
}

func (r *Registry) enqueueLocked() {
	if r.runtimeNotify != nil {
		r.runtimeNotify()
	}
	r.wakeAutoRefreshSignal()
	update := inventoryUpdate{version: r.version, epoch: r.epoch}
	select {
	case r.updates <- update:
	default:
		select {
		case <-r.updates:
		default:
		}
		select {
		case r.updates <- update:
		case <-r.ctx.Done():
		}
	}
}
func (r *Registry) notifyLocked(deviceID string) {
	if r.runtimeNotify != nil {
		r.runtimeNotify()
	}
	r.wakeAutoRefreshSignal()
	if r.events == nil {
		return
	}
	taskID := ""
	if r.manager != nil {
		taskID = r.manager.EventTask(deviceID)
	}
	if _, err := r.events.Publish(events.Change{EntityType: "device", EntityID: deviceID, DeviceID: deviceID, TaskID: taskID}); err != nil && !errors.Is(err, events.ErrClosed) {
		r.logger.Error("device_event_publish_failed", "code", "EVENT_PUBLISH_FAILED", "deviceId", deviceID, "cause", diagnostics.Cause(err))
	}
}

func (r *Registry) setLinkStateLocked(link registeredLink, state string) {
	if r.linkStates[link.id] == state {
		return
	}
	r.linkStates[link.id] = state
	r.notifyLocked(link.deviceID)
}

func (r *Registry) verifyInventory() {
	defer r.wg.Done()
	var update inventoryUpdate
	var timer *time.Timer
	var retryAt <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-r.ctx.Done():
			return
		case update = <-r.updates:
			if timer != nil {
				timer.Stop()
			}
		case <-retryAt:
		}
		retryAt = nil
		retry, err := r.verifySnapshot(update)
		if err != nil && update.epoch.Err() == nil {
			r.logger.Error("device_identity_refresh_failed", "code", "IDENTITY_UNAVAILABLE", "cause", diagnostics.Cause(err))
		}
		// During Android boot the ADB transport can be ready before the
		// identity and display services. Their recovery need not emit a new ADB snapshot.
		if retry && update.epoch.Err() == nil {
			if timer == nil {
				timer = time.NewTimer(2 * time.Second)
			} else {
				timer.Reset(2 * time.Second)
			}
			retryAt = timer.C
		}
	}
}

func (r *Registry) observeLinkLocked(serial, endpoint string) (adb.Device, string, bool, bool) {
	if observed, found := r.discovered[serial]; found {
		return observed, serial, true, r.ambiguous[serial]
	}
	if endpoint != "" && endpoint != serial {
		if observed, found := r.discovered[endpoint]; found {
			return observed, endpoint, true, r.ambiguous[endpoint]
		}
	}
	return adb.Device{}, serial, false, false
}

func (r *Registry) hasDiscoveredMDNS() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for serial := range r.discovered {
		normalized := strings.TrimSuffix(serial, ".")
		if strings.HasSuffix(normalized, "."+adb.MDNSConnect) || strings.HasSuffix(normalized, "."+adb.MDNSLegacy) {
			return true
		}
	}
	return false
}

func (r *Registry) verifySnapshot(update inventoryUpdate) (retry bool, err error) {
	rows, err := r.db.QueryContext(update.epoch, `SELECT id,device_id,endpoint,coalesce(observed_serial,endpoint),identity_evidence,enabled FROM device_links WHERE device_id IN (SELECT id FROM devices WHERE removed_at IS NULL) ORDER BY id`)
	if err != nil {
		return false, err
	}
	var registered []registeredLink
	for rows.Next() {
		var link registeredLink
		if err = rows.Scan(&link.id, &link.deviceID, &link.endpoint, &link.serial, &link.evidence, &link.enabled); err != nil {
			rows.Close()
			return false, err
		}
		registered = append(registered, link)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return false, err
	}
	for _, link := range registered {
		r.mu.Lock()
		if r.version != update.version || update.epoch.Err() != nil {
			r.mu.Unlock()
			return false, nil
		}
		observed, matchedSerial, found, ambiguous := r.observeLinkLocked(link.serial, link.endpoint)
		current := r.live[link.id]
		state := "offline"
		switch {
		case current != nil:
			state = "online"
		case !r.ready:
			state = "unavailable"
		case ambiguous:
			state = "identity-conflict"
		case found && (observed.State == "unauthorized" || observed.State == "authorizing"):
			state = "unauthorized"
		case found && observed.State == "device":
			state = "unverified"
			// Keep the last probe outcome until this transport is rechecked.
			if r.linkStates[link.id] == "identity-conflict" {
				state = "identity-conflict"
			}
		}
		r.setLinkStateLocked(link, state)
		r.mu.Unlock()
		if !link.enabled || !link.evidence.Valid || !found || ambiguous || observed.State != "device" || observed.TransportID == 0 {
			continue
		}
		newLink := current == nil
		if newLink {
			var expected Evidence
			if err = json.Unmarshal([]byte(link.evidence.String), &expected); err != nil {
				return retry, &Error{Code: "IDENTITY_INVALID", Message: "设备身份记录无效", Status: 503, Cause: err}
			}
			actual, probeErr := r.probe(update.epoch, observed.TransportID)
			r.mu.Lock()
			if r.version != update.version || update.epoch.Err() != nil {
				r.mu.Unlock()
				return false, nil
			}
			if probeErr != nil {
				if r.issues[link.id] != "暂时无法读取设备身份" {
					r.logger.Warn("device_identity_probe_unavailable", "deviceId", link.deviceID, "linkId", link.id, "cause", diagnostics.Cause(probeErr))
					r.issues[link.id] = "暂时无法读取设备身份"
					r.notifyLocked(link.deviceID)
				}
				retry = true
				r.mu.Unlock()
				continue
			}
			if !expected.SameHardware(actual) {
				r.issues[link.id] = "设备身份与登记记录不一致"
				r.setLinkStateLocked(link, "identity-conflict")
				r.mu.Unlock()
				continue
			}
			r.nextLink++
			linkCtx, cancel := context.WithCancel(update.epoch)
			current = &liveLink{link: leases.Link{DeviceID: link.deviceID, LinkID: link.id, TransportID: observed.TransportID, Generation: r.nextLink}, serial: matchedSerial, evidence: actual, ctx: linkCtx, cancel: cancel, displayPending: true}
			r.live[link.id] = current
			delete(r.issues, link.id)
			r.setLinkStateLocked(link, "online")
			r.mu.Unlock()
			if _, err = r.db.ExecContext(linkCtx, `UPDATE device_links SET last_seen_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), link.id); err != nil {
				if linkCtx.Err() != nil {
					continue
				}
				return retry, err
			}
			var reclaiming bool
			if err = r.db.QueryRowContext(linkCtx, `SELECT allocation_state='reclaiming' FROM devices WHERE id=?`, link.deviceID).Scan(&reclaiming); err != nil {
				if linkCtx.Err() != nil {
					continue
				}
				return retry, err
			}
			if reclaiming {
				if err = r.manager.RetryRecovery(linkCtx, link.deviceID); err != nil && linkCtx.Err() == nil && !errors.Is(err, leases.ErrConflict) {
					r.logger.Error("device_recovery_recheck_failed", "deviceId", link.deviceID, "code", "RECLAIM_FAILED", "cause", diagnostics.Cause(err))
				}
			}
		}
		if !current.displayPending {
			continue
		}
		screen, displayErr := r.readDisplay(current.ctx, current.evidence.Serial, current.link.TransportID)
		if current.ctx.Err() != nil {
			continue
		}
		if displayErr == nil {
			if err := saveScreenGeometry(current.ctx, r.db, link.deviceID, screen); err != nil {
				if current.ctx.Err() != nil {
					continue
				}
				return true, err
			}
		}
		r.mu.Lock()
		if r.version == update.version && current.ctx.Err() == nil {
			switch {
			case displayErr == nil:
				current.displayPending = false
				delete(r.issues, link.id)
				r.notifyLocked(link.deviceID)
			case r.issues[link.id] == "":
				r.logger.Error("device_display_info_failed", "deviceId", link.deviceID, "linkId", link.id, "code", "DISPLAY_INFO_UNAVAILABLE", "cause", diagnostics.Cause(displayErr))
				r.issues[link.id] = "读取屏幕尺寸失败"
				r.notifyLocked(link.deviceID)
			}
		}
		r.mu.Unlock()
		retry = retry || displayErr != nil
	}
	return retry, nil
}

var identityProperties = [...]string{"ro.serialno", "ro.product.manufacturer", "ro.product.model", "ro.product.device", "ro.build.version.release", "ro.build.version.sdk"}

var identityService = "exec:getprop " + strings.Join(identityProperties[:], "; getprop ")

func (r *Registry) probe(ctx context.Context, transportID uint64) (Evidence, error) {
	probeCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	const responseLimit = 4096
	failure := func(message, stage string, cause error) error {
		return &Error{Code: "IDENTITY_UNAVAILABLE", Message: message, Status: 503,
			Cause: diagnostics.WrapStage(fmt.Sprintf("identity.%s (transport %d)", stage, transportID), cause)}
	}
	stream, err := r.client.Open(probeCtx, transportID, identityService, probeCtx.Err)
	if err != nil {
		return Evidence{}, failure("无法读取设备身份", "open", errors.Join(err, probeCtx.Err()))
	}
	data, readErr := io.ReadAll(io.LimitReader(stream, responseLimit+1))
	closeErr := stream.Close()
	if readErr != nil || closeErr != nil {
		return Evidence{}, failure("设备身份响应不完整", "read", errors.Join(readErr, closeErr, probeCtx.Err()))
	}
	if len(data) > responseLimit {
		return Evidence{}, failure("设备身份响应不完整", "size", diagnostics.New(fmt.Sprintf("identity response exceeded %d bytes", responseLimit)))
	}
	values := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(values) != len(identityProperties) {
		return Evidence{}, failure("设备身份响应格式无效", "shape",
			diagnostics.New(fmt.Sprintf("expected %d property lines, got %d (%d bytes)", len(identityProperties), len(values), len(data))))
	}
	var invalid []string
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	for _, i := range [...]int{0, 2, 3} {
		property := identityProperties[i]
		switch values[i] {
		case "":
			invalid = append(invalid, property+" (empty)")
		case "unknown":
			invalid = append(invalid, property+" (unknown)")
		}
	}
	if len(invalid) > 0 {
		return Evidence{}, failure("设备未提供足够的可信身份属性", "properties", diagnostics.New(strings.Join(invalid, ", ")))
	}
	return Evidence{Serial: values[0], Manufacturer: values[1], Model: values[2], Product: values[3], Android: values[4], SDK: values[5]}, nil
}
