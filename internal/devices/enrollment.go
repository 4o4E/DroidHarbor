package devices

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"droidharbor/internal/adb"
	"droidharbor/internal/diagnostics"
	"droidharbor/internal/identity"
)

type LinkRequest struct {
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
}

type Registration struct {
	DisplayName string `json:"displayName"`
	LinkRequest
}

type Registered struct {
	DeviceID string `json:"deviceId"`
	LinkID   string `json:"linkId"`
}

func validateLink(request LinkRequest) error {
	if request.Endpoint == "" || strings.ContainsAny(request.Endpoint, " \t\r\n\x00") {
		return &Error{Code: "INVALID_REQUEST", Message: "设备 endpoint 无效", Status: 422}
	}
	switch request.Kind {
	case "usb":
		return nil
	case "wifi":
		host, port, err := net.SplitHostPort(request.Endpoint)
		if err == nil && host != "" {
			number, parseErr := strconv.ParseUint(port, 10, 16)
			if parseErr == nil && number > 0 {
				return nil
			}
		}
	}
	return &Error{Code: "INVALID_REQUEST", Message: "链路必须为 USB serial 或含端口的 Wi-Fi 地址", Status: 422}
}

// Register only records administrator intent. A discovered endpoint is never
// opened or made allocatable until explicit identity verification succeeds.
func (r *Registry) Register(ctx context.Context, actorID string, request Registration) (Registered, error) {
	request.DisplayName = strings.TrimSpace(request.DisplayName)
	if request.DisplayName == "" || utf8.RuneCountInString(request.DisplayName) > 120 {
		return Registered{}, &Error{Code: "INVALID_REQUEST", Message: "设备名称须为 1 至 120 个字符", Status: 422}
	}
	if err := validateLink(request.LinkRequest); err != nil {
		return Registered{}, err
	}
	r.mutations.Lock()
	defer r.mutations.Unlock()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Registered{}, err
	}
	defer tx.Rollback()
	if err = unusedEndpoint(ctx, tx, request.Endpoint); err != nil {
		return Registered{}, err
	}
	result := Registered{DeviceID: identity.Secret(), LinkID: identity.Secret()}
	if _, err = tx.ExecContext(ctx, `INSERT INTO devices(id,display_name,allocation_state) VALUES(?,?,'maintenance')`, result.DeviceID, request.DisplayName); err != nil {
		return Registered{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO device_links(id,device_id,kind,endpoint) VALUES(?,?,?,?)`, result.LinkID, result.DeviceID, request.Kind, request.Endpoint); err != nil {
		return Registered{}, err
	}
	if err = record(ctx, tx, actorID, result.DeviceID, result.LinkID, "device.register"); err != nil {
		return Registered{}, err
	}
	if err = tx.Commit(); err != nil {
		return Registered{}, err
	}
	r.changed(result.DeviceID)
	return result, nil
}

func (r *Registry) AddLink(ctx context.Context, actorID, deviceID string, request LinkRequest) (Registered, error) {
	if err := validateLink(request); err != nil {
		return Registered{}, err
	}
	r.mutations.Lock()
	defer r.mutations.Unlock()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Registered{}, err
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM devices WHERE id=? AND removed_at IS NULL)`, deviceID).Scan(&exists); err != nil {
		return Registered{}, err
	}
	if !exists {
		return Registered{}, &Error{Code: "DEVICE_NOT_FOUND", Message: "设备不存在", Status: 404}
	}
	if err = unusedEndpoint(ctx, tx, request.Endpoint); err != nil {
		return Registered{}, err
	}
	result := Registered{DeviceID: deviceID, LinkID: identity.Secret()}
	if _, err = tx.ExecContext(ctx, `INSERT INTO device_links(id,device_id,kind,endpoint) VALUES(?,?,?,?)`, result.LinkID, deviceID, request.Kind, request.Endpoint); err != nil {
		return Registered{}, err
	}
	if err = record(ctx, tx, actorID, deviceID, result.LinkID, "device.link.add"); err != nil {
		return Registered{}, err
	}
	if err = tx.Commit(); err != nil {
		return Registered{}, err
	}
	r.changed(deviceID)
	return result, nil
}

type LinkPatch struct {
	Version  string `json:"version"`
	Endpoint string `json:"endpoint"`
}

// Changing a wireless address preserves device/link identity, but withdraws
// the old transport. The new endpoint must be explicitly verified against the
// retained hardware evidence before it can serve the existing lease again.
func (r *Registry) PatchLink(ctx context.Context, actorID, deviceID, linkID string, patch LinkPatch) error {
	if err := validateLink(LinkRequest{Kind: "wifi", Endpoint: patch.Endpoint}); err != nil {
		return err
	}
	r.mutations.Lock()
	defer r.mutations.Unlock()
	link, kind, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return err
	}
	if kind != "wifi" {
		return &Error{Code: "INVALID_REQUEST", Message: "只有 Wi-Fi 链路支持更新连接地址", Status: 422}
	}
	r.mu.RLock()
	matches := patch.Version != "" && patch.Version == r.configVersionLocked(deviceID)
	r.mu.RUnlock()
	if !matches {
		return &Error{Code: "VERSION_CONFLICT", Message: "设备配置已变化，请刷新后重试", Status: 409}
	}
	if patch.Endpoint == link.endpoint {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = unusedEndpoint(ctx, tx, patch.Endpoint); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE device_links SET endpoint=?,observed_serial=NULL,enabled=0 WHERE id=?`, patch.Endpoint, linkID); err != nil {
		return err
	}
	if err = record(ctx, tx, actorID, deviceID, linkID, "device.link.update"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.version++
	r.configVersions[deviceID]++
	if old := r.live[linkID]; old != nil {
		old.cancel()
		delete(r.live, linkID)
	}
	delete(r.issues, linkID)
	delete(r.linkStates, linkID)
	r.notifyLocked(deviceID)
	if r.ready {
		r.enqueueLocked()
	}
	return nil
}

func unusedEndpoint(ctx context.Context, tx *sql.Tx, endpoint string) error {
	// A previously removed registration cannot reserve an address for a new one.
	if _, err := tx.ExecContext(ctx, `DELETE FROM device_links WHERE endpoint=? AND device_id IN (SELECT id FROM devices WHERE removed_at IS NOT NULL)`, endpoint); err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM device_links WHERE endpoint=?)`, endpoint).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return &Error{Code: "ENDPOINT_REGISTERED", Message: "该 endpoint 已登记，请使用已有链路", Status: 409}
	}
	return nil
}

