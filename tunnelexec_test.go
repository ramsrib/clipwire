package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A subprocess test helper exercises real EOF/signals/process groups, without
// invoking ssh, depending on a shell, or connecting to any host.
func TestTunnelHelper(t *testing.T) {
	if os.Getenv("CLIPWIRE_TEST_HELPER") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "watchdog":
		os.Exit(runTunnelExec(append([]string{"--"}, args[1:]...)))
	case "serve":
		if _, err := startTunnel(args[1], "alias", "/local.sock", "/remote.sock"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
	case "exit":
		fmt.Fprintln(os.Stderr, "child error")
		os.Exit(37)
	case "child", "ignore":
		if args[0] == "ignore" {
			signal.Ignore(syscall.SIGTERM)
		}
		group, _ := syscall.Getpgid(0)
		fmt.Fprintf(os.Stderr, "ready %d %d\n", os.Getpid(), group)
		for {
			var data [1]byte
			if _, err := os.Stdin.Read(data[:]); err != nil {
				os.Exit(12)
			}
		}
	}
	os.Exit(2)
}

func helperArgs(mode string) []string { return []string{"-test.run=^TestTunnelHelper$", "--", mode} }

func TestWatchdog(t *testing.T) {
	for _, mode := range []string{"eof", "sigterm", "kill deadline", "child exit"} {
		t.Run(mode, func(t *testing.T) {
			childMode := "child"
			if mode == "kill deadline" {
				childMode = "ignore"
			}
			if mode == "child exit" {
				childMode = "exit"
			}
			args := append(helperArgs("watchdog"), os.Args[0])
			args = append(args, helperArgs(childMode)...)
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "CLIPWIRE_TEST_HELPER=1")
			lease, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			defer func() { _ = cmd.Process.Kill() }()
			childPID := 0
			defer func() {
				if childPID != 0 {
					_ = syscall.Kill(-childPID, syscall.SIGKILL)
				}
			}()
			lineC := make(chan string, 1)
			go func() {
				scanner := bufio.NewScanner(stderr)
				if scanner.Scan() {
					lineC <- scanner.Text()
				} else {
					lineC <- ""
				}
				_, _ = io.Copy(io.Discard, stderr)
			}()
			var line string
			select {
			case line = <-lineC:
			case <-time.After(5 * time.Second):
				t.Fatal("child did not start")
			}
			if mode == "child exit" {
				if line != "child error" {
					t.Fatalf("stderr not forwarded: %q", line)
				}
			} else {
				fields := strings.Fields(line)
				if len(fields) != 3 || fields[0] != "ready" {
					t.Fatalf("child: %q", line)
				}
				childPID, _ = strconv.Atoi(fields[1])
				group, _ := strconv.Atoi(fields[2])
				if childPID == 0 || group != childPID || group == cmd.Process.Pid {
					t.Fatal("child does not have its own process group")
				}
			}
			started := time.Now()
			if mode == "sigterm" {
				_ = cmd.Process.Signal(syscall.SIGTERM)
			} else if mode != "child exit" {
				_ = lease.Close()
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			var waitErr error
			select {
			case waitErr = <-done:
			case <-time.After(6 * time.Second):
				t.Fatal("watchdog did not exit")
			}
			want := 128 + int(syscall.SIGTERM)
			if mode == "child exit" {
				want = 37
			}
			if mode == "kill deadline" {
				want = 128 + int(syscall.SIGKILL)
				if time.Since(started) < 3*time.Second {
					t.Fatal("killed before grace elapsed")
				}
			}
			if code := commandExitCode(waitErr); code != want {
				t.Fatalf("exit=%d want=%d (%v)", code, want, waitErr)
			}
			if childPID != 0 {
				if err := syscall.Kill(childPID, 0); err != syscall.ESRCH {
					t.Fatalf("child still alive after watchdog: %v", err)
				}
				childPID = 0
			}
		})
	}
}

