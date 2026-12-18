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

	"droidharbor/internal/devices"
	"droidharbor/internal/identity"
	"droidharbor/internal/storage"
)

type rebootAction func(context.Context, string, int64, bool, func(context.Context) error) error

func (f rebootAction) Reboot(ctx context.Context, id string, generation int64, leased bool, authorize func(context.Context) error) error {
	return f(ctx, id, generation, leased, authorize)
}

func TestRebootAPIRequiresAdminCSRFAndExplicitLeaseSnapshot(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "reboot-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	secret := identity.Secret()
	if _, err = db.Exec(`INSERT INTO admin_sessions(id,secret_hash,admin_credential_version,created_at,expires_at) VALUES('current',?,'local',0,?)`, identity.Digest(secret), time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	calls := 0
	var reject error
	app := &Server{DB: db, Admin: identity.AdminCredential{Version: "local"}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	app.Reboot = rebootAction(func(ctx context.Context, id string, generation int64, leased bool, check func(context.Context) error) error {
		calls++
		if id != "phone" || generation != 3 || !leased {
			t.Errorf("unexpected target: %s, %d, %t", id, generation, leased)
		}
		if err := check(ctx); err != nil {
			t.Errorf("valid admin not allowed at dispatch: %v", err)
			return err
		}
		return reject
	})
	handler := app.Handler(http.NotFoundHandler())
	const valid = `{"leaseGeneration":3,"leased":true}`
	for _, tc := range []struct {
		name, body, csrfHeader, bearer, origin, code string
		cookie                                       bool
		status                                       int
	}{
		{"anonymous", valid, csrf(secret), "", "http://example.com", "AUTHENTICATION_REQUIRED", false, 401},
		{"bearer never uses cookie", valid, csrf(secret), "Bearer credential", "http://example.com", "ADMIN_SESSION_REQUIRED", true, 403},
		{"cross origin", valid, csrf(secret), "", "http://other.example", "ORIGIN_DENIED", true, 403},
		{"csrf", valid, "", "", "http://example.com", "CSRF_DENIED", true, 403},
		{"missing state", `{"leaseGeneration":3}`, csrf(secret), "", "http://example.com", "INVALID_REQUEST", true, 422},
		{"invalid generation", `{"leaseGeneration":-1,"leased":true}`, csrf(secret), "", "http://example.com", "INVALID_REQUEST", true, 422},
		{"accepted", valid, csrf(secret), "", "http://example.com", "", true, 202},
		{"unavailable", valid, csrf(secret), "", "http://example.com", "ADB_UNAVAILABLE", true, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unavailable" {
				reject = &devices.Error{Status: 503, Code: "ADB_UNAVAILABLE", Message: "ADB 不可用"}
			}
			before := calls
			r := httptest.NewRequest("POST", "http://example.com/api/v1/devices/phone/reboot", strings.NewReader(tc.body))
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("X-CSRF-Token", tc.csrfHeader)
			r.Header.Set("Authorization", tc.bearer)
			if tc.cookie {
				r.AddCookie(&http.Cookie{Name: sessionCookie, Value: secret})
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body["code"] != tc.code {
				t.Fatalf("response = %d %s, want %d %s", w.Code, w.Body.String(), tc.status, tc.code)
			}
			if tc.status == 202 {
				if body["deviceId"] != "phone" || body["status"] != "accepted" || calls != before+1 {
					t.Fatalf("invalid acceptance: %v", body)
				}
			} else if tc.status == 503 {
				if calls != before+1 {
					t.Fatal("valid call never reached ADB runtime")
				}
			} else if before != calls {
				t.Fatal("invalid request called device runtime")
			}
		})
	}
}