func record(ctx context.Context, tx *sql.Tx, actorID, deviceID, linkID, kind string) error {
	details, err := json.Marshal(struct {
		LinkID string `json:"linkId,omitempty"`
	}{linkID})
	if err != nil {
		return err
	}
	now := time.Now().UTC().UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT INTO operation_records(id,actor_kind,actor_id,device_id,kind,status,created_at,finished_at,result_code,safe_details) VALUES(?,'admin',?,?,?,'succeeded',?,?,'OK',?)`, identity.Secret(), actorID, deviceID, kind, now, now, string(details))
	return err
}

func (r *Registry) changed(deviceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configVersions[deviceID]++
	r.version++
	r.notifyLocked(deviceID)
	if r.ready {
		r.enqueueLocked()
	}
}

func (r *Registry) recheck(deviceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.version++
	r.notifyLocked(deviceID)
	if r.ready {
		r.enqueueLocked()
	}
}

func (r *Registry) registered(ctx context.Context, deviceID, linkID string) (registeredLink, string, error) {
	var link registeredLink
	var kind string
	err := r.db.QueryRowContext(ctx, `SELECT id,device_id,endpoint,coalesce(observed_serial,endpoint),identity_evidence,enabled,kind FROM device_links WHERE id=? AND device_id=?`, linkID, deviceID).Scan(&link.id, &link.deviceID, &link.endpoint, &link.serial, &link.evidence, &link.enabled, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return link, kind, &Error{Code: "LINK_NOT_FOUND", Message: "设备链路不存在", Status: 404}
	}
	return link, kind, err
}

// Pair does not persist the pairing code, nor treat successful pairing as proof
// of device identity. The pairing port is independent of the connect endpoint.
func (r *Registry) Pair(ctx context.Context, actorID, deviceID, linkID, pairingEndpoint, code string) error {
	_, kind, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return err
	}
	if kind != "wifi" {
		return &Error{Code: "INVALID_REQUEST", Message: "只有 Wi-Fi 链路支持配对", Status: 422}
	}
	if err = validateLink(LinkRequest{Kind: "wifi", Endpoint: pairingEndpoint}); err != nil {
		return err
	}
	if code == "" || strings.ContainsAny(code, ":\x00\r\n") {
		return &Error{Code: "INVALID_REQUEST", Message: "配对码格式无效", Status: 422}
	}
	operationID, err := r.beginNetworkAction(ctx, actorID, deviceID, linkID, "device.link.pair")
	if err != nil {
		return err
	}
	if _, err = r.client.Pair(ctx, pairingEndpoint, code); err != nil {
		return unknownAction(err)
	}
	if _, err = r.db.ExecContext(ctx, `UPDATE operation_records SET status='succeeded',result_code='OK',finished_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), operationID); err != nil {
		return unknownAction(err)
	}
	return nil
}

func (r *Registry) Connect(ctx context.Context, actorID, deviceID, linkID string) error {
	_, _, err := r.connectLink(ctx, actorID, deviceID, linkID)
	return err
}

