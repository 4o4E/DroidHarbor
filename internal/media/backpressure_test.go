package media

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"droidharbor/internal/capture"
	"droidharbor/internal/identity"
	"droidharbor/internal/scrcpy"
	"droidharbor/internal/storage"
)

func boundedViewer() *session {
	return &session{manager: &Manager{deps: Dependencies{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}},
		hub: &hub{epoch: 1}, ctx: context.Background(), peerReadyClosed: true,
		frames: make(chan *videoFrame, maxQueuedFrames), frameGenerations: make(map[*videoFrame]uint64)}
}

func TestFrameQueueLimitScalesWithTargetFPS(t *testing.T) {
	cases := []struct {
		fps  int
		want int
	}{
		{0, minQueuedFrames},
		{30, 12},
		{60, 18},
		{90, 27},
		{120, 36},
		{240, maxQueuedFrames},
	}
	for _, tc := range cases {
		if got := frameQueueLimit(tc.fps); got != tc.want {
			t.Fatalf("frameQueueLimit(%d) = %d, want %d", tc.fps, got, tc.want)
		}
	}
}

func TestViewerBurstRecoversAtCompleteKeyframeWithoutLockingReadyInput(t *testing.T) {
	for _, test := range []struct {
		name             string
		targetFPS        int
		count, size      int
	}{
		{"frame-count-60fps", 60, frameQueueLimit(60), 1},
		{"frame-count-120fps", 120, frameQueueLimit(120), 1},
		{"bytes-8mib", 60, 4, maxFrameQueueBytes / 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, other := boundedViewer(), boundedViewer()
			other.hub = s.hub
			initial := &videoFrame{epoch: 1, key: true, timestamp: 1, targetFPS: test.targetFPS}
			if sent, notice := s.markFrameSent(initial, 0); !sent || !notice || !s.acknowledgeFrame(1, 1) {
				t.Fatal("initial frame was not ready")
			}
			if err := other.offerFrame(initial); err != nil {
				t.Fatal(err)
			}
			for i := range test.count {
				if err := s.offerFrame(&videoFrame{epoch: 1, size: test.size, targetFPS: test.targetFPS, key: i == 0}); err != nil {
					t.Fatal(err)
				}
			}
			generation := s.frameGeneration
			if err := s.offerFrame(&videoFrame{epoch: 1, size: 1, targetFPS: test.targetFPS}); err != nil {
				t.Fatalf("transient burst ended viewer: %v", err)
			}
			if !s.awaitingKey || s.queuedFrameBytes != 0 || len(s.frames) != 0 || s.frameCurrent(initial, generation) {
				t.Fatal("incomplete GOP survived overflow")
			}
			if !s.frameReady(1) {
				t.Fatal("same-epoch backpressure unexpectedly revoked established input readiness")
			}
			if len(other.frames) != 1 || other.frameGeneration != 0 {
				t.Fatal("other viewer's queue was changed")
			}
			for range 20 {
				if err := s.offerFrame(&videoFrame{epoch: 1, size: 1, targetFPS: test.targetFPS}); err != nil {
					t.Fatal(err)
				}
			}
			if len(s.frames) != 0 {
				t.Fatal("P frames were forwarded without a keyframe")
			}
			deadline := s.backpressureSince.Add(keyFrameTimeout)
			key := &videoFrame{epoch: 1, size: 16, targetFPS: test.targetFPS, key: true, timestamp: 100}
			if err := s.offerFrame(key); err != nil {
				t.Fatal(err)
			}
			generation = s.frameGenerations[key]
			s.requestKeyFrame()
			if s.frameGenerations[key] != generation || len(s.frames) != 1 {
				t.Fatal("duplicate PLI discarded the pending recovery keyframe")
			}
			if err := s.frameWaitError(deadline); err == nil {
				t.Fatal("queuing a keyframe incorrectly cleared recovery deadline")
			}
			if sent, notice := s.markFrameSent(key, generation); !sent || notice {
				t.Fatalf("already-ready recovery keyframe = (%v, %v), want (true, false)", sent, notice)
			}
			if err := s.frameWaitError(deadline); err != nil {
				t.Fatalf("successful sending retained backpressure failure: %v", err)
			}
			if !s.frameReady(1) {
				t.Fatal("ready state did not remain active across same-epoch recovery")
			}
		})
	}
}

