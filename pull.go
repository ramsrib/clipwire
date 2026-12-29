package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"syscall"
	"time"
)

func defaultPullSocket() string {
	if s := os.Getenv("CLIPWIRE_SOCKET"); s != "" {
		return s
	}
	return "/tmp/clipwire.sock"
}

var pngMagic = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}

type requestTimeouts struct{ dial, headers, body time.Duration }

var defaultTimeouts = requestTimeouts{3 * time.Second, 8 * time.Second, 60 * time.Second}

type pullError struct {
	code    int
	message string
}

func (e *pullError) Error() string                { return "clipwire: " + e.message }
func reachError(format string, args ...any) error { return &pullError{4, fmt.Sprintf(format, args...)} }
func otherError(format string, args ...any) error { return &pullError{5, fmt.Sprintf(format, args...)} }

func checkSocket(socket string, verbose io.Writer) error {
	info, err := os.Stat(socket)
	if os.IsNotExist(err) {
		return reachError("no tunnel: %s does not exist. Connect to this host from the laptop (ssh or mosh) with tunnels enabled; see 'clipwire doctor'.", socket)
	}
	if err != nil {
		return reachError("cannot inspect %s: %v", socket, err)
	}
	fmt.Fprintf(verbose, "clipwire: socket %s owner uid=%d mode=%s (%#o)\n", socket, socketUID(info), info.Mode(), info.Mode().Perm())
	if info.Mode()&os.ModeSocket == 0 {
		return reachError("%s is not a socket; see 'clipwire doctor'.", socket)
	}
	return nil
}

func socketUID(info os.FileInfo) uint32 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return stat.Uid
	}
	return 0
}

type deadlineBody struct {
	io.ReadCloser
	timer     *time.Timer
	cancel    context.CancelFunc
	transport *http.Transport
}

func (b *deadlineBody) Close() error {
	b.timer.Stop()
	b.cancel()
	err := b.ReadCloser.Close()
	b.transport.CloseIdleConnections()
	return err
}

// Each request has independent dial, header, and body deadlines. In particular,
// a successful dial is distinguished from a forwarded socket that never answers.
func socketGET(socket, path string, limits requestTimeouts, verbose io.Writer) (*http.Response, error) {
	started := time.Now()
	var connected atomic.Bool
	tr := &http.Transport{
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: limits.headers,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			t := time.Now()
			d := net.Dialer{Timeout: limits.dial}
			conn, err := d.DialContext(ctx, "unix", socket)
			if err == nil {
				connected.Store(true)
			}
			fmt.Fprintf(verbose, "clipwire: dial %s\n", time.Since(t).Round(time.Microsecond))
			return conn, err
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix"+path, nil)
	if err != nil {
		cancel()
		return nil, otherError("request: %v", err)
	}
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		tr.CloseIdleConnections()
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil, reachError("tunnel socket is dead: %s exists but nothing is listening (stale from a closed connection). Reconnect from the laptop; see 'clipwire doctor'.", socket)
		}
		if os.IsNotExist(err) {
			return nil, reachError("no tunnel: %s does not exist. Connect to this host from the laptop (ssh or mosh) with tunnels enabled; see 'clipwire doctor'.", socket)
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			if connected.Load() {
				return nil, reachError("connected to %s but the laptop daemon did not answer within %s (tunnel stalled or daemon busy)", socket, limits.headers)
			}
			return nil, reachError("could not connect to %s within %s", socket, limits.dial)
		}
		return nil, reachError("cannot reach daemon at %s: %v", socket, err)
	}
	fmt.Fprintf(verbose, "clipwire: response headers %s\n", time.Since(started).Round(time.Microsecond))
	resp.Body = &deadlineBody{resp.Body, time.AfterFunc(limits.body, cancel), cancel, tr}
	return resp, nil
}

func pullImage(socket, dir string, limits requestTimeouts, verbose io.Writer) (string, error) {
	started := time.Now()
	defer func() { fmt.Fprintf(verbose, "clipwire: total %s\n", time.Since(started).Round(time.Microsecond)) }()
	if err := checkSocket(socket, verbose); err != nil {
		return "", err
	}
	resp, err := socketGET(socket, "/", limits, verbose)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return "", &pullError{3, "no image on the laptop clipboard"}
	case http.StatusOK:
	default:
		return "", otherError("daemon returned %s", resp.Status)
	}
	if resp.Header.Get("Content-Type") != "image/png" {
		return "", otherError("response was not a PNG (Content-Type %q)", resp.Header.Get("Content-Type"))
	}
	bodyStarted := time.Now()
	body, err := io.ReadAll(resp.Body)
	fmt.Fprintf(verbose, "clipwire: response body %s (%d bytes)\n", time.Since(bodyStarted).Round(time.Microsecond), len(body))
	if err != nil {
		return "", otherError("reading response (body deadline %s): %v", limits.body, err)
	}
	if !bytes.HasPrefix(body, pngMagic) {
		return "", otherError("response was not a PNG (invalid signature)")
	}
	saveStarted := time.Now()
	pattern := keptClipPattern
	if dir == "" {
		dir, pattern = os.TempDir(), tempClipPattern
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", otherError("creating temp file: %v", err)
	}
	name := f.Name()
	_, writeErr := f.Write(body)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(name)
		return "", otherError("writing image: %v", errors.Join(writeErr, closeErr))
	}
	absolute, err := filepath.Abs(name)
	if err != nil {
		_ = os.Remove(name)
		return "", otherError("image path: %v", err)
	}
	fmt.Fprintf(verbose, "clipwire: save %s\n", time.Since(saveStarted).Round(time.Microsecond))
	return absolute, nil
}

func runPull(args []string) {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	socket := fs.String("socket", defaultPullSocket(), "unix socket to connect to")
	dir := fs.String("dir", "", "directory to keep the PNG in (default: the system temp directory, for a day)")
	verbose := fs.Bool("v", false, "print socket metadata and stage timings")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "clipwire: unexpected arguments")
		os.Exit(2)
	}
	var diagnostics io.Writer = io.Discard
	if *verbose {
		diagnostics = os.Stderr
	}
	// From here on, an empty dir means that --dir was not given at all.
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dir" && *dir == "" {
			*dir = os.TempDir()
		}
	})
	if *dir == "" {
		pruneOldClips(os.TempDir())
	}
	name, err := pullImage(*socket, *dir, defaultTimeouts, diagnostics)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		var failure *pullError
		if errors.As(err, &failure) {
			os.Exit(failure.code)
		}
		os.Exit(5)
	}
	fmt.Println(name)
}

// The name alone says whether cleanup may delete an image: only a pull without
// --dir uses clipwire's own name. An image saved with --dir is the user's to
// keep, whichever directory that is, and so is any other tool's file.
// tempClip matches what os.CreateTemp makes of tempClipPattern.
const (
	tempClipPattern = "clipwire-*.png"
	keptClipPattern = "clip-*.png"
)

var tempClip = regexp.MustCompile(`^clipwire-[0-9]+\.png$`)

// pruneOldClips removes temporary clips older than 24h (best-effort).
func pruneOldClips(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, tempClipPattern))
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, m := range matches {
		if !tempClip.MatchString(filepath.Base(m)) {
			continue
		}
		if info, err := os.Stat(m); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(m)
		}
	}
}
