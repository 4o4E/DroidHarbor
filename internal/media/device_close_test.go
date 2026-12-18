package media

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"droidharbor/internal/capture"
	"droidharbor/internal/events"
	"droidharbor/internal/leases"
	"droidharbor/internal/storage"
)

type deviceCloseSource struct{}

func (deviceCloseSource) HasLink(leases.Link) bool { return true }
func (deviceCloseSource) ReadLink(context.Context, string) (leases.Link, context.Context, error) {
	return leases.Link{}, context.Background(), nil
}
func (deviceCloseSource) LinkContext(leases.Link) (context.Context, error) {
	return context.Background(), nil
}

func TestBlockDeviceClosesViewerAndItsDiagnosticScopeOnly(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "media.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`INSERT INTO admin_sessions(id,secret_hash,admin_credential_version,created_at,expires_at) VALUES('admin',zeroblob(32),'current',0,?)`, time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO devices(id,display_name,allocation_state,maintenance_requested) VALUES('target','Target','available',0),('other','Other','available',0)`); err != nil {
		t.Fatal(err)
	}
	bus := events.New("fixture")
	defer bus.Close()
	m := New(ctx, Dependencies{DB: db, Source: deviceCloseSource{}, Events: bus, TaskOwner: func(string) string { return "" }, AdminVersion: "current", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	defer m.Close(ctx)
	add := func(id string) *session {
		viewCtx, cancel := context.WithCancel(m.ctx)
		interaction, cancelInteraction := context.WithCancel(viewCtx)
		h := &hub{manager: m, deviceID: id, members: make(map[string]*session)}
		s := &session{manager: m, hub: h, id: id, owner: "admin", mode: "control", ctx: viewCtx, cancel: cancel, interactionCtx: interaction, cancelInteraction: cancelInteraction, done: make(chan struct{})}
		h.members[id] = s
		m.mu.Lock()
		m.hubs[id], m.sessions[id] = h, s
		m.mu.Unlock()
		return s
	}
	target, other := add("target"), add("other")
	target.hub.mu.Lock()
	target.hub.source = &capture.Stream{}
	target.hub.mu.Unlock()
	scope, err := m.SessionScope(ctx, target.owner, target.id, true)
	if err != nil {
		t.Fatal(err)
	}
	defer scope.Close()
	// The capture has already stopped, but an operation still holds the scope.
	target.hub.mu.Lock()
	target.hub.source = nil
	target.hub.mu.Unlock()
	stopCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	release, err := m.BlockDevice(stopCtx, target.hub.deviceID)
	defer release()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-scope.Context.Done():
	case <-stopCtx.Done():
		t.Fatal("diagnostic scope survived session closure")
	}
	if _, err := m.getSession(ctx, target.owner, target.id, true); errorCode(err) != "HUMAN_SESSION_CLOSED" {
		t.Fatalf("old viewer still accessible: %v", err)
	}
	if _, err := m.Join(ctx, target.owner, target.hub.deviceID, "control", "offer"); errorCode(err) != "DEVICE_UNAVAILABLE" {
		t.Fatalf("new viewer entered during reboot: %v", err)
	}
	if err := other.check(ctx, true); err != nil {
		t.Fatalf("other device affected: %v", err)
	}
}
