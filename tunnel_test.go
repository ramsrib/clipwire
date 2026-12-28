package main

import (
	"strings"
	"testing"
	"time"
)

type fakeClock struct{ now time.Time }

func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }
func testLifecycle() (*tunnelState, *fakeClock) {
	c := &fakeClock{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := newTunnelState(tunnelHost{Alias: "alias", User: "sri", Hostname: "host", Port: "22"}, c.now)
	return &s, c
}

func TestTunnelOwnershipGrace(t *testing.T) {
	s, c := testLifecycle()
	if got := s.step(c.now, []int{123}, false); got != "start" || s.State != "connecting" {
		t.Fatalf("start: %+v %s", s, got)
	}
	c.advance(9 * time.Second)
	if s.step(c.now, []int{123}, false); s.State != "connecting" {
		t.Fatalf("up before ssh confirmed the forward: %+v", s)
	}
	if got := s.step(c.now, []int{123}, true); got != "" || s.State != "up" {
		t.Fatalf("up: %+v %s", s, got)
	}
	s.step(c.now, nil, false)
	if s.State != "grace" {
		t.Fatal(s.State)
	}
	c.advance(19 * time.Second)
	if got := s.step(c.now, []int{456}, true); got != "" || !s.running || s.State != "up" {
		t.Fatalf("reowned should cancel grace: %+v %s", s, got)
	}
	s.step(c.now, nil, false)
	c.advance(19 * time.Second)
	if got := s.step(c.now, nil, false); got != "" {
		t.Fatal("stopped before 20s")
	}
	c.advance(time.Second)
	if got := s.step(c.now, nil, false); got != "stop" || s.running || s.State != "idle" {
		t.Fatalf("stop: %+v %s", s, got)
	}
	c.advance(time.Minute)
	if got := s.step(c.now, nil, false); got != "" {
		t.Fatal("reconnected unowned")
	}
}

func TestTunnelBackoff(t *testing.T) {
	s, c := testLifecycle()
	s.step(c.now, []int{123}, false)
	for _, delay := range []time.Duration{2, 5, 10, 30, 60, 60} {
		s.exited(c.now, 255, "bind failed")
		if s.State != "backoff" || s.NextRetry.Sub(c.now) != delay*time.Second {
			t.Fatalf("wanted %ds: %+v", delay, s)
		}
		c.advance(delay*time.Second - time.Nanosecond)
		if s.step(c.now, []int{123}, false) != "" {
			t.Fatal("early retry")
		}
		c.advance(time.Nanosecond)
		if s.step(c.now, []int{123}, false) != "start" {
			t.Fatal("missing retry")
		}
	}
	c.advance(61 * time.Second)
	s.exited(c.now, 1, "")
	if s.NextRetry.Sub(c.now) != 2*time.Second {
		t.Fatal("backoff did not reset after 60s")
	}
	c.advance(2 * time.Second)
	if s.step(c.now, nil, false) != "" || s.NextRetry != nil {
		t.Fatal("retried after owner disappeared")
	}
	if s.step(c.now, []int{456}, false) != "start" {
		t.Fatal("new owner should connect")
	}
	s.step(c.now, nil, false)
	s.exited(c.now, 255, "gone")
	if s.State != "idle" || s.NextRetry != nil {
		t.Fatal("exit during grace scheduled retry")
	}
}

func TestStderrTail(t *testing.T) {
	tail := &stderrTail{}
	_, _ = tail.Write([]byte(strings.Repeat("x", 3000)))
	_, _ = tail.Write([]byte("last error"))
	if got := tail.String(); len(got) != 2048 || !strings.HasSuffix(got, "last error") {
		t.Fatal("incorrect stderr tail")
	}
}

func TestReadAliases(t *testing.T) {
	got := readAliases("# comment\n\n first # inline\n second\n")
	if strings.Join(got, ",") != "first,second" {
		t.Fatalf("aliases: %v", got)
	}
}