// fakeSSH models what matters of an alias whose config has a RemoteCommand and
// a LocalForward the interactive session already holds. It authenticates once
// the "online" file exists; a "refuse" file makes the target reject the forward.
const fakeSSH = `#!/bin/sh
dir=$(dirname "$0")
for arg; do
	[ "$previous" = -R ] && mapping=$arg
	previous=$arg
	case $arg in
	ControlPath=*) control=${arg#*=} ;;
	ClearAllForwardings=yes) cleared=1 ;;
	RemoteCommand=none) command=none ;;
	forward) forward=1 ;;
	esac
done
if [ -n "$forward" ]; then
	# The real ssh exits 0 without forwarding anything if no -R is given.
	[ "$mapping" = /remote.sock:/local.sock ] || { echo "wrong forward: $mapping" >&2; exit 255; }
	[ -e "$dir/refuse" ] || exit 0
	echo "remote port forwarding failed" >&2
	exit 255
fi
[ -n "$cleared" ] || { echo "bind: Address already in use" >&2; exit 255; }
[ -n "$command" ] || { echo "Cannot execute command-line and remote command." >&2; exit 255; }
until [ -e "$dir/online" ]; do sleep 0.02; done
# ssh adds a 17-byte suffix while binding; Darwin's limit is 103 bytes.
[ ${#control} -le 86 ] || { echo "ControlPath too long" >&2; exit 255; }
: >"$control"
echo "$control" >"$dir/control"
exec cat >/dev/null
`

// SIGKILL gives serve no chance to clean up after its tunnels.
func TestKilledServeLeavesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir+"/ssh", fakeSSH, 0o700)
	writeFile(t, dir+"/online", "", 0o600)
	cmd := exec.Command(os.Args[0], append(helperArgs("serve"), dir+"/ssh")...)
	cmd.Env = append(os.Environ(), "CLIPWIRE_TEST_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor := func(what string, done func() bool) {
		for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatal("timed out: " + what)
			}
		}
	}
	var control string
	waitFor("tunnel start", func() bool {
		data, _ := os.ReadFile(dir + "/control")
		control = strings.TrimSpace(string(data))
		return control != ""
	})
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	waitFor("removal of "+filepath.Dir(control), func() bool {
		_, err := os.Stat(filepath.Dir(control))
		return os.IsNotExist(err)
	})
}

func startFakeTunnel(t *testing.T) (*tunnelProcess, string) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, dir+"/ssh", fakeSSH, 0o700)
	p, err := startTunnel(dir+"/ssh", "alias", "/local.sock", "/remote.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.lease.Close() })
	return p, dir
}

func TestTunnelReadyOnceForwarded(t *testing.T) {
	t.Parallel()
	p, dir := startFakeTunnel(t)
	time.Sleep(200 * time.Millisecond)
	if p.ready.Load() {
		t.Fatal("ready before ssh connected")
	}
	waitReady(t, p, dir)
	if exit := p.stop(); exit.code != 128+int(syscall.SIGTERM) {
		t.Fatalf("stop: exit %d: %s", exit.code, p.tail)
	}
}

func TestTunnelLongTempDir(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("x", 80))
	if err := os.Mkdir(long, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", long)
	p, dir := startFakeTunnel(t)
	waitReady(t, p, dir)
	p.stop()
}

// waitReady lets the fake ssh connect and waits for the confirmed forward.
func waitReady(t *testing.T, p *tunnelProcess, dir string) {
	t.Helper()
	writeFile(t, dir+"/online", "", 0o600)
	for deadline := time.Now().Add(5 * time.Second); !p.ready.Load(); time.Sleep(10 * time.Millisecond) {
		select {
		case exit := <-p.done:
			t.Fatalf("ssh exited %d: %s", exit.code, p.tail)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("never ready: %s", p.tail)
		}
	}
}

func TestTunnelForwardRefused(t *testing.T) {
	t.Parallel()
	p, dir := startFakeTunnel(t)
	writeFile(t, dir+"/refuse", "", 0o600)
	writeFile(t, dir+"/online", "", 0o600)
	select {
	case exit := <-p.done:
		if exit.code != 255 || p.ready.Load() || !strings.Contains(p.tail.String(), "forwarding failed") {
			t.Fatalf("exit %d ready=%t: %s", exit.code, p.ready.Load(), p.tail)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("kept running without its forward")
	}
}
