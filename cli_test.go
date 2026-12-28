package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary stands in for clipwire: startTunnel re-executes it, and
// runCLI uses it to check real exit codes and output.
func TestMain(m *testing.M) {
	if os.Getenv("CLIPWIRE_TEST_MAIN") == "1" || (len(os.Args) > 1 && os.Args[1] == "_tunnel-exec") {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runCLI(t *testing.T, env []string, args ...string) (int, string, string) {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append([]string{"CLIPWIRE_TEST_MAIN=1", "HOME=" + home, "TMPDIR=" + home, "PATH=" + home}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestPullKeepsUserFiles(t *testing.T) {
	t.Parallel()
	temp, chosen := t.TempDir(), t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	want := map[string]bool{
		filepath.Join(temp, "clip-123.png"):     false, // our own old image
		filepath.Join(temp, "clip-final.png"):   true,
		filepath.Join(chosen, "clip-123.png"):   true,
		filepath.Join(chosen, "clip-final.png"): true,
	}
	for path := range want {
		writeFile(t, path, "image", 0o600)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	missing := testSocket(t)
	for _, args := range [][]string{{"pull", "--socket", missing}, {"pull", "--socket", missing, "--dir", chosen}} {
		if code, _, stderr := runCLI(t, []string{"TMPDIR=" + temp}, args...); code != 4 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
	}
	for path, kept := range want {
		if _, err := os.Stat(path); (err == nil) != kept {
			t.Errorf("%s: kept=%t, want %t", path, err == nil, kept)
		}
	}
}

func TestServeRefusesOccupiedPath(t *testing.T) {
	t.Parallel()
	if !laptopSupported {
		t.Skip("serve is macOS only")
	}
	file, live := testSocket(t), testSocket(t)
	writeFile(t, file, "notes", 0o600)
	unixServer(t, live, http.NotFoundHandler())
	for path, message := range map[string]string{file: "is not a socket", live: "already listening"} {
		done := make(chan error, 1)
		go func() { done <- runServe([]string{"--socket", path, "--tunnels", path + "-none"}) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), message) {
				t.Errorf("got %v, want %q", err, message)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("serve took over the path (want %q)", message)
		}
	}
	if data, err := os.ReadFile(file); string(data) != "notes" {
		t.Errorf("file replaced: %v", err)
	}
	if conn, err := net.Dial("unix", live); err != nil {
		t.Errorf("running daemon lost its socket: %v", err)
	} else {
		conn.Close()
	}
}

func TestServeReclaimsStaleSocket(t *testing.T) {
	t.Parallel()
	sock := testSocket(t)
	if err := removeStaleSocket(sock); err != nil {
		t.Fatalf("missing path: %v", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	_ = ln.Close()
	if err := removeStaleSocket(sock); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("stale socket still there: %v", err)
	}
}

func TestDoctorLaptop(t *testing.T) {
	t.Parallel()
	if !laptopSupported {
		t.Skip("the laptop role is macOS only")
	}
	tunnels := filepath.Join(t.TempDir(), "tunnels")
	writeFile(t, tunnels, "# no aliases\n", 0o600)
	doctor := func(t *testing.T, sock string, args ...string) (int, map[string]doctorCheck) {
		args = append([]string{"doctor", "--json", "--socket", sock, "--remote-socket", sock + "-none", "--tunnels", tunnels}, args...)
		code, stdout, stderr := runCLI(t, nil, args...)
		var report doctorReport
		if err := json.Unmarshal([]byte(stdout), &report); err != nil {
			t.Fatalf("%v: %s %s", err, stdout, stderr)
		}
		checks := make(map[string]doctorCheck)
		for _, check := range report.Checks {
			checks[check.Role+" "+check.Check] = check
		}
		return code, checks
	}
	t.Run("daemon stopped", func(t *testing.T) {
		code, checks := doctor(t, testSocket(t))
		if check := checks["laptop daemon /health"]; code != 1 || check.Result != "FAIL" || !strings.Contains(check.Detail, "not running") {
			t.Fatalf("exit %d: %+v", code, checks)
		}
	})
	t.Run("image", func(t *testing.T) {
		sock := testSocket(t)
		read := func() ([]byte, error) { return nil, errors.New("clipboard unavailable") }
		unixServer(t, sock, serveHandler(sock, time.Now(), read, func() []tunnelStatus { return []tunnelStatus{} }))
		if code, checks := doctor(t, sock); code != 0 {
			t.Fatalf("without --image: exit %d: %+v", code, checks)
		}
		if code, checks := doctor(t, sock, "--image"); code != 1 || checks["laptop image"].Result != "FAIL" {
			t.Fatalf("with --image: exit %d: %+v", code, checks)
		}
	})
}
