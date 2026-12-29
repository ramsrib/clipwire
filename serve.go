package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func defaultServeSocket() string {
	if s := os.Getenv("CLIPWIRE_SOCKET"); s != "" {
		return s
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".clipwire.sock")
}

type healthResponse struct {
	App     string  `json:"app"`
	Version string  `json:"version"`
	PID     int     `json:"pid"`
	Socket  string  `json:"socket"`
	UptimeS float64 `json:"uptime_s"`
}
type statusResponse struct {
	App     string         `json:"app"`
	Version string         `json:"version"`
	Tunnels []tunnelStatus `json:"tunnels"`
}

func serveHandler(socket string, started time.Time, readPNG func() ([]byte, error), statuses func() []tunnelStatus) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/health" && r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(healthResponse{"clipwire", version, os.Getpid(), socket, time.Since(started).Seconds()})
		case "/status":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(statusResponse{"clipwire", version, statuses()})
		case "/":
			png, err := readPNG()
			if errors.Is(err, errNoImage) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if err != nil {
				http.Error(w, "clipboard read failed", http.StatusInternalServerError)
				fmt.Fprintln(os.Stderr, "clipwire serve: clipboard read:", err)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			n, _ := w.Write(png)
			fmt.Fprintf(os.Stderr, "clipwire serve: served %d bytes\n", n)
		}
	})
}

// removeStaleSocket clears the path for a new listener, but only of a socket
// nobody answers: taking over a running daemon's path cuts it off for good.
func removeStaleSocket(socket string) error {
	info, err := os.Lstat(socket)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket; move it or choose another --socket", socket)
	}
	conn, err := net.DialTimeout("unix", socket, 3*time.Second)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("another daemon is already listening on %s; stop it first or choose another --socket", socket)
	}
	if os.IsNotExist(err) {
		return nil
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("checking %s: %w", socket, err)
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing stale socket: %w", err)
	}
	return nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	socket := fs.String("socket", defaultServeSocket(), "unix socket to listen on")
	tunnels := fs.String("tunnels", defaultTunnelsPath(), "file containing ssh aliases to supervise")
	remote := fs.String("remote-socket", "/tmp/clipwire.sock", "forwarded socket on targets")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	if !laptopSupported {
		return fmt.Errorf("macOS only")
	}
	if err := removeStaleSocket(*socket); err != nil {
		return err
	}
	ln, err := net.Listen("unix", *socket)
	if err != nil {
		return fmt.Errorf("listen %s: %w", *socket, err)
	}
	if err := os.Chmod(*socket, 0o600); err != nil {
		_ = ln.Close()
		return fmt.Errorf("chmod socket: %w", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	manager := &tunnelManager{path: *tunnels, local: *socket, remote: *remote}
	fmt.Fprintf(os.Stderr, "clipwire serve: listening on %s\n", *socket)
	return serveUntilDone(ctx, ln, serveHandler(*socket, time.Now(), readClipboardPNG, manager.snapshot), manager.run)
}

// Closing the listener also removes its socket. Nothing may remove the path
// after that: while supervise still winds down, it can belong to a new daemon.
func serveUntilDone(ctx context.Context, ln net.Listener, handler http.Handler, supervise func(context.Context)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped := make(chan struct{})
	go func() { defer close(stopped); supervise(ctx) }()
	srv := &http.Server{Handler: handler}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	err := srv.Serve(ln)
	cancel()
	<-stopped // Reap every watchdog before serve returns on signals or errors.
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
