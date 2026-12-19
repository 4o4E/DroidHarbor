package leases

import (
	"context"
	"errors"
	"testing"

	"droidharbor/internal/identity"
)

func TestRebootReservationRetiresGrantsWithoutEndingLease(t *testing.T) {
	manager, _, source, _, bearer := newLeaseTestManager(t, 1)
	ctx := context.Background()
	secret := identity.Secret()
	lease := claimForTest(t, manager, bearer, "reboot-task", secret, "reboot-key")
	principal, err := manager.Authenticate(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := manager.Grant(ctx, principal, lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = manager.ReserveDeviceReboot(ctx, lease.DeviceID, lease.Generation-1, true); !errors.Is(err, ErrRebootLeaseChanged) || grant.Check() != nil {
		t.Fatalf("stale confirmation affected the current task: %v", err)
	}
	preflight, err := manager.ReserveDeviceReboot(ctx, lease.DeviceID, lease.Generation, true)
	if err != nil {
		t.Fatal(err)
	}
	preflight.Release()
	if err := grant.Check(); err != nil {
		t.Fatalf("aborted preflight broke the task connection: %v", err)
	}
	reservation, err := manager.ReserveDeviceReboot(ctx, lease.DeviceID, lease.Generation, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := reservation.BeginCleanup(); err != nil {
		t.Fatal(err)
	}
	if grant.Err() == nil {
		t.Fatal("old ADB grant was not canceled")
	}
	if _, err = manager.ReserveDeviceReboot(ctx, lease.DeviceID, lease.Generation, true); !errors.Is(err, ErrDeviceRebooting) {
		t.Fatalf("concurrent reboot: %v", err)
	}
	source.setLinks()
	active, err := manager.Get(ctx, principal, lease.ID)
	if err != nil || active.Status != LeaseActive || !active.ExpiresAt.Equal(lease.ExpiresAt) {
		t.Fatalf("offline changed lease: %+v, %v", active, err)
	}
	if err = reservation.Check(); err != nil {
		t.Fatal(err)
	}
	newLink := grant.Link()
	newLink.Generation++
	newLink.TransportID++
	source.setLinks(newLink)
	if _, err = manager.Grant(ctx, principal, lease.ID); !errors.Is(err, ErrDeviceRebooting) {
		t.Fatalf("ADB grant issued during recovery: %v", err)
	}
	reservation.Release()
	replacement, err := manager.Grant(ctx, principal, lease.ID)
	if err != nil || replacement.Link() != newLink || grant.Err() == nil {
		t.Fatalf("new connection did not use verified replacement: %v, %v", replacement, err)
	}
}

func TestRebootReservationDeniesNewClaimsAndDetectsReleaseBeforeDispatch(t *testing.T) {
	manager, _, _, _, bearer := newLeaseTestManager(t, 1)
	ctx := context.Background()
	idle, err := manager.ReserveDeviceReboot(ctx, "a", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	secret := identity.Secret()
	request := ClaimRequest{TaskID: "new-task", TaskSecret: secret, IdempotencyKey: "reboot-claim"}
	if _, err := manager.Claim(ctx, bearer, request); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("claimed device during reboot: %v", err)
	}
	idle.Release()
	lease, err := manager.Claim(ctx, bearer, request)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := manager.Authenticate(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := manager.ReserveDeviceReboot(ctx, lease.DeviceID, lease.Generation, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reservation.Release()
	if _, err = manager.Release(ctx, principal, lease.ID); err != nil {
		t.Fatal(err)
	}
	if err = reservation.BeginCleanup(); !errors.Is(err, ErrRebootLeaseChanged) {
		t.Fatalf("cleanup after release: %v", err)
	}
	if err = reservation.Check(); !errors.Is(err, ErrRebootLeaseChanged) {
		t.Fatalf("dispatch after release: %v", err)
	}
}
