package previews

import (
	"context"
	"errors"
	"testing"
	"time"

	"droidharbor/internal/adb"
	"droidharbor/internal/leases"
)

func TestBlockDeviceCancelsOldPreviewAndAllowsFreshCapture(t *testing.T) {
	fixture := newPreviewADB(t, screenshotPNG(t))
	client, err := adb.NewClient(fixture.address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	source := &previewTestSource{link: leases.Link{DeviceID: "device", LinkID: "usb", TransportID: 9, Generation: 1}, ctx: ctx, live: true}
	manager := New(ctx, source, client)
	defer manager.Close()
	result := make(chan error, 1)
	go func() { _, err := manager.Get(ctx, "device"); result <- err }()
	select {
	case <-fixture.started:
	case <-ctx.Done():
		t.Fatal("preview never opened")
	}
	release, err := manager.BlockDevice(ctx, "device")
	close(fixture.release)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-result; err == nil {
		t.Fatal("pre-reboot preview returned a frame")
	}
	if _, err := manager.Get(ctx, "device"); !errors.Is(err, ErrDevicePaused) {
		t.Fatalf("preview started during reboot: %v", err)
	}
	release()
	if frame, err := manager.Get(ctx, "device"); err != nil || len(frame.JPEG) == 0 || fixture.callCount() != 2 {
		t.Fatalf("fresh preview did not resume: %v, calls=%d", err, fixture.callCount())
	}
}
