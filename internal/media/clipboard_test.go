package media

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"droidharbor/internal/capture"
	"droidharbor/internal/identity"
	"droidharbor/internal/scrcpy"
	"droidharbor/internal/storage"
)

func TestPhoneCopyReachesOnlyAuthorizedForegroundControlSessions(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "clipboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now()
	if _, err := db.Exec(`INSERT INTO admin_sessions(id,secret_hash,admin_credential_version,created_at,expires_at) VALUES('owner',?,'v',?,?),('expired',?,'v',0,1)`,
		identity.Digest("owner"), now.UnixMilli(), now.Add(time.Hour).UnixMilli(), identity.Digest("expired")); err != nil {
		t.Fatal(err)
	}
	m := &Manager{ctx: ctx, deps: Dependencies{DB: db, AdminVersion: "v", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	source := &capture.Stream{}
	h := &hub{manager: m, source: source, epoch: 4, members: make(map[string]*session)}
	member := func(id, owner, mode string, suspended bool) *session {
		s := &session{manager: m, id: id, owner: owner, mode: mode, suspended: suspended, hub: h, ctx: ctx, output: make(chan []byte, 1)}
		// Ending a session is covered elsewhere; only delivery matters here.
		s.endOnce.Do(func() {})
		h.members[id] = s
		return s
	}
	allowed := []*session{member("first", "owner", "control", false), member("second", "owner", "control", false)}
	denied := []*session{member("readonly", "owner", "readonly", false), member("background", "owner", "control", true), member("logged-out", "expired", "control", false)}

	// JSON escaping expands control characters sixfold at the largest device text.
	text := "多行\n文本" + strings.Repeat("\x01", 1<<18-5-len("多行\n文本"))
	h.deviceMessage(source, scrcpy.DeviceMessage{Type: scrcpy.DeviceClipboard, Text: text})
	for _, s := range allowed {
		var event struct {
			SessionID    string            `json:"sessionId"`
			CaptureEpoch uint64            `json:"captureEpoch"`
			Type         string            `json:"type"`
			Payload      map[string]string `json:"payload"`
		}
		select {
		case data := <-s.output:
			if err := json.Unmarshal(data, &event); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("%s did not receive the phone copy", s.id)
		}
		if event.SessionID != s.id || event.CaptureEpoch != 4 || event.Type != "clipboard.changed" || event.Payload["text"] != text {
			t.Fatalf("%s received %s epoch=%d session=%s with %d bytes", s.id, event.Type, event.CaptureEpoch, event.SessionID, len(event.Payload["text"]))
		}
	}
	h.deviceMessage(&capture.Stream{}, scrcpy.DeviceMessage{Type: scrcpy.DeviceClipboard, Text: "已断开的采集"})
	for _, s := range append(allowed, denied...) {
		if len(s.output) != 0 {
			t.Fatalf("%s received a clipboard event it must not see", s.id)
		}
	}
}