func (r *Registry) connectLink(ctx context.Context, actorID, deviceID, linkID string) (bool, string, error) {
	link, kind, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return false, "", err
	}
	if kind != "wifi" {
		return false, "", &Error{Code: "INVALID_REQUEST", Message: "USB 链路由设备发现接入，无需网络连接", Status: 422}
	}
	var operationID string
	if actorID != "" {
		operationID, err = r.beginNetworkAction(ctx, actorID, deviceID, linkID, "device.link.connect")
		if err != nil {
			return false, "", err
		}
	}
	result, err := r.client.Connect(ctx, link.endpoint)
	if err != nil {
		if errors.Is(err, adb.ErrConnectRejected) {
			if operationID != "" {
				_, _ = r.db.ExecContext(context.WithoutCancel(ctx), `UPDATE operation_records SET status='failed',result_code='DEVICE_DISCONNECTED',finished_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), operationID)
			}
			return false, "", &Error{Code: "DEVICE_DISCONNECTED", Message: "无法连接该无线地址，请检查手机无线调试是否开启且与 ADB Server 同网", Status: 503, Cause: err}
		}
		return false, "", unknownAction(err)
	}
	serial, alreadyConnected := connectedTarget(result)
	if err = validateLink(LinkRequest{Kind: "wifi", Endpoint: serial}); err != nil {
		return false, "", &Error{Code: "ADB_RESULT_UNKNOWN", Message: "连接请求已发送，但无法确认返回的设备地址", Status: 502}
	}
	r.mutations.Lock()
	defer r.mutations.Unlock()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, "", unknownAction(err)
	}
	defer tx.Rollback()
	updated, err := tx.ExecContext(ctx, `UPDATE device_links SET observed_serial=? WHERE id=? AND endpoint=?`, serial, linkID, link.endpoint)
	if err != nil {
		return false, "", unknownAction(err)
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return false, "", unknownAction(err)
	}
	if count != 1 {
		return false, "", unknownAction(errors.New("link endpoint changed during ADB connect"))
	}
	if operationID != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE operation_records SET status='succeeded',result_code='OK',finished_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), operationID); err != nil {
			return false, "", unknownAction(err)
		}
	}
	if err = tx.Commit(); err != nil {
		return false, "", unknownAction(err)
	}
	// A changed endpoint mapping invalidates existing streams before any probe.
	r.mu.Lock()
	r.version++
	if actorID != "" || serial != link.serial {
		r.configVersions[deviceID]++
	}
	if old := r.live[linkID]; old != nil && old.serial != serial {
		old.cancel()
		delete(r.live, linkID)
	}
	delete(r.linkStates, linkID)
	r.notifyLocked(deviceID)
	if r.ready {
		r.enqueueLocked()
	}
	r.mu.Unlock()
	return alreadyConnected, serial, nil
}

func (r *Registry) Verify(ctx context.Context, actorID, deviceID, linkID string) (Evidence, error) {
	link, _, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return Evidence{}, err
	}
	r.mu.RLock()
	observed, _, found, ambiguous := r.observeLinkLocked(link.serial, link.endpoint)
	epoch := r.epoch
	usable := r.ready && found && !ambiguous && observed.State == "device" && observed.TransportID != 0
	r.mu.RUnlock()
	if !usable {
		return Evidence{}, &Error{Code: "DEVICE_DISCONNECTED", Message: "链路尚未连接或手机尚未授权", Status: 503}
	}
	probeCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(epoch, cancel)
	defer func() { stop(); cancel() }()
	evidence, err := r.probe(probeCtx, observed.TransportID)
	if err != nil {
		return Evidence{}, err
	}
	screen, displayErr := r.readDisplay(probeCtx, evidence.Serial, observed.TransportID)
	if displayErr != nil {
		r.logger.Error("device_display_info_failed", "deviceId", deviceID, "linkId", linkID, "code", "DISPLAY_INFO_UNAVAILABLE", "cause", diagnostics.Cause(displayErr))
		if probeCtx.Err() != nil {
			return Evidence{}, probeCtx.Err()
		}
	}
	r.mutations.Lock()
	defer r.mutations.Unlock()
	currentLink, _, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return Evidence{}, err
	}
	if currentLink != link {
		return Evidence{}, &Error{Code: "DEVICE_STATE_CHANGED", Message: "身份核验期间登记链路已变化，请重新刷新", Status: 409}
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Evidence{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT l.device_id,l.identity_evidence FROM device_links l JOIN devices d ON d.id=l.device_id WHERE l.identity_evidence IS NOT NULL AND d.removed_at IS NULL ORDER BY l.id`)
	if err != nil {
		return Evidence{}, err
	}
	for rows.Next() {
		var owner, encoded string
		if err = rows.Scan(&owner, &encoded); err != nil {
			rows.Close()
			return Evidence{}, err
		}
		var existing Evidence
		if err = json.Unmarshal([]byte(encoded), &existing); err != nil {
			rows.Close()
			return Evidence{}, err
		}
		if (owner == deviceID && !existing.SameHardware(evidence)) || (owner != deviceID && existing.Serial == evidence.Serial) {
			rows.Close()
			return Evidence{}, &Error{Code: "IDENTITY_CONFLICT", Message: "设备身份冲突；请关联正确设备，不创建第二个可分配对象", Status: 409}
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return Evidence{}, err
	}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return Evidence{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE device_links SET identity_evidence=?,observed_serial=?,enabled=1,last_seen_at=? WHERE id=?`, string(encoded), observed.Serial, time.Now().UTC().UnixMilli(), linkID); err != nil {
		return Evidence{}, err
	}
	if displayErr == nil {
		if err = saveScreenGeometry(ctx, tx, deviceID, screen); err != nil {
			return Evidence{}, err
		}
	}
	if actorID != "" {
		if err = record(ctx, tx, actorID, deviceID, linkID, "device.link.verify"); err != nil {
			return Evidence{}, err
		}
	}
	r.mu.RLock()
	current := r.verifiedTransportCurrentLocked(epoch, observed)
	r.mu.RUnlock()
	if !current {
		return Evidence{}, &Error{Code: "DEVICE_DISCONNECTED", Message: "身份核验期间设备连接发生变化，请重新核验", Status: 503}
	}
	if err = tx.Commit(); err != nil {
		return Evidence{}, err
	}
	r.mu.Lock()
	if r.verifiedTransportCurrentLocked(epoch, observed) {
		if displayErr != nil {
			r.issues[linkID] = "读取屏幕尺寸失败"
		} else {
			delete(r.issues, linkID)
		}
	}
	r.mu.Unlock()
	if actorID == "" && currentLink.enabled && observed.Serial == currentLink.serial {
		r.recheck(deviceID)
	} else {
		r.changed(deviceID)
	}
	return evidence, nil
}

// Network probes run outside the registry write lock. Only the same live
// transport from an intact tracker generation may commit the verified identity.
func (r *Registry) verifiedTransportCurrentLocked(epoch context.Context, observed adb.Device) bool {
	current, found := r.discovered[observed.Serial]
	return r.ready && epoch.Err() == nil && found && !r.ambiguous[observed.Serial] &&
		current.State == "device" && current.TransportID == observed.TransportID
}

type refreshLink struct {
	id, kind, endpoint, serial string
	observedState              string
	observedSerial             string
}

// Refresh re-reads ADB, reconnects saved Wi-Fi routes (clearing stuck offline
// transports and discovering changed mDNS ports when hardware matches) and
// verifies the same phone. It preserves allocation intent and never revives an AI task.
func (r *Registry) Refresh(ctx context.Context, actorID, deviceID string) error {
	release, err := r.acquireManualRefresh(ctx, deviceID)
	if err != nil {
		return err
	}
	defer release()
	return r.refreshDevice(ctx, actorID, deviceID, false)
}

func (r *Registry) refreshDevice(ctx context.Context, actorID, deviceID string, auto bool) error {
	refreshCtx, cancel := context.WithTimeout(ctx, r.timeout*3)
	defer cancel()
	syncCtx, syncCancel := context.WithTimeout(refreshCtx, r.timeout)
	err := r.syncInventoryForRefresh(syncCtx)
	syncCancel()
	if err != nil {
		return err
	}
	// A racing tracker update is already the newer inventory; use it for
	// the same refresh instead of asking the administrator to click again.
	query := `SELECT l.id,l.kind,l.endpoint,coalesce(l.observed_serial,l.endpoint),l.identity_evidence FROM devices d LEFT JOIN device_links l ON l.device_id=d.id WHERE d.id=? AND d.removed_at IS NULL ORDER BY CASE WHEN l.kind='usb' THEN 0 ELSE 1 END,coalesce(l.last_seen_at,0) DESC,l.id`
	if auto {
		query = `SELECT l.id,l.kind,l.endpoint,coalesce(l.observed_serial,l.endpoint),l.identity_evidence FROM devices d LEFT JOIN device_links l ON l.device_id=d.id AND l.enabled=1 AND l.identity_evidence IS NOT NULL WHERE d.id=? AND d.removed_at IS NULL ORDER BY CASE WHEN l.kind='usb' THEN 0 ELSE 1 END,coalesce(l.last_seen_at,0) DESC,l.id`
	}
	rows, err := r.db.QueryContext(refreshCtx, query, deviceID)
	if err != nil {
		return err
	}
	found, online, unauthorized := false, false, false
	candidate, retryOnline := "", ""
	var authorizing *refreshLink
	var wifiLinks []refreshLink
	var expectedEvidence *Evidence
	for rows.Next() {
		var linkID, kind, endpoint, serial, evidenceText sql.NullString
		if err = rows.Scan(&linkID, &kind, &endpoint, &serial, &evidenceText); err != nil {
			rows.Close()
			return err
		}
		found = true
		if !linkID.Valid {
			continue
		}
		if expectedEvidence == nil && evidenceText.Valid {
			var parsed Evidence
			if json.Unmarshal([]byte(evidenceText.String), &parsed) == nil && parsed.Serial != "" {
				expectedEvidence = &parsed
			}
		}
		link := refreshLink{id: linkID.String, kind: kind.String, endpoint: endpoint.String, serial: serial.String}
		r.mu.RLock()
		if current := r.live[link.id]; current != nil && current.ctx.Err() == nil {
			online = true
			if retryOnline == "" && r.issues[link.id] != "" {
				retryOnline = link.id
			}
		}
		observed, matchedSerial, exists, ambiguous := r.observeLinkLocked(link.serial, link.endpoint)
		if exists {
			link.observedState = observed.State
			link.observedSerial = matchedSerial
		}
		if candidate == "" && r.ready && exists && !ambiguous && observed.State == "device" && observed.TransportID != 0 {
			candidate = link.id
		}
		if exists && observed.State == "unauthorized" {
			unauthorized = true
		}
		if authorizing == nil && exists && observed.State == "authorizing" {
			copyLink := link
			authorizing = &copyLink
		}
		r.mu.RUnlock()
		if link.kind == "wifi" {
			wifiLinks = append(wifiLinks, link)
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if !found {
		return &Error{Code: "DEVICE_NOT_FOUND", Message: "设备不存在", Status: 404}
	}
	if !online {
		if candidate == "" && authorizing != nil {
			observed, _, waitErr := r.waitForLinkReady(refreshCtx, authorizing.serial, authorizing.endpoint, min(r.timeout, 3*time.Second))
			if waitErr != nil {
				return waitErr
			}
			switch observed.State {
			case "device":
				if observed.TransportID != 0 {
					candidate = authorizing.id
				}
			case "unauthorized", "authorizing":
				unauthorized = true
			}
		}
		if candidate == "" && unauthorized {
			return &Error{Code: "DEVICE_UNAUTHORIZED", Message: "请在手机上允许调试连接后再刷新", Status: 503}
		}
		verified := false
		if candidate == "" && len(wifiLinks) > 0 {
			if err = r.reconnectWireless(refreshCtx, actorID, deviceID, wifiLinks, expectedEvidence); err != nil {
				return err
			}
			verified = true
		}
		if !verified {
			if candidate == "" {
				return &Error{Code: "DEVICE_DISCONNECTED", Message: "设备仍未连接，请检查 USB 连接或手机无线调试状态后再刷新", Status: 503}
			}
			if _, err = r.Verify(refreshCtx, actorID, deviceID, candidate); err != nil {
				return err
			}
		}
	} else if retryOnline != "" {
		// Repair failed metadata without replacing the verified live generation.
		if _, err = r.Verify(refreshCtx, actorID, deviceID, retryOnline); err != nil {
			return err
		}
		if auto {
			r.mu.RLock()
			remainingIssue := r.issues[retryOnline]
			r.mu.RUnlock()
			if remainingIssue != "" {
				return &Error{Code: "DISPLAY_INFO_UNAVAILABLE", Message: remainingIssue, Status: 503}
			}
		}
	}
	var allocation string
	if err = r.db.QueryRowContext(refreshCtx, `SELECT allocation_state FROM devices WHERE id=?`, deviceID).Scan(&allocation); err != nil {
		return err
	}
	if allocation == "reclaiming" || (!auto && allocation == "quarantined") {
		if r.manager != nil {
			if err = r.manager.RetryRecovery(refreshCtx, deviceID); err != nil {
				return err
			}
			if auto && allocation == "reclaiming" {
				var currentAllocation string
				if err = r.db.QueryRowContext(refreshCtx, `SELECT allocation_state FROM devices WHERE id=?`, deviceID).Scan(&currentAllocation); err != nil {
					return err
				}
				if currentAllocation == "reclaiming" {
					return &Error{Code: "RESOURCE_RECOVERY_PENDING", Message: "设备资源回收尚未完成", Status: 503}
				}
			}
		}
	}
	if !auto {
		r.logger.Info("device_state_refreshed", "deviceId", deviceID)
	}
	return nil
}

func (r *Registry) syncInventoryForRefresh(ctx context.Context) error {
	var stateErr *Error
	err := r.refreshInventory(ctx)
	if err == nil || (errors.As(err, &stateErr) && stateErr.Code == "DEVICE_STATE_CHANGED") {
		return nil
	}
	return err
}

func (r *Registry) waitForLinkReady(ctx context.Context, serial, endpoint string, maxWait time.Duration) (adb.Device, string, error) {
	pollInterval := min(150*time.Millisecond, max(r.timeout/10, 10*time.Millisecond))
	pollCtx, stop := context.WithTimeout(ctx, maxWait)
	defer stop()
	pollDeadline, _ := pollCtx.Deadline()
	var last adb.Device
	var lastSerial string
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(pollInterval)
			select {
			case <-pollCtx.Done():
				timer.Stop()
				return last, lastSerial, ctx.Err()
			case <-timer.C:
			}
		}
		r.mu.RLock()
		observed, matched, found, ambiguous := r.observeLinkLocked(serial, endpoint)
		ready := r.ready
		r.mu.RUnlock()
		if attempt == 0 || !ready || !found || ambiguous || observed.State != "device" || observed.TransportID == 0 {
			err := r.syncInventoryForRefresh(pollCtx)
			if err != nil {
				// Finishing this route's handshake window is not an ADB-wide failure.
				if ctx.Err() == nil && !time.Now().Before(pollDeadline) {
					return last, lastSerial, nil
				}
				return last, lastSerial, err
			}
			r.mu.RLock()
			observed, matched, found, ambiguous = r.observeLinkLocked(serial, endpoint)
			ready = r.ready
			r.mu.RUnlock()
		}
		if ready && found && !ambiguous {
			last, lastSerial = observed, matched
			if (observed.State == "device" && observed.TransportID != 0) || observed.State == "unauthorized" {
				return last, lastSerial, nil
			}
		}
	}
}

func (r *Registry) disconnectStale(ctx context.Context, target string) {
	if target == "" {
		return
	}
	disconnectCtx, cancel := context.WithTimeout(ctx, min(r.timeout, 3*time.Second))
	defer cancel()
	if _, err := r.client.Disconnect(disconnectCtx, target); err != nil && !errors.Is(err, adb.ErrNotConnected) {
		r.logger.Warn("adb_stale_disconnect_failed", "cause", diagnostics.Cause(err))
	}
}

func (r *Registry) reconnectWireless(ctx context.Context, actorID, deviceID string, wifiLinks []refreshLink, expected *Evidence) error {
	var unregisteredWifi int
	if expected != nil {
		// A slow speculative candidate must not consume the budget for a known address.
		preflightCtx, stop := context.WithTimeout(ctx, min(r.timeout, time.Second))
		matched, candidates, err := r.tryDiscoveredWireless(preflightCtx, actorID, deviceID, wifiLinks, *expected)
		unregisteredWifi = candidates
		if err == nil && !matched && r.hasDiscoveredMDNS() {
			matched, err = r.tryDiscoveredMDNS(preflightCtx, actorID, deviceID, wifiLinks, *expected)
		}
		stop()
		if err != nil {
			if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			r.logger.Warn("device_wireless_preflight_timed_out", "deviceId", deviceID)
		}
		if matched {
			return nil
		}
	}
	var lastErr error
	hasFallback := len(wifiLinks) > 1 || expected != nil
	perAttemptTimeout := r.timeout
	if hasFallback {
		perAttemptTimeout = min(r.timeout, 6*time.Second)
	}
	for _, link := range wifiLinks {
		err := r.reconnectSavedWifiLink(ctx, actorID, deviceID, link, perAttemptTimeout)
		if err == nil {
			return nil
		}
		var devErr *Error
		if errors.As(err, &devErr) && (devErr.Code == "IDENTITY_CONFLICT" || devErr.Code == "DEVICE_UNAUTHORIZED" || devErr.Code == "ADB_UNAVAILABLE") {
			return err
		}
		lastErr = err
	}
	var mdnsTotal, mdnsCandidates int
	if expected != nil {
		recovered, total, matched, err := r.reconnectViaMDNS(ctx, actorID, deviceID, wifiLinks, *expected)
		mdnsTotal, mdnsCandidates = total, matched
		if recovered {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if lastErr == nil {
		lastErr = &Error{Code: "DEVICE_DISCONNECTED", Message: "设备仍未连接，请检查 USB 连接或手机无线调试状态后再刷新", Status: 503}
	}
	if actorID != "" {
		initialState := wifiLinks[0].observedState
		if initialState == "" {
			initialState = "absent"
		}
		r.logger.Warn("device_wireless_reconnect_failed",
			"deviceId", deviceID,
			"savedLinks", len(wifiLinks),
			"initialState", initialState,
			"unregisteredOnlineWifi", unregisteredWifi,
			"mdnsServices", mdnsTotal,
			"mdnsCandidates", mdnsCandidates,
			"cause", diagnostics.Cause(lastErr),
		)
	}
	return lastErr
}

func (r *Registry) reconnectSavedWifiLink(ctx context.Context, actorID, deviceID string, link refreshLink, connectTimeout time.Duration) error {
	// Clear a stuck offline transport before connecting so ADB opens a fresh socket
	// instead of replying "already connected" against a dead TCP stream.
	if link.observedState == "offline" {
		r.disconnectStale(ctx, link.observedSerial)
	}
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	alreadyConnected, connectedSerial, err := r.connectLink(connectCtx, actorID, deviceID, link.id)
	cancel()
	if err != nil {
		return err
	}
	waitBudget := min(r.timeout, 3*time.Second)
	if alreadyConnected {
		waitBudget = min(r.timeout, time.Second)
	}
	observed, matchedSerial, err := r.waitForLinkReady(ctx, connectedSerial, link.endpoint, waitBudget)
	if err != nil {
		return err
	}
	// If ADB reported already connected while the transport stayed offline,
	// perform one targeted disconnect and fresh connect.
	if alreadyConnected && observed.State == "offline" {
		target := matchedSerial
		if target == "" {
			target = connectedSerial
		}
		r.disconnectStale(ctx, target)
		retryCtx, retryCancel := context.WithTimeout(ctx, connectTimeout)
		_, connectedSerial, err = r.connectLink(retryCtx, actorID, deviceID, link.id)
		retryCancel()
		if err != nil {
			return err
		}
		observed, _, err = r.waitForLinkReady(ctx, connectedSerial, link.endpoint, min(r.timeout, 3*time.Second))
		if err != nil {
			return err
		}
	}
	if observed.State == "unauthorized" || observed.State == "authorizing" {
		return &Error{Code: "DEVICE_UNAUTHORIZED", Message: "请在手机上允许调试连接后再刷新", Status: 503}
	}
	_, err = r.Verify(ctx, actorID, deviceID, link.id)
	return err
}

// tryDiscoveredWireless checks already-connected unregistered Wi-Fi endpoints
// in ADB (e.g. after a DHCP IP change on tcpip:5555) and relocates the saved
// Wi-Fi link only after exact hardware-triple verification succeeds.
func (r *Registry) tryDiscoveredWireless(ctx context.Context, actorID, deviceID string, wifiLinks []refreshLink, expected Evidence) (bool, int, error) {
	registered, err := r.registeredEndpoints(ctx)
	if err != nil {
		return false, 0, err
	}
	var candidates []adb.Device
	r.mu.RLock()
	if r.ready {
		for serial, observed := range r.discovered {
			if r.ambiguous[serial] || observed.State != "device" || observed.TransportID == 0 || registered[serial] {
				continue
			}
			if validateLink(LinkRequest{Kind: "wifi", Endpoint: serial}) != nil {
				continue
			}
			if propDevice := observed.Properties["device"]; propDevice != "" && propDevice != expected.Product {
				continue
			}
			candidates = append(candidates, observed)
		}
	}
	r.mu.RUnlock()
	for _, observed := range candidates {
		err := r.verifyAndRelocateWireless(ctx, actorID, deviceID, wifiLinks[0].id, observed.Serial, observed.Serial, expected, false)
		if err == nil {
			return true, len(candidates), nil
		}
		if ctx.Err() != nil || !r.skipWirelessCandidate(deviceID, err) {
			return false, len(candidates), err
		}
	}
	return false, len(candidates), nil
}

func (r *Registry) tryDiscoveredMDNS(ctx context.Context, actorID, deviceID string, wifiLinks []refreshLink, expected Evidence) (bool, error) {
	mdnsCtx, cancel := context.WithTimeout(ctx, min(r.timeout, 3*time.Second))
	services, err := r.client.MDNSServices(mdnsCtx)
	cancel()
	if err != nil || len(services) == 0 {
		return false, nil
	}
	for _, service := range services {
		if service.Type == adb.MDNSPairing {
			continue
		}
		alias := service.Name + "." + service.Type
		r.mu.RLock()
		observed, matchedSerial, found, ambiguous := r.observeLinkLocked(alias, alias+".")
		ready := r.ready
		r.mu.RUnlock()
		if !ready || !found || ambiguous || observed.State != "device" || observed.TransportID == 0 {
			continue
		}
		matchedLink, ok := matchWifiLinkForService(wifiLinks, service, expected)
		if !ok {
			continue
		}
		err := r.verifyAndRelocateWireless(ctx, actorID, deviceID, matchedLink.id, service.Endpoint, matchedSerial, expected, false)
		if err == nil {
			return true, nil
		}
		if ctx.Err() != nil || !r.skipWirelessCandidate(deviceID, err) {
			return false, err
		}
	}
	return false, nil
}

func (r *Registry) skipWirelessCandidate(deviceID string, err error) bool {
	var failure *Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Code {
	case "IDENTITY_CONFLICT":
		return true
	case "IDENTITY_UNAVAILABLE", "DEVICE_DISCONNECTED":
		r.logger.Warn("device_wireless_candidate_unavailable", "deviceId", deviceID, "cause", diagnostics.Cause(err))
		return true
	default:
		return false
	}
}

func (r *Registry) reconnectViaMDNS(ctx context.Context, actorID, deviceID string, wifiLinks []refreshLink, expected Evidence) (bool, int, int, error) {
	mdnsCtx, cancel := context.WithTimeout(ctx, min(r.timeout, 3*time.Second))
	services, err := r.client.MDNSServices(mdnsCtx)
	cancel()
	if err != nil || len(services) == 0 {
		return false, 0, 0, nil
	}
	registered, err := r.registeredEndpoints(ctx)
	if err != nil {
		return false, len(services), 0, err
	}
	type candidate struct {
		service adb.MDNSService
		link    refreshLink
		tier    int
	}
	seen := make(map[string]bool)
	var candidates []candidate
	for _, service := range services {
		if service.Type == adb.MDNSPairing || registered[service.Endpoint] || seen[service.Endpoint] {
			continue
		}
		link, tier := matchWifiLinkTier(wifiLinks, service, expected)
		if tier == 0 {
			continue
		}
		seen[service.Endpoint] = true
		candidates = append(candidates, candidate{service: service, link: link, tier: tier})
	}
	if len(candidates) == 0 {
		return false, len(services), 0, nil
	}
	// Try exact mDNS service-name/serial matches before same-IP port matches.
	var conflictErr error
	for _, targetTier := range [...]int{1, 2} {
		for _, item := range candidates {
			if item.tier != targetTier {
				continue
			}
			alias := item.service.Name + "." + item.service.Type
			r.mu.RLock()
			existing, existingSerial, found, _ := r.observeLinkLocked(item.service.Endpoint, alias)
			r.mu.RUnlock()
			if found && existing.State == "offline" {
				r.disconnectStale(ctx, existingSerial)
			}
			var operationID string
			if actorID != "" {
				var opErr error
				operationID, opErr = r.beginNetworkAction(ctx, actorID, deviceID, item.link.id, "device.link.connect")
				if opErr != nil {
					return false, len(services), len(candidates), opErr
				}
			}
			connectCtx, connectCancel := context.WithTimeout(ctx, min(r.timeout, 6*time.Second))
			result, connErr := r.client.Connect(connectCtx, item.service.Endpoint)
			connectCancel()
			if connErr != nil {
				if operationID != "" && errors.Is(connErr, adb.ErrConnectRejected) {
					_, _ = r.db.ExecContext(context.WithoutCancel(ctx), `UPDATE operation_records SET status='failed',result_code='DEVICE_DISCONNECTED',finished_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), operationID)
				}
				continue
			}
			connectedSerial, alreadyConnected := connectedTarget(result)
			if validateLink(LinkRequest{Kind: "wifi", Endpoint: connectedSerial}) != nil {
				continue
			}
			if operationID != "" {
				_, _ = r.db.ExecContext(context.WithoutCancel(ctx), `UPDATE operation_records SET status='succeeded',result_code='OK',finished_at=? WHERE id=?`, time.Now().UTC().UnixMilli(), operationID)
			}
			observed, matchedSerial, waitErr := r.waitForLinkReady(ctx, connectedSerial, alias, min(r.timeout, 3*time.Second))
			if waitErr != nil {
				return false, len(services), len(candidates), waitErr
			}
			if observed.State == "unauthorized" || observed.State == "authorizing" {
				return false, len(services), len(candidates), &Error{Code: "DEVICE_UNAUTHORIZED", Message: "请在手机上允许调试连接后再刷新", Status: 503}
			}
			if observed.State != "device" || observed.TransportID == 0 {
				continue
			}
			err = r.verifyAndRelocateWireless(ctx, actorID, deviceID, item.link.id, item.service.Endpoint, matchedSerial, expected, !alreadyConnected)
			if err == nil {
				return true, len(services), len(candidates), nil
			}
			var devErr *Error
			if errors.As(err, &devErr) && devErr.Code == "IDENTITY_CONFLICT" {
				conflictErr = err
				continue
			}
			return false, len(services), len(candidates), err
		}
	}
	if conflictErr != nil {
		return false, len(services), len(candidates), conflictErr
	}
	return false, len(services), len(candidates), nil
}