func TestUnreadyViewerBackpressureStillRequiresBoundaryAcknowledgement(t *testing.T) {
	s := boundedViewer()
	initial := &videoFrame{epoch: 1, key: true, timestamp: 1, targetFPS: 60}
	if sent, notice := s.markFrameSent(initial, 0); !sent || !notice {
		t.Fatal("initial keyframe did not emit frame-boundary")
	}
	// Do not acknowledge initial frame; viewer is still unready.
	for i := range frameQueueLimit(60) {
		if err := s.offerFrame(&videoFrame{epoch: 1, size: 1, targetFPS: 60, key: i == 0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.offerFrame(&videoFrame{epoch: 1, size: 1, targetFPS: 60}); err != nil {
		t.Fatal(err)
	}
	if s.frameReady(1) || s.acknowledgeFrame(1, 1) {
		t.Fatal("unready viewer kept pre-recovery boundary after overflow")
	}
	key := &videoFrame{epoch: 1, size: 16, targetFPS: 60, key: true, timestamp: 100}
	if err := s.offerFrame(key); err != nil {
		t.Fatal(err)
	}
	generation := s.frameGenerations[key]
	if sent, notice := s.markFrameSent(key, generation); !sent || !notice {
		t.Fatalf("unready recovery keyframe = (%v, %v), want (true, true)", sent, notice)
	}
	if s.frameReady(1) || !s.acknowledgeFrame(1, 100) || !s.frameReady(1) {
		t.Fatal("unready recovery bypassed actual presentation acknowledgement")
	}
}

func TestRepeatedOverflowCannotExtendRecoveryDeadline(t *testing.T) {
	s := boundedViewer()
	for range 2 {
		for i := range minQueuedFrames {
			if err := s.offerFrame(&videoFrame{size: 1, key: i == 0}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.offerFrame(&videoFrame{size: 1}); err != nil {
			t.Fatal(err)
		}
		if s.queuedFrameBytes != 0 || len(s.frames) != 0 {
			t.Fatal("overflow exceeded bounded queue")
		}
		if s.backpressureSince.IsZero() {
			t.Fatal("missing recovery deadline")
		}
		// Keep the original deadline even after another GOP arrives and overflows.
		if s.waitingSince != s.backpressureSince {
			t.Fatal("repeat overflow restarted recovery timer")
		}
	}
	err := s.frameWaitError(s.backpressureSince.Add(keyFrameTimeout))
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "SLOW_VIEWER" || failure.Cause == nil {
		t.Fatalf("persistent congestion did not retain a diagnostic failure: %v", err)
	}
}

func TestDequeuedOldGenerationDoesNotConsumeNewQueueBudget(t *testing.T) {
	s := boundedViewer()
	old := &videoFrame{key: true, size: maxSingleFrameBytes}
	if err := s.offerFrame(old); err != nil {
		t.Fatal(err)
	}
	if err := s.offerFrame(&videoFrame{size: maxSingleFrameBytes}); err != nil {
		t.Fatal(err)
	}
	generation := s.frameGenerations[old]
	<-s.frames // Sender has dequeued, but has not yet acquired the accounting lock.
	key := &videoFrame{key: true, size: 16}
	if err := s.offerFrame(key); err != nil {
		t.Fatal(err)
	}
	if len(s.frames) != 1 || <-s.frames != key || s.queuedFrameBytes != 16 || s.frameCurrent(old, generation) {
		t.Fatal("dequeued old frame leaked budget or survived queue invalidation")
	}
	if _, exists := s.frameGenerations[old]; exists {
		t.Fatal("old dequeued generation remained eligible for sending")
	}
}

func TestOversizedSingleFrameStillFailsWithoutChangingQueuedContent(t *testing.T) {
	s := boundedViewer()
	key := &videoFrame{key: true, size: 8}
	if err := s.offerFrame(key); err != nil {
		t.Fatal(err)
	}
	err := s.offerFrame(&videoFrame{key: true, size: maxSingleFrameBytes + 1})
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != "SLOW_VIEWER" {
		t.Fatalf("oversized frame was accepted: %v", err)
	}
	if s.queuedFrameBytes != 8 || len(s.frames) != 1 || <-s.frames != key {
		t.Fatal("oversized frame altered bounded queue")
	}
}

func TestRepeatedKeyframeFeedbackSharesOutstandingRequest(t *testing.T) {
	s := boundedViewer()
	s.requestKeyFrame()
	generation, deadline := s.frameGeneration, s.waitingSince
	s.requestKeyFrame()
	if s.frameGeneration != generation || s.waitingSince != deadline {
		t.Fatal("duplicate feedback restarted generation or deadline")
	}
	key := &videoFrame{epoch: 1, key: true, size: 16, timestamp: 100}
	if err := s.offerFrame(key); err != nil {
		t.Fatal(err)
	}
	s.requestKeyFrame()
	if s.frameGeneration != generation || s.waitingSince != deadline || len(s.frames) != 1 {
		t.Fatal("duplicate feedback discarded a queued but unsent keyframe")
	}
	if err := s.frameWaitError(deadline.Add(keyFrameTimeout + time.Millisecond)); err == nil {
		t.Fatal("keyframe request never timed out")
	}
	if sent, _ := s.markFrameSent(key, generation); !sent {
		t.Fatal("requested keyframe could not complete")
	}
	if err := s.frameWaitError(deadline.Add(keyFrameTimeout + time.Millisecond)); err != nil {
		t.Fatal("sent keyframe left the request outstanding")
	}
	s.requestKeyFrame()
	if s.frameGeneration == generation || s.waitingSince.IsZero() {
		t.Fatal("completed recovery prevented a later genuine keyframe request")
	}
}

func TestSameDimensionEncoderResetPreservesEpochAndInputReadiness(t *testing.T) {
	source := &capture.Stream{}
	h := &hub{
		source:   source,
		epoch:    1,
		width:    1080,
		height:   2400,
		config:   []byte{0, 0, 0, 1, 0x67},
		ptsSet:   true,
		members:  make(map[string]*session),
		inputs:   inputState{owners: map[string]*ownerInputs{"s1": {keys: map[int32]struct{}{62: {}}, pointers: map[int64]scrcpy.ControlMessage{}}}, keys: map[int32]heldKey{62: {count: 1}}},
	}
	s := &session{
		id: "s1", hub: h, ctx: context.Background(), peerReadyClosed: true,
		frames: make(chan *videoFrame, maxQueuedFrames), frameGenerations: make(map[*videoFrame]uint64),
	}
	h.members[s.id] = s
	initial := &videoFrame{source: source, epoch: 1, key: true, timestamp: 100}
	if sent, notice := s.markFrameSent(initial, 0); !sent || !notice || !s.acknowledgeFrame(1, 100) {
		t.Fatal("initial keyframe did not become ready")
	}
	if err := s.offerFrame(&videoFrame{source: source, epoch: 1, size: 64, timestamp: 200}); err != nil {
		t.Fatal(err)
	}
	if err := h.beginEpoch(source, scrcpy.Packet{Session: true, Width: 1080, Height: 2400}); err != nil {
		t.Fatalf("same-dimension encoder reset failed: %v", err)
	}
	if h.epoch != 1 || h.config != nil || h.ptsSet {
		t.Fatalf("same-dimension reset state = (epoch=%d, config=%v, ptsSet=%v), want (1, nil, false)", h.epoch, h.config, h.ptsSet)
	}
	if !s.frameReady(1) || !s.awaitingKey || len(s.frames) != 0 {
		t.Fatal("same-dimension reset revoked readiness or kept stale pre-reset frames")
	}
	if _, held := h.inputs.owners["s1"]; !held {
		t.Fatal("same-dimension reset released held inputs")
	}
	newKey := &videoFrame{source: source, epoch: 1, key: true, size: 80, timestamp: 300}
	if err := s.offerFrame(newKey); err != nil {
		t.Fatal(err)
	}
	if sent, notice := s.markFrameSent(newKey, s.frameGenerations[newKey]); !sent || notice {
		t.Fatalf("same-dimension recovery keyframe = (%v, %v), want (true, false)", sent, notice)
	}
}

func TestVideoResetCooldownDefersAndSkipsWhenRecovered(t *testing.T) {
	source := &capture.Stream{}
	var sent atomic.Int32
	sentCh := make(chan struct{}, 4)
	h := &hub{
		source:                source,
		epoch:                 1,
		members:               make(map[string]*session),
		resetCooldownOverride: 40 * time.Millisecond,
		resetVideoSender: func(_ *session, _ *capture.Stream) {
			sent.Add(1)
			sentCh <- struct{}{}
		},
	}
	s := &session{
		id: "s1", hub: h, ctx: context.Background(), peerReadyClosed: true,
		awaitingKey: true, waitingSince: time.Now(),
		frames: make(chan *videoFrame, maxQueuedFrames), frameGenerations: make(map[*videoFrame]uint64),
	}
	h.members[s.id] = s

	// First reset fires immediately.
	s.requestVideoReset()
	if got := sent.Load(); got != 1 {
		t.Fatalf("first reset count = %d, want 1", got)
	}
	<-sentCh

	// Second reset within cooldown is deferred, then fires once cooldown ends if still awaiting keyframe.
	s.requestVideoReset()
	if got := sent.Load(); got != 1 {
		t.Fatalf("reset fired during cooldown: count = %d", got)
	}
	select {
	case <-sentCh:
	case <-time.After(time.Second):
		t.Fatal("deferred reset never fired after cooldown")
	}
	if got := sent.Load(); got != 2 {
		t.Fatalf("deferred reset count = %d, want 2", got)
	}

	// Third reset within cooldown is skipped if a keyframe already satisfied the session.
	s.requestVideoReset()
	s.mu.Lock()
	s.awaitingKey = false
	s.waitingSince = time.Time{}
	s.mu.Unlock()
	time.Sleep(80 * time.Millisecond)
	if got := sent.Load(); got != 2 {
		t.Fatalf("deferred reset fired even though viewer already recovered: count = %d", got)
	}
}

func TestReleaseControlBypassesFrameReadyGate(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "release.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now()
	if _, err := db.Exec(`INSERT INTO admin_sessions(id,secret_hash,admin_credential_version,created_at,expires_at) VALUES('owner',?,'v',?,?)`, identity.Digest("test"), now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	m := &Manager{ctx: ctx, deps: Dependencies{DB: db, AdminVersion: "v", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	source := &capture.Stream{}
	h := &hub{manager: m, source: source, epoch: 1, width: 1080, height: 2400}

	send := func(s *session, seq uint64, kind string) controlReply {
		t.Helper()
		raw, err := json.Marshal(controlEnvelope{SessionID: s.id, CaptureEpoch: 1, Sequence: seq, Type: kind, Payload: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		s.handleControl(raw)
		var reply controlReply
		if err := json.Unmarshal(<-s.output, &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}

	ctrl := &session{manager: m, id: "ctrl", owner: "owner", mode: "control", hub: h, ctx: ctx, interactionCtx: ctx, output: make(chan []byte, 4)}
	if reply := send(ctrl, 1, "back"); reply.Status != "failed" || reply.ErrorCode != "FRAME_NOT_READY" {
		t.Fatalf("unready back reply = %+v, want FRAME_NOT_READY", reply)
	}
	if reply := send(ctrl, 2, "release"); reply.Status != "dispatched" {
		t.Fatalf("unready release reply = %+v, want dispatched", reply)
	}

	ro := &session{manager: m, id: "ro", owner: "owner", mode: "readonly", hub: h, ctx: ctx, interactionCtx: ctx, output: make(chan []byte, 4)}
	if reply := send(ro, 1, "release"); reply.Status != "failed" || reply.ErrorCode != "READ_ONLY_SESSION" {
		t.Fatalf("readonly release reply = %+v, want READ_ONLY_SESSION", reply)
	}
}
