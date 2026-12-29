package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

type doctorCheck struct {
	Role   string `json:"role"`
	Check  string `json:"check"`
	Result string `json:"result"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
	Data   any    `json:"data,omitempty"`
}
type doctorReport struct {
	App     string        `json:"app"`
	Version string        `json:"version"`
	Roles   []string      `json:"roles"`
	Checks  []doctorCheck `json:"checks"`
}

func (r *doctorReport) add(role, name, result, detail, fix string, data any) {
	r.Checks = append(r.Checks, doctorCheck{role, name, result, detail, fix, data})
}

func daemonJSON(socket, path string, out any) error {
	resp, err := socketGET(socket, path, defaultTimeouts, io.Discard)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// v0.1 answers ALL paths with clipboard bytes. Do not decode or trust that.
	if resp.Header.Get("Content-Type") != "application/json" {
		return fmt.Errorf("pre-0.2 daemon or invalid endpoint (Content-Type %q)", resp.Header.Get("Content-Type"))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", path, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if len(body) > 1024*1024 {
		return fmt.Errorf("%s response too large", path)
	}
	var envelope struct {
		App     string `json:"app"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if envelope.App != "clipwire" || envelope.Version == "" {
		return fmt.Errorf("invalid clipwire schema")
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	required := []string{"tunnels"}
	if path == "/health" {
		required = []string{"pid", "socket", "uptime_s"}
	}
	for _, k := range required {
		if v, ok := fields[k]; !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("invalid %s schema: missing %s", path, k)
		}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("invalid %s schema: %w", path, err)
	}
	if h, ok := out.(*healthResponse); ok && (h.PID <= 0 || h.Socket == "" || h.UptimeS < 0) {
		return fmt.Errorf("invalid /health schema")
	}
	return nil
}

func (r *doctorReport) laptop(socket, tunnelsPath, remoteSocket string, image bool) {
	const fix = "brew services restart clipwire"
	_, statErr := os.Stat(socket)
	stopped := os.IsNotExist(statErr)
	var health healthResponse
	if stopped {
		r.add("laptop", "daemon /health", "FAIL", "daemon is not running: "+socket+" does not exist", fix, nil)
	} else if err := daemonJSON(socket, "/health", &health); err != nil {
		r.add("laptop", "daemon /health", "FAIL", err.Error(), fix, nil)
	} else {
		r.add("laptop", "daemon /health", "ok", fmt.Sprintf("clipwire %s, pid %d, uptime %.0fs", health.Version, health.PID, health.UptimeS), "", health)
	}
	data, err := os.ReadFile(tunnelsPath)
	var aliases []string
	if err != nil {
		r.add("laptop", "tunnels file", "warn", fmt.Sprintf("%s: %v", tunnelsPath, err), "create "+tunnelsPath+" with one ssh alias per line to enable tunnels", nil)
	} else {
		aliases = readAliases(string(data))
		if len(aliases) == 0 {
			r.add("laptop", "tunnels file", "warn", tunnelsPath+": no aliases", "add one ssh alias per line", aliases)
		} else {
			r.add("laptop", "tunnels file", "ok", tunnelsPath+": "+strings.Join(aliases, ", "), "", aliases)
			for _, alias := range aliases {
				h, err := resolveHost(context.Background(), alias)
				if err != nil {
					r.add("laptop", "ssh config "+alias, "FAIL", err.Error(), "check that 'ssh -G "+alias+"' works", nil)
				} else if h.RemoteForwardConflict(remoteSocket) {
					r.add("laptop", "ssh config "+alias, "FAIL", "~/.ssh/config still has a RemoteForward for "+remoteSocket+"; your own ssh sessions take over the tunnel's socket and leave it dead when they exit", "remove that RemoteForward line, then 'ssh -O exit "+alias+"' to drop old forwarding masters", nil)
				}
			}
		}
	}
	if stopped {
		return
	}
	if image {
		r.image("laptop", socket, fix)
	}
	var status statusResponse
	if err := daemonJSON(socket, "/status", &status); err != nil {
		r.add("laptop", "daemon /status", "warn", "status unavailable (old daemon or not running): "+err.Error(), fix, nil)
		return
	}
	r.add("laptop", "daemon /status", "ok", fmt.Sprintf("%d tunnel(s)", len(status.Tunnels)), "", nil)
	seen := make(map[string]bool)
	for _, t := range status.Tunnels {
		seen[t.Alias] = true
		result, repair := "ok", ""
		if !t.Owned {
			result, repair = "warn", "connect from this laptop with an interactive ssh or mosh client using the exact alias "+t.Alias
		} else if t.State != "up" {
			result, repair = "warn", "inspect the last SSH error; check agent authentication and server-side StreamLocalBindUnlink yes"
		}
		detail := fmt.Sprintf("%s: owned=%t pids=%v state=%s since=%s connects=%d", t.Key, t.Owned, t.OwnerPIDs, t.State, t.Since.Format(time.RFC3339), t.Connects)
		if t.LastExitCode != nil {
			detail += fmt.Sprintf(" last_exit=%d", *t.LastExitCode)
		}
		if t.LastStderr != "" {
			detail += fmt.Sprintf(" stderr=%q", t.LastStderr)
		}
		if t.NextRetry != nil {
			detail += " next_retry=" + t.NextRetry.Format(time.RFC3339)
		}
		r.add("laptop", "tunnel "+t.Alias, result, detail, repair, t)
	}
	for _, alias := range aliases {
		if !seen[alias] {
			r.add("laptop", "tunnel "+alias, "warn", "no status yet (resolving, failed resolution, or duplicate destination)", "check serve logs and /usr/bin/ssh -G "+alias, nil)
		}
	}
}

