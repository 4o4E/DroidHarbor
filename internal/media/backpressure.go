package media

import (
	"time"

	"droidharbor/internal/capture"
	"droidharbor/internal/diagnostics"
)

func frameQueueLimit(maxFPS int) int {
	if maxFPS <= 0 {
		return minQueuedFrames
	}
	limit := (maxFPS*int(targetQueueWindow/time.Millisecond) + 999) / 1000
	if limit < minQueuedFrames {
		return minQueuedFrames
	}
	if limit > maxQueuedFrames {
		return maxQueuedFrames
	}
	return limit
}

// Caller holds s.mu. Drop the entire GOP and invalidate in-flight packets; a
// transient sender stall must not tear down the negotiated peer. Same-epoch
// recovery keeps established foreground input readiness instead of locking out
// active controls; unready or suspended sessions still require a fresh boundary
// acknowledgement before input opens.
func (s *session) recoverBackpressureLocked(frame *videoFrame, frameLimit int) {
	first := s.backpressureSince.IsZero()
	if first {
		s.backpressureSince = time.Now()
		s.logBackpressureLocked(frame, "queue_full", frameLimit)
	}
	s.discardQueuedFramesLocked()
	s.awaitingKey = true
	if !s.ready || s.suspended {
		s.ready, s.readyEpoch, s.boundaryTimestamp = false, 0, 0
		s.frameTimestampCount, s.frameTimestampNext = 0, 0
		s.keyNoticeSent = false
	}
	if s.waitingSince.IsZero() {
		s.waitingSince = s.backpressureSince
	}
	if !frame.key {
		go s.requestVideoReset()
	}
}

func (s *session) logBackpressureLocked(frame *videoFrame, reason string, frameLimit int) {
	if s.manager == nil || s.manager.deps.Logger == nil {
		return
	}
	inFlight := time.Duration(0)
	if !s.sendingFrameAt.IsZero() {
		inFlight = time.Since(s.sendingFrameAt)
	}
	s.manager.deps.Logger.Warn("media_viewer_backpressure", "sessionId", s.id, "deviceId", s.hub.deviceID,
		"reason", reason, "captureEpoch", frame.epoch, "queuedFrames", len(s.frames), "frameLimit", frameLimit,
		"queuedBytes", s.queuedFrameBytes, "byteLimit", maxFrameQueueBytes, "frameBytes", frame.size, "framePackets", len(frame.packets),
		"lastFrameSendMs", s.lastFrameSendDuration.Milliseconds(), "inFlightFrameMs", inFlight.Milliseconds())
}

func (s *session) frameWaitError(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.backpressureSince.IsZero() && now.Sub(s.backpressureSince) >= keyFrameTimeout {
		return &Error{Status: 503, Code: "SLOW_VIEWER", Message: "观看者持续积压，未能及时恢复视频发送", Cause: diagnostics.New("viewer queue recovery timed out before a complete keyframe was sent")}
	}
	if s.peerReadyClosed && !s.waitingSince.IsZero() && now.Sub(s.waitingSince) > keyFrameTimeout {
		return problem(503, "KEY_FRAME_TIMEOUT", "设备未能及时提供可解码关键帧")
	}
	return nil
}

// Per-hub encoder reset cooldown prevents back-to-back RESET_VIDEO storms on a
// shared capture stream. Requests arriving during cooldown are deferred rather
// than dropped, and skipped automatically if a keyframe already recovered them.
func (s *session) requestVideoReset() {
	h := s.hub
	if h == nil || s.ctx.Err() != nil {
		return
	}
	h.mu.Lock()
	source := h.source
	if source == nil {
		h.mu.Unlock()
		return
	}
	cooldown := h.resetCooldown()
	now := time.Now()
	if !h.lastVideoResetAt.IsZero() {
		elapsed := now.Sub(h.lastVideoResetAt)
		if elapsed < cooldown {
			if !h.videoResetPending || h.videoResetSource != source {
				h.clearVideoResetTimerLocked()
				h.videoResetPending = true
				h.videoResetSource = source
				h.videoResetTimer = time.AfterFunc(cooldown-elapsed, func() { h.runDeferredVideoReset(source) })
			}
			h.mu.Unlock()
			return
		}
	}
	h.clearVideoResetTimerLocked()
	h.lastVideoResetAt = now
	sender := h.resetVideoSender
	h.mu.Unlock()
	if sender != nil {
		sender(s, source)
		return
	}
	s.sendResetVideo(source)
}

func (h *hub) resetCooldown() time.Duration {
	if h.resetCooldownOverride > 0 {
		return h.resetCooldownOverride
	}
	return videoResetCooldown
}

func (h *hub) clearVideoResetTimerLocked() {
	if h.videoResetTimer != nil {
		h.videoResetTimer.Stop()
		h.videoResetTimer = nil
	}
	h.videoResetPending = false
	h.videoResetSource = nil
}

func (h *hub) runDeferredVideoReset(expectedSource *capture.Stream) {
	h.mu.Lock()
	if !h.videoResetPending || h.videoResetSource != expectedSource || h.source != expectedSource {
		h.mu.Unlock()
		return
	}
	h.videoResetPending = false
	h.videoResetTimer = nil
	h.videoResetSource = nil
	var requester *session
	for _, member := range h.members {
		member.mu.Lock()
		needs := member.ctx.Err() == nil && member.awaitingKey && (!member.waitingSince.IsZero() || !member.backpressureSince.IsZero())
		member.mu.Unlock()
		if needs {
			requester = member
			break
		}
	}
	if requester == nil {
		h.mu.Unlock()
		return
	}
	h.lastVideoResetAt = time.Now()
	sender := h.resetVideoSender
	h.mu.Unlock()
	if sender != nil {
		sender(requester, expectedSource)
		return
	}
	requester.sendResetVideo(expectedSource)
}
