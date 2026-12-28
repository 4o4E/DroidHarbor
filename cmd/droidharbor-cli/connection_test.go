package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBuildADBServerArgs(t *testing.T) {
	withOneDevice := buildADBServerArgs(15037, "DroidHarbor-Task-abc", true)
	wantWith := []string{"-L", "tcp:15037", "--one-device", "DroidHarbor-Task-abc", "nodaemon", "server"}
	if fmt.Sprint(withOneDevice) != fmt.Sprint(wantWith) {
		t.Fatalf("with --one-device = %v, want %v", withOneDevice, wantWith)
	}

	withoutOneDevice := buildADBServerArgs(15037, "DroidHarbor-Task-abc", false)
	wantWithout := []string{"-L", "tcp:15037", "nodaemon", "server"}
	if fmt.Sprint(withoutOneDevice) != fmt.Sprint(wantWithout) {
		t.Fatalf("without --one-device = %v, want %v", withoutOneDevice, wantWithout)
	}
}

func TestProbeADBServerVersionAcceptsNonLockedVersionsAndRejectsZero(t *testing.T) {
	cases := []struct {
		name      string
		response  string
		want      uint64
		wantError bool
	}{
		{name: "older protocol version 40", response: "OKAY00040028", want: 40},
		{name: "protocol version 41", response: "OKAY00040029", want: 41},
		{name: "future protocol version 42", response: "OKAY0004002a", want: 42},
		{name: "zero protocol version", response: "OKAY00040000", want: 0},
		{name: "rejected response", response: "FAIL0004nope", wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			go func() {
				conn, acceptErr := listener.Accept()
				if acceptErr != nil {
					return
				}
				defer conn.Close()
				var request [16]byte
				_, _ = conn.Read(request[:])
				_, _ = conn.Write([]byte(tc.response))
			}()
			port := listener.Addr().(*net.TCPAddr).Port
			got, err := probeADBServerVersion(port)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error, got version %d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("version = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProbeNativeADBCapabilitiesAllowsOlderVersions(t *testing.T) {
	dir := t.TempDir()
	var script string
	if runtime.GOOS == "windows" {
		script = filepath.Join(dir, "fake-adb.cmd")
		content := "@echo off\r\nif \"%1\"==\"version\" (\r\n  echo Android Debug Bridge version 1.0.40\r\n  echo Version 28.0.2-5303910\r\n  exit /b 0\r\n)\r\nif \"%1\"==\"--help\" (\r\n  echo Android Debug Bridge help without one-device\r\n  exit /b 1\r\n)\r\nexit /b 1\r\n"
		if err := os.WriteFile(script, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	} else {
		script = filepath.Join(dir, "fake-adb.sh")
		content := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo 'Android Debug Bridge version 1.0.40'\n  echo 'Version 28.0.2-5303910'\n  exit 0\nfi\nif [ \"$1\" = \"--help\" ]; then\n  echo 'Android Debug Bridge help without one-device'\n  exit 1\nfi\nexit 1\n"
		if err := os.WriteFile(script, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}

	capabilities, failure := probeNativeADBCapabilities(script)
	if failure != nil {
		t.Fatalf("older adb should not be rejected: %+v", failure)
	}
	if capabilities.oneDevice {
		t.Fatal("expected oneDevice=false when --help omits --one-device")
	}

	// Verify a binary that advertises --one-device is detected as supporting it.
	var modernScript string
	if runtime.GOOS == "windows" {
		modernScript = filepath.Join(dir, "modern-adb.cmd")
		content := "@echo off\r\nif \"%1\"==\"version\" (\r\n  echo Android Debug Bridge version 1.0.41\r\n  echo Version 34.0.4-10411341\r\n  exit /b 0\r\n)\r\nif \"%1\"==\"--help\" (\r\n  echo  --one-device SERIAL^|USB\r\n  exit /b 0\r\n)\r\nexit /b 1\r\n"
		if err := os.WriteFile(modernScript, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	} else {
		modernScript = filepath.Join(dir, "modern-adb.sh")
		content := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo 'Android Debug Bridge version 1.0.41'\n  echo 'Version 34.0.4-10411341'\n  exit 0\nfi\nif [ \"$1\" = \"--help\" ]; then\n  echo ' --one-device SERIAL|USB'\n  exit 0\nfi\nexit 1\n"
		if err := os.WriteFile(modernScript, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}

	modernCaps, modernFailure := probeNativeADBCapabilities(modernScript)
	if modernFailure != nil {
		t.Fatalf("modern adb should not be rejected: %+v", modernFailure)
	}
	if !modernCaps.oneDevice {
		t.Fatal("expected oneDevice=true when --help advertises --one-device")
	}
}

func TestRealADBServerOwnershipVerification(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("workspace platform-tools fixture is Windows-only")
	}
	adbPath, err := filepath.Abs(filepath.Join("..", "..", ".tools", "platform-tools", "adb.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(adbPath); err != nil {
		t.Skip("workspace platform-tools adb.exe not present")
	}
	capabilities, failure := probeNativeADBCapabilities(adbPath)
	if failure != nil {
		t.Fatalf("probeNativeADBCapabilities failed: %+v", failure)
	}
	if !capabilities.oneDevice {
		t.Fatal("expected bundled adb.exe to advertise --one-device")
	}
	home := t.TempDir()
	keyPath := filepath.Join(home, ".android", "adbkey")
	env := connectionADBEnvironment(home, keyPath)
	port, err := reserveLoopbackPort()
	if err != nil {
		t.Fatal(err)
	}
	args := buildADBServerArgs(port, "DroidHarbor-Task-test-ownership", capabilities.oneDevice)
	server, err := startOwnedADBServer(adbPath, args, env)
	if err != nil {
		t.Fatalf("startOwnedADBServer failed: %v", err)
	}
	defer func() {
		if stopErr := server.stop(); stopErr != nil {
			t.Errorf("server.stop failed: %v", stopErr)
		}
	}()
	if failure := waitForNativeADBServer(server, port); failure != nil {
		t.Fatalf("waitForNativeADBServer failed against real adb.exe: %+v", failure)
	}
}