func (r *doctorReport) target(socket string, image bool) {
	const fix = "connect from the laptop using a configured ssh/mosh alias; run clipwire doctor on the laptop"
	info, err := os.Stat(socket)
	if err != nil {
		r.add("target", "socket", "FAIL", fmt.Sprintf("%s: %v", socket, err), fix, nil)
		return
	}
	r.add("target", "socket exists", "ok", socket, "", nil)
	if info.Mode()&os.ModeSocket == 0 {
		r.add("target", "socket type", "FAIL", socket+" is not a socket", "remove or relocate the non-socket path, then reconnect from the laptop", nil)
		return
	}
	r.add("target", "socket type", "ok", "unix socket", "", nil)
	r.add("target", "socket metadata", "ok", fmt.Sprintf("owner uid=%d mode=%s (%#o)", socketUID(info), info.Mode(), info.Mode().Perm()), "", map[string]any{"uid": socketUID(info), "mode": fmt.Sprintf("%#o", info.Mode().Perm())})
	holders, err := socketHolders(socket)
	if errors.Is(err, errNoHolder) {
		r.add("target", "socket holder", "warn", err.Error(), "no tunnel is up; connect to this host from the laptop (ssh or mosh), then check 'clipwire doctor' there", nil)
	} else if err != nil {
		r.add("target", "socket holder", "warn", err.Error(), "use lsof on the target to inspect the socket holder (best effort)", nil)
	} else {
		r.add("target", "socket holder", "ok", strings.Join(holders, ", "), "", holders)
	}
	// A separate dial makes the connect stage explicit, including stale sockets.
	start := time.Now()
	conn, err := dialDoctorSocket(socket)
	if err != nil {
		r.add("target", "connect", "FAIL", err.Error(), fix, nil)
		return
	}
	_ = conn.Close()
	r.add("target", "connect", "ok", fmt.Sprintf("connected in %s", time.Since(start).Round(time.Millisecond)), "", nil)
	var health healthResponse
	if err := daemonJSON(socket, "/health", &health); err != nil {
		r.add("target", "daemon /health", "FAIL", err.Error(), "on the laptop: brew services restart clipwire; inspect tunnel status", nil)
	} else {
		r.add("target", "daemon /health", "ok", "clipwire "+health.Version, "", health)
	}
	if image {
		r.image("target", socket, fix)
	}
}

// image reads the clipboard, so it runs only when --image asks for it.
func (r *doctorReport) image(role, socket, fix string) {
	resp, err := socketGET(socket, "/", defaultTimeouts, io.Discard)
	if err != nil {
		r.add(role, "image", "FAIL", err.Error(), fix, nil)
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		r.add(role, "image", "warn", "204 no image on the laptop clipboard", "copy an image on the laptop and try again", nil)
	case http.StatusOK:
		prefix := make([]byte, len(pngMagic))
		n, err := io.ReadFull(resp.Body, prefix)
		var rest int64
		if err == nil {
			rest, err = io.Copy(io.Discard, resp.Body)
		}
		if err != nil {
			r.add(role, "image", "FAIL", "reading image: "+err.Error(), fix, nil)
		} else if resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(prefix, pngMagic) {
			r.add(role, "image", "FAIL", "200 response was not a PNG", "restart clipwire on the laptop", nil)
		} else {
			r.add(role, "image", "ok", fmt.Sprintf("200 PNG, %d bytes", int64(n)+rest), "", map[string]any{"bytes": int64(n) + rest})
		}
	default:
		r.add(role, "image", "FAIL", resp.Status, "inspect clipwire serve logs on the laptop", nil)
	}
}

func runDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	image := fs.Bool("image", false, "also fetch the clipboard image")
	asJSON := fs.Bool("json", false, "print JSON")
	socket := fs.String("socket", defaultServeSocket(), "laptop serve socket")
	remote := fs.String("remote-socket", "/tmp/clipwire.sock", "target tunnel socket")
	tunnels := fs.String("tunnels", defaultTunnelsPath(), "laptop tunnels config file")
	role := "" // Detect, unless the flag is given; then even an empty value is an error.
	fs.Func("role", "check only this role: `laptop or target` (default: detect)", func(value string) error {
		if value != "laptop" && value != "target" {
			return errors.New("must be laptop or target")
		}
		role = value
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "clipwire doctor: unexpected arguments")
		return 2
	}
	report := doctorReport{App: "clipwire", Version: version, Roles: []string{}, Checks: []doctorCheck{}}
	exists := func(path string) bool { _, err := os.Stat(path); return !os.IsNotExist(err) }
	// A socket named on the command line is checked even if it doesn't exist.
	given := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	// A stopped daemon removes its socket; a tunnels file still marks the laptop.
	laptop := given["socket"] || (laptopSupported && (exists(*socket) || exists(*tunnels)))
	target := exists(*remote) || (given["remote-socket"] && !(laptop && laptopSupported))
	if role != "" {
		laptop, target = role == "laptop", role == "target"
	}
	if laptop && laptopSupported {
		report.Roles = append(report.Roles, "laptop")
		report.laptop(*socket, *tunnels, *remote, *image)
	} else if laptop {
		report.add("laptop", "daemon /health", "FAIL", "the laptop daemon, which --socket names, runs only on macOS", "on a target use --remote-socket or --role target", nil)
	}
	if target {
		report.Roles = append(report.Roles, "target")
		report.target(*remote, *image)
	} else if given["remote-socket"] && role == "" {
		// On the laptop the flag names the path its tunnels use on the targets.
		report.add("target", "socket", "warn", *remote+" does not exist on this machine", "expected on the laptop; if this machine is also a target, check that with --role target", nil)
	}
	if len(report.Checks) == 0 {
		report.add("none", "role detection", "warn", "neither a laptop serve socket nor a target tunnel socket was found", "on the laptop run brew services restart clipwire and configure tunnels; on a target connect from the laptop (or set --remote-socket)", nil)
	}
	code := 0
	for _, check := range report.Checks {
		if check.Result == "FAIL" {
			code = 1
		}
	}
	if *asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(report)
	} else {
		for _, check := range report.Checks {
			fmt.Printf("%-4s  %s %s: %s\n", check.Result, check.Role, check.Check, check.Detail)
			if check.Result != "ok" {
				fmt.Printf("      -> fix: %s\n", check.Fix)
			}
		}
	}
	return code
}

func dialDoctorSocket(socket string) (net.Conn, error) {
	d := net.Dialer{Timeout: defaultTimeouts.dial}
	conn, err := d.Dial("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", socket, err)
	}
	return conn, nil
}

// lsof may not be installed or may hide another user's processes. Use field
// output to avoid guessing column widths; never include command arguments.
func socketHolders(socket string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-n", "-P", "-Fpc", "--", socket).Output()
	if err != nil {
		// lsof exits 1 with no output when no process has the file open.
		if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 1 && len(out) == 0 {
			return nil, errNoHolder
		}
		return nil, fmt.Errorf("socket holder unavailable: %w", err)
	}
	var result []string
	pid := ""
	for _, line := range strings.Split(string(out), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			pid = line[1:]
		case 'c':
			if pid != "" {
				result = append(result, "pid "+pid+" ("+line[1:]+")")
			}
		}
	}
	if len(result) == 0 {
		return nil, errNoHolder
	}
	return result, nil
}

var errNoHolder = errors.New("no process holds this socket: stale file left by a closed connection")
