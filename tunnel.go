package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const tunnelPoll = 2 * time.Second
const tunnelGrace = 20 * time.Second
const sshBinary = "/usr/bin/ssh"

var retryDelays = [...]time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second, 60 * time.Second}

type tunnelStatus struct {
	Alias        string     `json:"alias"`
	Key          string     `json:"key"`
	Owned        bool       `json:"owned"`
	OwnerPIDs    []int      `json:"owner_pids"`
	State        string     `json:"state"`
	Since        time.Time  `json:"since"`
	Connects     int        `json:"connects"`
	LastExitCode *int       `json:"last_exit_code"`
	LastStderr   string     `json:"last_stderr"`
	NextRetry    *time.Time `json:"next_retry"`
}

// All time enters the lifecycle explicitly, so grace, uptime, and retries can
// be exercised with a fake clock without starting processes or sleeping.
type tunnelState struct {
	tunnelStatus
	running   bool
	started   time.Time
	unownedAt time.Time
	failures  int
}

func newTunnelState(h tunnelHost, now time.Time) tunnelState {
	return tunnelState{tunnelStatus: tunnelStatus{Alias: h.Alias, Key: h.key(), State: "idle", Since: now, OwnerPIDs: []int{}}}
}

func (s *tunnelState) setState(state string, now time.Time) {
	if s.State != state {
		s.State, s.Since = state, now
	}
}

// step returns "start", "stop", or "". The caller supplies a fresh ownership
// snapshot before every connection attempt, even when a retry becomes due.
// ready means ssh has confirmed the remote forward of the running process.
func (s *tunnelState) step(now time.Time, pids []int, ready bool) string {
	wasOwned := s.Owned
	s.Owned = len(pids) > 0
	s.OwnerPIDs = append([]int{}, pids...)
	if !s.Owned {
		if wasOwned {
			s.unownedAt = now
		}
		s.NextRetry = nil
		if s.running {
			if now.Sub(s.unownedAt) >= tunnelGrace {
				s.running = false
				s.setState("idle", now)
				return "stop"
			}
			s.setState("grace", now)
		} else {
			s.setState("idle", now)
		}
		return ""
	}
	s.unownedAt = time.Time{}
	if s.running {
		if ready {
			s.setState("up", now)
		} else {
			s.setState("connecting", now)
		}
		return ""
	}
	if s.NextRetry != nil && now.Before(*s.NextRetry) {
		s.setState("backoff", now)
		return ""
	}
	s.NextRetry = nil
	s.running, s.started = true, now
	s.Connects++
	s.setState("connecting", now)
	return "start"
}

func (s *tunnelState) exited(now time.Time, code int, stderr string) {
	s.running = false
	s.LastExitCode = &code
	s.LastStderr = stderr
	if !s.Owned {
		s.NextRetry = nil
		s.setState("idle", now)
		return
	}
	if now.Sub(s.started) > time.Minute {
		s.failures = 0
	}
	delay := retryDelays[min(s.failures, len(retryDelays)-1)]
	s.failures++
	next := now.Add(delay)
	s.NextRetry = &next
	s.setState("backoff", now)
}

type stderrTail struct {
	mu   sync.Mutex
	data []byte
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	if len(t.data) > 2048 {
		t.data = append([]byte(nil), t.data[len(t.data)-2048:]...)
	}
	return len(p), nil
}
func (t *stderrTail) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.data) }

type tunnelExit struct {
	at   time.Time
	code int
}
type tunnelProcess struct {
	cmd   *exec.Cmd
	lease *os.File
	tail  *stderrTail
	done  chan tunnelExit
	ready atomic.Bool // the remote forward is confirmed
}

