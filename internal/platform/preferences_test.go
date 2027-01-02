package platform

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"droidharbor/internal/identity"
	"droidharbor/internal/media"
	"droidharbor/internal/storage"
)

func TestClipboardSyncPreferenceDefaultsOffAndRequiresExplicitValue(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "preferences.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secret := identity.Secret()
	if _, err = db.Exec(`INSERT INTO admin_sessions(id,secret_hash,admin_credential_version,created_at,expires_at) VALUES('current',?,'local',0,?)`, identity.Digest(secret), time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	app := &Server{DB: db, Media: &media.Manager{}, Admin: identity.AdminCredential{Version: "local"}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	handler := app.Handler(http.NotFoundHandler())
	request := func(method, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, "http://example.com/api/v1/system-preferences", strings.NewReader(body))
		r.Header.Set("Origin", "http://example.com")
		r.Header.Set("X-CSRF-Token", csrf(secret))
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: secret})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("invalid response %q: %v", w.Body.String(), err)
		}
		return w.Code, result
	}
	expect := func(enabled bool, revision float64) {
		t.Helper()
		if status, got := request("GET", ""); status != 200 || got["clipboardSync"] != enabled || got["revision"] != revision {
			t.Fatalf("preferences = %d %v, want clipboardSync=%t revision=%v", status, got, enabled, revision)
		}
	}
	expect(false, 1)
	if status, got := request("PATCH", `{"audioDefault":"muted","windowScales":[1],"audioGainMax":3,"clipboardSync":true,"revision":1}`); status != 200 || got["clipboardSync"] != true {
		t.Fatalf("enable = %d %v", status, got)
	}
	expect(true, 2)
	// A page from before the upgrade omits the field; it must not turn sync off.
	if status, got := request("PATCH", `{"audioDefault":"muted","windowScales":[1],"audioGainMax":3,"revision":2}`); status != 422 || got["code"] != "INVALID_PREFERENCES" {
		t.Fatalf("missing value = %d %v", status, got)
	}
	expect(true, 2)
	if status, got := request("PATCH", `{"audioDefault":"muted","windowScales":[1],"audioGainMax":3,"clipboardSync":false,"revision":2}`); status != 200 || got["clipboardSync"] != false {
		t.Fatalf("disable = %d %v", status, got)
	}
	expect(false, 3)
}
