package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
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
