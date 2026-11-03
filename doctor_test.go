package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoctorTarget(t *testing.T) {
	// Make the optional lsof check deterministic, regardless of the test host.
	t.Setenv("PATH", t.TempDir())
	sock := testSocket(t)
	var reads atomic.Int32
	unixServer(t, sock, serveHandler(sock, time.Now(), func() ([]byte, error) { reads.Add(1); return pngMagic, nil }, func() []tunnelStatus { return []tunnelStatus{} }))
	r := doctorReport{App: "clipwire", Version: version, Roles: []string{"target"}}
	r.target(sock, false)
	if reads.Load() != 0 {
		t.Fatal("doctor fetched clipboard without --image")
	}
	checks := make(map[string]doctorCheck)
	for _, check := range r.Checks {
		if check.Result == "FAIL" {
			t.Fatalf("healthy target failed: %+v", check)
		}
		if check.Result != "ok" && check.Fix == "" {
			t.Fatal("missing repair hint")
		}
		checks[check.Check] = check
	}
	for _, name := range []string{"socket exists", "socket type", "socket metadata", "socket holder", "connect", "daemon /health"} {
		if _, ok := checks[name]; !ok {
			t.Fatalf("missing %s", name)
		}
	}
	if checks["socket holder"].Result != "warn" {
		t.Fatal("unavailable lsof should only warn")
	}
	body, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(body), `"version":"0.2.0"`) {
		t.Fatalf("JSON: %s %v", body, err)
	}
	r.Checks = nil
	r.target(sock, true)
	if reads.Load() != 1 {
		t.Fatal("--image did not fetch exactly once")
	}
	last := r.Checks[len(r.Checks)-1]
	if last.Check != "image" || last.Result != "ok" || !strings.Contains(last.Detail, "200 PNG, 8 bytes") {
		t.Fatalf("image check: %+v", last)
	}
}

func TestDoctorBadTarget(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Run("not socket", func(t *testing.T) {
		sock := testSocket(t)
		if err := os.WriteFile(sock, nil, 0600); err != nil {
			t.Fatal(err)
		}
		r := &doctorReport{}
		r.target(sock, false)
		if last := r.Checks[len(r.Checks)-1]; last.Check != "socket type" || last.Result != "FAIL" {
			t.Fatalf("%+v", r.Checks)
		}
	})
	t.Run("dead socket", func(t *testing.T) {
		sock := testSocket(t)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		ln.SetUnlinkOnClose(false)
		_ = ln.Close()
		r := &doctorReport{}
		r.target(sock, false)
		if last := r.Checks[len(r.Checks)-1]; last.Check != "connect" || last.Result != "FAIL" {
			t.Fatalf("%+v", r.Checks)
		}
	})
	t.Run("old daemon", func(t *testing.T) {
		sock := testSocket(t)
		unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngMagic)
		}))
		r := &doctorReport{}
		r.target(sock, false)
		if last := r.Checks[len(r.Checks)-1]; last.Check != "daemon /health" || last.Result != "FAIL" || !strings.Contains(last.Detail, "pre-0.2 daemon") {
			t.Fatalf("%+v", r.Checks)
		}
	})
}
