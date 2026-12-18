package platform

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"droidharbor/internal/devices"
)

type deviceRebooter interface {
	Reboot(context.Context, string, int64, bool, func(context.Context) error) error
}

func (s *Server) rebootDevice(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		s.fail(w, r, http.StatusForbidden, "ADMIN_SESSION_REQUIRED", "设备重启需要管理员网页会话")
		return
	}
	owner, ok := s.authorize(w, r, true)
	if !ok {
		return
	}
	var body struct {
		LeaseGeneration *int64 `json:"leaseGeneration"`
		Leased          *bool  `json:"leased"`
	}
	if !s.decode(w, r, &body, false) {
		return
	}
	if body.LeaseGeneration == nil || *body.LeaseGeneration < 0 || body.Leased == nil {
		s.fail(w, r, http.StatusUnprocessableEntity, "INVALID_REQUEST", "必须确认设备当前的租约代次和占用状态")
		return
	}
	if s.Reboot == nil {
		s.fail(w, r, http.StatusServiceUnavailable, "REBOOT_UNAVAILABLE", "设备重启服务暂不可用")
		return
	}
	id := r.PathValue("id")
	authorize := func(ctx context.Context) error {
		var valid int
		err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM admin_sessions WHERE id=? AND admin_credential_version=? AND revoked_at IS NULL AND expires_at>?`, owner, s.Admin.Version, time.Now().UnixMilli()).Scan(&valid)
		if errors.Is(err, sql.ErrNoRows) {
			return &devices.Error{Code: "SESSION_EXPIRED", Message: "管理会话已失效", Status: http.StatusUnauthorized}
		}
		return err
	}
	if err := s.Reboot.Reboot(r.Context(), id, *body.LeaseGeneration, *body.Leased, authorize); err != nil {
		if failure, ok := err.(*devices.Error); ok {
			// Keep the operation failure even when its cause is a media error.
			s.fail(w, r, failure.Status, failure.Code, failure.Message, failure.Cause)
		} else {
			s.domainError(w, r, err)
		}
		return
	}
	s.json(w, http.StatusAccepted, map[string]string{"deviceId": id, "status": "accepted"})
}