func matchWifiLinkForService(wifiLinks []refreshLink, service adb.MDNSService, expected Evidence) (refreshLink, bool) {
	link, tier := matchWifiLinkTier(wifiLinks, service, expected)
	return link, tier > 0
}

// matchWifiLinkTier returns 1 when the mDNS service name, exact endpoint, or
// Android wireless-debugging serial prefix matches; 2 when only the host IP
// matches a saved Wi-Fi link; and 0 otherwise.
func matchWifiLinkTier(wifiLinks []refreshLink, service adb.MDNSService, expected Evidence) (refreshLink, int) {
	alias := service.Name + "." + service.Type
	for _, link := range wifiLinks {
		if link.endpoint == service.Endpoint || strings.TrimSuffix(link.serial, ".") == alias {
			return link, 1
		}
	}
	if expected.Serial != "" && len(wifiLinks) > 0 && (service.Name == "adb-"+expected.Serial || strings.HasPrefix(service.Name, "adb-"+expected.Serial+"-")) {
		return wifiLinks[0], 1
	}
	serviceHost, _, err := net.SplitHostPort(service.Endpoint)
	if err != nil || serviceHost == "" {
		return refreshLink{}, 0
	}
	for _, link := range wifiLinks {
		linkHost, _, hostErr := net.SplitHostPort(link.endpoint)
		if hostErr == nil && linkHost == serviceHost {
			return link, 2
		}
	}
	return refreshLink{}, 0
}

