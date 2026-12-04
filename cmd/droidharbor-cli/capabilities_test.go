package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func clientTestServer(t *testing.T, token string, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	writeTestClientConfig(t, "server="+server.URL+"\ntoken="+token+"\n")
}

func writeTestClientConfig(t *testing.T, contents string) {
	t.Helper()
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	directory := filepath.Join(home, ".config", "droidharbor")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config"), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCapabilitiesDoesNotForwardCredentialsOnRedirect(t *testing.T) {
	var received atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		fmt.Fprintln(w, `{"apiMajor":1,"features":{"callerCredentials":true}}`)
	}))
	defer destination.Close()
	clientTestServer(t, "test-private-bearer", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-private-bearer" {
			w.WriteHeader(401)
			return
		}
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	})
	_, failure := capabilities(nil)
	if failure == nil || failure.Code != "HTTP_ERROR" || !strings.Contains(failure.Message, "307") {
		t.Fatal("redirect was not rejected as an HTTP failure")
	}
	if received.Load() != 0 {
		t.Fatal("CLI contacted the redirect destination and could expose the bearer")
	}
}

func TestCapabilitiesRejectsIncompatibleAPIMajor(t *testing.T) {
	clientTestServer(t, "test-private-bearer", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"apiMajor":2,"features":{"callerCredentials":true},"optionalFutureField":true}`)
	})
	_, failure := capabilities(nil)
	if failure == nil || failure.Code != "API_INCOMPATIBLE" || failure.exitCode != 5 {
		t.Fatal("incompatible API was accepted")
	}
}
