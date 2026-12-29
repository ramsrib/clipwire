package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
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
	temp, chosen, sock := t.TempDir(), t.TempDir(), testSocket(t)
	unixServer(t, sock, serveHandler(sock, time.Now(), func() ([]byte, error) { return pngMagic, nil }, nil))
	pull := func(args ...string) string {
		code, stdout, stderr := runCLI(t, []string{"TMPDIR=" + temp}, append([]string{"pull", "--socket", sock}, args...)...)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		return strings.TrimSpace(stdout)
	}
	want := map[string]bool{
		pull():                                false, // temporary, once it is old
		pull("--dir", chosen):                 true,
		pull("--dir", temp):                   true, // asked for, even in the temp directory
		pull("--dir", ""):                     true, // e.g. from a script's empty variable
		filepath.Join(temp, "clip-123.png"):   true, // e.g. an exported video frame
		filepath.Join(temp, "clip-final.png"): true,
	}
	old := time.Now().Add(-48 * time.Hour)
	for path := range want {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			writeFile(t, path, "image", 0o600)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	pull()
	pull("--dir", chosen)
	pull("--dir", temp)
	pull("--dir", "")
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
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	for path, message := range map[string]string{file: "is not a socket", live: "already listening"} {
		done := make(chan error, 1)
		go func() {
			done <- runServe(ctx, []string{"--socket", path}, func(_ *tunnelManager, ctx context.Context) { <-ctx.Done() })
		}()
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

// A daemon can take seconds to stop its tunnels. launchd or a user may start the
// next one in that time.
func TestServeReplaced(t *testing.T) {
	t.Parallel()
	if !laptopSupported {
		t.Skip("serve is macOS only")
	}
	sock := testSocket(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	supervising, closeTunnels, stopped := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		stopped <- runServe(ctx, []string{"--socket", sock}, func(_ *tunnelManager, ctx context.Context) {
			close(supervising)
			<-ctx.Done()
			<-closeTunnels
		})
	}()
	select {
	case <-supervising:
	case err := <-stopped:
		t.Fatalf("serve did not start: %v", err)
	}
	stop()
	waitGone(t, sock)
	unixServer(t, sock, http.NotFoundHandler())
	close(closeTunnels)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("replacement lost its socket: %v", err)
	}
	conn.Close()
}

func waitGone(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is still there", path)
		}
	}
}

func TestServeStopsOnSignal(t *testing.T) {
	t.Parallel()
	if !laptopSupported {
		t.Skip("serve is macOS only")
	}
	sock := testSocket(t)
	cmd := exec.Command(os.Args[0], "serve", "--socket", sock, "--tunnels", sock+"-none")
	cmd.Env = []string{"CLIPWIRE_TEST_MAIN=1", "HOME=" + filepath.Dir(sock)}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	// The first line says that serve is listening.
	if _, err := stderr.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	waitGone(t, sock)
}

// Not parallel: a child another test is just starting briefly holds a copy of
// the listener closed here, and the socket would still answer.
func TestServeReclaimsStaleSocket(t *testing.T) {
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

func TestDoctorNamedSocket(t *testing.T) {
	t.Parallel()
	tunnels := filepath.Join(t.TempDir(), "tunnels")
	writeFile(t, tunnels, "# no aliases\n", 0o600)
	missing := testSocket(t)
	laptopDetail, laptopRoleDetail := "not running: "+missing, "not running: "
	if !laptopSupported {
		laptopDetail, laptopRoleDetail = "only on macOS", "only on macOS"
	}
	for _, tc := range []struct {
		name, role, result, detail string
		args                       []string
		code                       int
		laptopOnly                 bool
	}{
		{"laptop socket", "laptop", "FAIL", laptopDetail, []string{"--socket", missing}, 1, false},
		{"target socket", "target", "FAIL", missing, []string{"--remote-socket", missing}, 1, false},
		// The laptop is told the path its tunnels use on the targets.
		{"target socket on the laptop", "target", "warn", missing, []string{"--remote-socket", missing, "--tunnels", tunnels}, 1, true},
		// Such a Mac can also be a target itself.
		{"target role on the laptop", "target", "FAIL", missing, []string{"--role", "target", "--remote-socket", missing, "--tunnels", tunnels}, 1, true},
		{"laptop role", "laptop", "FAIL", laptopRoleDetail, []string{"--role", "laptop"}, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.laptopOnly && !laptopSupported {
				t.Skip("the laptop role is macOS only")
			}
			code, stdout, stderr := runCLI(t, nil, append([]string{"doctor", "--json"}, tc.args...)...)
			var report doctorReport
			if err := json.Unmarshal([]byte(stdout), &report); err != nil {
				t.Fatalf("%v: %s %s", err, stdout, stderr)
			}
			found := false
			for _, check := range report.Checks {
				found = found || (check.Role == tc.role && check.Result == tc.result && strings.Contains(check.Detail, tc.detail) && check.Fix != "")
			}
			if code != tc.code || !found {
				t.Fatalf("exit %d: %s", code, stdout)
			}
		})
	}
}