func (r *Registry) verifyAndRelocateWireless(ctx context.Context, actorID, deviceID, linkID, newEndpoint, observedSerial string, expected Evidence, disconnectOnMismatch bool) error {
	if err := validateLink(LinkRequest{Kind: "wifi", Endpoint: newEndpoint}); err != nil {
		return err
	}
	link, _, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return err
	}
	r.mu.RLock()
	observed, _, found, ambiguous := r.observeLinkLocked(observedSerial, newEndpoint)
	epoch := r.epoch
	usable := r.ready && found && !ambiguous && observed.State == "device" && observed.TransportID != 0
	r.mu.RUnlock()
	if !usable {
		return &Error{Code: "DEVICE_DISCONNECTED", Message: "链路尚未连接或手机尚未授权", Status: 503}
	}
	probeCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(epoch, cancel)
	defer func() { stop(); cancel() }()
	actual, err := r.probe(probeCtx, observed.TransportID)
	if err != nil {
		return err
	}
	if !expected.SameHardware(actual) {
		if disconnectOnMismatch {
			r.mu.RLock()
			current := r.verifiedTransportCurrentLocked(epoch, observed)
			r.mu.RUnlock()
			if current {
				r.disconnectStale(context.WithoutCancel(ctx), observed.Serial)
			}
		}
		return &Error{Code: "IDENTITY_CONFLICT", Message: "设备身份冲突；请关联正确设备，不创建第二个可分配对象", Status: 409}
	}
	screen, displayErr := r.readDisplay(probeCtx, actual.Serial, observed.TransportID)
	if displayErr != nil {
		r.logger.Error("device_display_info_failed", "deviceId", deviceID, "linkId", linkID, "code", "DISPLAY_INFO_UNAVAILABLE", "cause", diagnostics.Cause(displayErr))
		if probeCtx.Err() != nil {
			return probeCtx.Err()
		}
	}
	r.mutations.Lock()
	defer r.mutations.Unlock()
	currentLink, _, err := r.registered(ctx, deviceID, linkID)
	if err != nil {
		return err
	}
	if currentLink != link {
		return &Error{Code: "DEVICE_STATE_CHANGED", Message: "身份核验期间登记链路已变化，请重新刷新", Status: 409}
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if newEndpoint != link.endpoint {
		if err = unusedEndpoint(ctx, tx, newEndpoint); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(actual)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE device_links SET endpoint=?,observed_serial=?,identity_evidence=?,enabled=1,last_seen_at=? WHERE id=? AND device_id=?`, newEndpoint, observed.Serial, string(encoded), time.Now().UTC().UnixMilli(), linkID, deviceID); err != nil {
		return err
	}
	if displayErr == nil {
		if err = saveScreenGeometry(ctx, tx, deviceID, screen); err != nil {
			return err
		}
	}
	if actorID != "" {
		if err = record(ctx, tx, actorID, deviceID, linkID, "device.link.verify"); err != nil {
			return err
		}
	}
	r.mu.RLock()
	current := r.verifiedTransportCurrentLocked(epoch, observed)
	r.mu.RUnlock()
	if !current {
		return &Error{Code: "DEVICE_DISCONNECTED", Message: "身份核验期间设备连接发生变化，请重新核验", Status: 503}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	if old := r.live[linkID]; old != nil {
		old.cancel()
		delete(r.live, linkID)
	}
	if r.verifiedTransportCurrentLocked(epoch, observed) {
		if displayErr != nil {
			r.issues[linkID] = "读取屏幕尺寸失败"
		} else {
			delete(r.issues, linkID)
		}
	}
	r.mu.Unlock()
	if actorID == "" && currentLink.enabled && newEndpoint == link.endpoint && observed.Serial == currentLink.serial {
		r.recheck(deviceID)
	} else {
		r.changed(deviceID)
	}
	return nil
}

// Persist the action before external I/O. Until a confirmed result is durable,
// a crash or canceled request must leave an unknown result, not a false failure
// that encourages automatic replay. Neither endpoint nor pairing code is logged.
func (r *Registry) beginNetworkAction(ctx context.Context, actorID, deviceID, linkID, kind string) (string, error) {
	id := identity.Secret()
	details, err := json.Marshal(struct {
		LinkID string `json:"linkId"`
	}{linkID})
	if err != nil {
		return "", err
	}
	_, err = r.db.ExecContext(ctx, `INSERT INTO operation_records(id,actor_kind,actor_id,device_id,kind,status,created_at,result_code,safe_details) VALUES(?,'admin',?,?,?,'unknown',?,'ADB_RESULT_UNKNOWN',?)`, id, actorID, deviceID, kind, time.Now().UTC().UnixMilli(), string(details))
	return id, err
}

func unknownAction(cause error) error {
	return &Error{Code: "ADB_RESULT_UNKNOWN", Message: "无法确认 ADB 操作结果；请检查手机和连接状态，不要自动重试", Status: 502, Cause: cause}
}