// The alias's own forwards and RemoteCommand belong to the interactive session:
// a second ssh repeating them fails to bind its ports, or refuses to start. ssh
// can only clear all forwards at once, -R included, so the connection starts
// with none and requestForward adds clipwire's through a private control socket.
func startTunnel(ssh, alias, local, remote string) (*tunnelProcess, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Mode 0700. Not under TMPDIR: a long one exceeds the socket path limit.
	controlDir, err := os.MkdirTemp("/tmp", "clipwire-")
	if err != nil {
		return nil, err
	}
	control := filepath.Join(controlDir, "ctl")
	args := []string{"_tunnel-exec", "--", ssh}
	for _, option := range []string{"ControlMaster=yes", "ControlPath=" + control, "ControlPersist=no", "ClearAllForwardings=yes", "RemoteCommand=none", "PermitLocalCommand=no", "ForwardAgent=no", "ForwardX11=no", "ServerAliveInterval=10", "ServerAliveCountMax=3", "ConnectTimeout=10", "BatchMode=yes", "RequestTTY=no"} {
		args = append(args, "-o", option)
	}
	args = append(args, alias, "cat >/dev/null")
	reader, lease, err := os.Pipe()
	if err != nil {
		os.RemoveAll(controlDir)
		return nil, err
	}
	cmd := exec.Command(self, args...)
	tail := &stderrTail{}
	cmd.Stdin, cmd.Stderr, cmd.Stdout = reader, tail, io.Discard
	if err := cmd.Start(); err != nil {
		reader.Close()
		lease.Close()
		os.RemoveAll(controlDir)
		return nil, err
	}
	reader.Close()
	p := &tunnelProcess{cmd: cmd, lease: lease, tail: tail, done: make(chan tunnelExit, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	forward := make(chan int, 1)
	go func() {
		code := requestForward(ctx, ssh, control, alias, local, remote, tail)
		if code == 0 {
			p.ready.Store(true)
		} else if ctx.Err() == nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		} else {
			code = 0 // Interrupted by the connection ending: report that exit.
		}
		forward <- code
	}()
	go func() {
		code := commandExitCode(cmd.Wait())
		cancel()
		if failed := <-forward; failed != 0 {
			code = failed
		}
		_ = os.RemoveAll(controlDir)
		p.done <- tunnelExit{time.Now(), code}
	}()
	return p, nil
}

// ssh creates the control socket once authenticated. Its exit code for the
// forward request says whether the target really bound the socket.
func requestForward(ctx context.Context, ssh, control, alias, local, remote string, stderr io.Writer) int {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(control); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return 1
		case <-ticker.C:
		}
	}
	// -F /dev/null: the alias's own forwards must not be requested here either.
	cmd := exec.CommandContext(ctx, ssh, "-F", "/dev/null", "-o", "ControlPath="+control, "-O", "forward", "-R", remote+":"+local, alias)
	cmd.Stderr = stderr
	return commandExitCode(cmd.Run())
}

func (p *tunnelProcess) stop() tunnelExit {
	_ = p.lease.Close()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	// The watchdog owns the three-second kill deadline. Wait for it to reap ssh.
	return <-p.done
}

type managedTunnel struct {
	host    tunnelHost
	life    tunnelState
	process *tunnelProcess
}
type resolvedTunnels struct {
	generation int
	hosts      []tunnelHost
}
type tunnelManager struct {
	path, local, remote string
	mu                  sync.RWMutex
	statuses            []tunnelStatus
}

func defaultTunnelsPath() string {
	if s := os.Getenv("CLIPWIRE_TUNNELS"); s != "" {
		return s
	}
	home, _ := os.UserHomeDir()
	return home + "/.config/clipwire/tunnels"
}

func tunnelLog(alias, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s tunnel %s: %s\n", time.Now().Format(time.RFC3339), alias, fmt.Sprintf(format, args...))
}

func readAliases(data string) []string {
	var aliases []string
	for _, line := range strings.Split(data, "\n") {
		alias := strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if alias == "" {
			continue
		}
		// ssh aliases cannot contain whitespace or start with an option.
		if strings.HasPrefix(alias, "-") || len(strings.Fields(alias)) != 1 {
			tunnelLog("config", "invalid alias line ignored")
			continue
		}
		aliases = append(aliases, alias)
	}
	return aliases
}

func resolveHost(ctx context.Context, alias string) (tunnelHost, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshBinary, "-G", alias)
	out, err := cmd.Output()
	if err != nil {
		return tunnelHost{}, fmt.Errorf("ssh -G failed: %w", err)
	}
	h := tunnelHost{Alias: alias}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch k {
		case "user":
			h.User = v
		case "hostname":
			h.Hostname = v
		case "port":
			h.Port = v
		case "remoteforward":
			if h.RemoteForwards != "" {
				h.RemoteForwards += "\n"
			}
			h.RemoteForwards += v
		}
	}
	if h.User == "" || h.Hostname == "" || h.Port == "" {
		return h, fmt.Errorf("ssh -G omitted user, hostname, or port")
	}
	return h, nil
}