// A script passes an empty role when its variable is unset.
func TestDoctorRejectsUnknownRole(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"", "server"} {
		code, stdout, stderr := runCLI(t, nil, "doctor", "--json", "--role", role, "--remote-socket", testSocket(t))
		if code != 2 || stdout != "" || !strings.Contains(stderr, "must be laptop or target") {
			t.Errorf("--role %q: exit %d: %s%s", role, code, stdout, stderr)
		}
	}
}

// launchctl load can exit 0 when launchd refuses the job.
func TestSetupInstallDaemon(t *testing.T) {
	t.Parallel()
	for state, want := range map[string]int{"running": 0, "spawn scheduled": 1} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, name := range []string{"setup.sh", "install/com.ramsrib.clipwire.plist"} {
				data, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(root, "repo", name), string(data), 0o600)
			}
			writeFile(t, filepath.Join(root, "bin/go"), "#!/bin/sh\n", 0o700)
			writeFile(t, filepath.Join(root, "bin/sleep"), "#!/bin/sh\n", 0o700)
			writeFile(t, filepath.Join(root, "bin/launchctl"), "#!/bin/sh\ncase $1 in load) ;; print) echo '	state = "+state+"' ;; *) exit 5 ;; esac\n", 0o700)
			cmd := exec.Command("bash", filepath.Join(root, "repo/setup.sh"), "install-daemon")
			cmd.Env = []string{"HOME=" + root, "PATH=" + root + "/bin:/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if commandExitCode(err) != want || strings.Contains(string(out), "installed and started") != (want == 0) {
				t.Fatalf("exit %d, want %d: %s", commandExitCode(err), want, out)
			}
		})
	}
}

func tmuxBinding(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "bind-key C-v ") {
			return line
		}
	}
	t.Fatalf("no binding in %s", path)
	return ""
}

func TestTmuxBinding(t *testing.T) {
	t.Parallel()
	line := tmuxBinding(t, "install/clipwire.tmux")
	if readme := tmuxBinding(t, "README.md"); readme != line {
		t.Errorf("README.md binding differs from install/clipwire.tmux:\n%s\n%s", readme, line)
	}
	home := t.TempDir()
	// tmux itself may be only in Homebrew's directory, too.
	writeFile(t, filepath.Join(home, "brew/tmux"), "#!/bin/sh\n"+
		"case \" $* \" in *' -l '*) echo 'display-message: unknown flag -l' >&2; exit 1 ;; esac\n"+ // tmux 3.3a
		"echo \"$@\"\n", 0o700)
	body := strings.TrimSuffix(strings.TrimPrefix(line, "bind-key C-v run-shell '"), "'")
	// Keep the test host's own Homebrew out of reach.
	body = strings.ReplaceAll(body, "/opt/homebrew/bin", home+"/brew")
	// setup.sh push installs to ~/.local/bin. A copy left there must not win over
	// a later install.
	press := func(dir, script string) string {
		writeFile(t, filepath.Join(home, dir, "clipwire"), "#!/bin/sh\n"+script+"\n", 0o700)
		cmd := exec.Command("sh", "-c", body)
		cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	for _, dir := range []string{".local/bin", "go/bin"} {
		if out := press(dir, "echo /from/"+dir+".png"); !strings.Contains(out, "send-keys") || !strings.Contains(out, "/from/"+dir+".png") {
			t.Fatalf("want the %s copy: %s", dir, out)
		}
	}
	// tmux expands # and % in a message unless they are doubled.
	if out := press("go/bin", "echo 'clipwire: 100% #S' >&2; exit 3"); !strings.Contains(out, "display-message") || !strings.Contains(out, "clipwire: 100%% ##S") {
		t.Fatalf("pull error not shown: %s", out)
	}
}