func (m *tunnelManager) snapshot() []tunnelStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := append([]tunnelStatus{}, m.statuses...)
	for i := range result {
		result[i].OwnerPIDs = append([]int{}, result[i].OwnerPIDs...)
	}
	return result
}

func (m *tunnelManager) publish(tunnels map[string]*managedTunnel) {
	statuses := make([]tunnelStatus, 0, len(tunnels))
	for _, t := range tunnels {
		if t.process != nil {
			t.life.LastStderr = t.process.tail.String()
		}
		statuses = append(statuses, t.life.tunnelStatus)
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Key < statuses[j].Key })
	m.mu.Lock()
	m.statuses = statuses
	m.mu.Unlock()
}

func (m *tunnelManager) run(ctx context.Context) {
	tunnels := make(map[string]*managedTunnel)
	closeTunnel := func(t *managedTunnel) {
		if t.process != nil {
			exit := t.process.stop()
			t.life.LastStderr = t.process.tail.String()
			t.life.LastExitCode = &exit.code
			t.process = nil
			tunnelLog(t.host.Alias, "closed")
		}
	}
	defer func() {
		for _, t := range tunnels {
			closeTunnel(t)
		}
		m.publish(tunnels)
	}()
	updates := make(chan resolvedTunnels, 1)
	var generation int
	var loaded bool
	var modified time.Time
	var size int64
	var lastResolve time.Time
	var resolveCancel context.CancelFunc
	defer func() {
		if resolveCancel != nil {
			resolveCancel()
		}
	}()
	var aliases []string
	var configError, procError string

	// Resolution is asynchronous: slow ssh configuration or DNS cannot delay
	// ownership polling or the HTTP handlers. Old generations cannot replace new.
	refresh := func(now time.Time) {
		info, err := os.Stat(m.path)
		missing := os.IsNotExist(err)
		if err != nil && !missing {
			if err.Error() != configError {
				tunnelLog("config", "read tunnels: %v", err)
				configError = err.Error()
			}
			return
		}
		changed := !loaded || (missing && !modified.IsZero()) || (!missing && (info.ModTime() != modified || info.Size() != size))
		if changed {
			var data []byte
			if !missing {
				data, err = os.ReadFile(m.path)
			}
			if err != nil && !missing {
				if err.Error() != configError {
					tunnelLog("config", "read tunnels: %v", err)
					configError = err.Error()
				}
				return
			}
			configError = ""
			aliases = readAliases(string(data))
			loaded = true
			modified, size = time.Time{}, 0
			if !missing {
				modified, size = info.ModTime(), info.Size()
			}
			allowed := make(map[string]bool)
			for _, a := range aliases {
				allowed[a] = true
			}
			for key, t := range tunnels {
				if !allowed[t.host.Alias] {
					closeTunnel(t)
					delete(tunnels, key)
				}
			}
		}
		if !changed && now.Sub(lastResolve) < 5*time.Minute {
			return
		}
		if resolveCancel != nil {
			resolveCancel()
		}
		generation++
		gen := generation
		lastResolve = now
		resolveCtx, cancel := context.WithCancel(ctx)
		resolveCancel = cancel
		names := append([]string(nil), aliases...)
		go func() {
			hosts := []tunnelHost{}
			seen := make(map[string]string)
			for _, alias := range names {
				h, err := resolveHost(resolveCtx, alias)
				if resolveCtx.Err() != nil {
					return
				}
				if err != nil {
					tunnelLog(alias, "resolve failed: %v", err)
					continue
				}
				if first, ok := seen[h.key()]; ok {
					tunnelLog(alias, "duplicate of %s (%s); using first alias", first, h.key())
					continue
				}
				seen[h.key()] = alias
				if h.RemoteForwardConflict(m.remote) {
					tunnelLog(alias, "ssh config has a RemoteForward for %s; your own ssh sessions will take over the tunnel's socket. Remove it from ~/.ssh/config", m.remote)
				}
				hosts = append(hosts, h)
			}
			select {
			case updates <- resolvedTunnels{gen, hosts}:
			case <-resolveCtx.Done():
			}
		}()
	}

	poll := func() {
		now := time.Now()
		refresh(now)
		excluded := make(map[int]bool)
		for _, t := range tunnels {
			if t.process != nil {
				excluded[t.process.cmd.Process.Pid] = true
			}
		}
		procs, err := interactiveProcesses(excluded)
		if err != nil {
			if err.Error() != procError {
				tunnelLog("processes", "enumeration failed: %v", err)
				procError = err.Error()
			}
			// Fail closed on inspection failure; the normal grace still applies.
		} else {
			procError = ""
		}
		for _, t := range tunnels {
			var pids []int
			kinds := make(map[int]string)
			for _, p := range procs {
				if (p.Kind == "ssh" && matchSSH(p.Argv, t.host)) || (p.Kind == "mosh-client" && matchMosh(p.Argv, t.host)) {
					pids = append(pids, p.PID)
					kinds[p.PID] = p.Kind
				}
			}
			sort.Ints(pids)
			before := t.life.State
			previousOwners := t.life.OwnerPIDs
			wasOwned := t.life.Owned
			// Update ownership before handling an exit: unowned tunnels never retry.
			action := t.life.step(now, pids, t.process != nil && t.process.ready.Load())
			for _, pid := range pids {
				found := false
				for _, old := range previousOwners {
					if old == pid {
						found = true
						break
					}
				}
				if !found {
					tunnelLog(t.host.Alias, "owned by pid %d (%s)", pid, kinds[pid])
				}
			}
			if wasOwned && !t.life.Owned {
				tunnelLog(t.host.Alias, "unowned; closing in 20s")
			}
			if action == "stop" {
				closeTunnel(t)
			}
			if t.process != nil {
				select {
				case exit := <-t.process.done:
					_ = t.process.lease.Close()
					t.life.exited(exit.at, exit.code, t.process.tail.String())
					t.process = nil
					last := strings.TrimSpace(t.life.LastStderr)
					if i := strings.LastIndexByte(last, '\n'); i >= 0 {
						last = last[i+1:]
					}
					// %q prevents remote stderr from injecting extra log lines.
					if t.life.NextRetry != nil {
						tunnelLog(t.host.Alias, "ssh exited %d: %q; retry in %s", exit.code, last, t.life.NextRetry.Sub(exit.at))
					} else {
						tunnelLog(t.host.Alias, "ssh exited %d: %q", exit.code, last)
					}
				default:
				}
			}
			if action == "start" {
				tunnelLog(t.host.Alias, "connecting")
				p, err := startTunnel(sshBinary, t.host.Alias, m.local, m.remote)
				if err != nil {
					t.life.exited(now, 1, err.Error())
					tunnelLog(t.host.Alias, "start failed: %v; retry in %s", err, t.life.NextRetry.Sub(now))
				} else {
					t.process = p
				}
			}
			if before != "up" && t.life.State == "up" {
				tunnelLog(t.host.Alias, "up")
			}
		}
		m.publish(tunnels)
	}
	ticker := time.NewTicker(tunnelPoll)
	defer ticker.Stop()
	poll()
	for {
		select {
		case <-ctx.Done():
			return
		case result := <-updates:
			if result.generation != generation {
				continue
			}
			keep := make(map[string]bool)
			for _, h := range result.hosts {
				key := h.key()
				keep[key] = true
				if t, ok := tunnels[key]; ok {
					if t.host.Alias != h.Alias {
						closeTunnel(t)
						t.life.running = false
						t.life.NextRetry = nil
						t.life.setState("idle", time.Now())
					}
					t.host = h
					t.life.Alias = h.Alias
				} else {
					tunnels[key] = &managedTunnel{host: h, life: newTunnelState(h, time.Now())}
				}
			}
			for key, t := range tunnels {
				if !keep[key] {
					closeTunnel(t)
					delete(tunnels, key)
				}
			}
			poll()
		case <-ticker.C:
			poll()
		}
	}
}
