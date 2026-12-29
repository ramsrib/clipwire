package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

const version = "0.2.1"

const usage = `clipwire: paste laptop clipboard images on a remote host over SSH.

Usage:
  clipwire serve [--socket PATH] [--tunnels PATH] [--remote-socket PATH]
        Run the macOS clipboard daemon and supervise session-owned SSH tunnels.
        --socket         listen socket ($CLIPWIRE_SOCKET or ~/.clipwire.sock)
        --tunnels        one ssh alias per line ($CLIPWIRE_TUNNELS or
                         ~/.config/clipwire/tunnels); missing = no tunnels
        --remote-socket  target socket (default /tmp/clipwire.sock)

  clipwire pull [--socket PATH] [--dir DIR] [-v]
        Fetch the laptop clipboard PNG and print its saved absolute path.
        --socket  connect socket ($CLIPWIRE_SOCKET or /tmp/clipwire.sock)
        --dir     directory for the PNG, which is then never cleaned up
                  (default system temp directory, for at least 24h)
        -v        print socket metadata and stage timings to stderr

  clipwire doctor [--image] [--json] [--socket PATH] [--remote-socket PATH]
                  [--tunnels PATH] [--role laptop|target]
        Diagnose laptop and target sockets, daemon health, and tunnels.
        --role    check only this role, and fail if its socket is missing
                  (default: the roles this machine appears to have)
        --image   also read the clipboard (otherwise diagnostics never read it)
        --json    print checks as JSON

  clipwire --version
  clipwire --help
`

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Print(usage)
		return
	}
	switch args[0] {
	case "serve":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := runServe(ctx, args[1:], (*tunnelManager).run); err != nil {
			fmt.Fprintln(os.Stderr, "clipwire serve:", err)
			os.Exit(1)
		}
	case "_tunnel-exec":
		os.Exit(runTunnelExec(args[1:]))
	case "doctor":
		os.Exit(runDoctor(args[1:]))
	case "pull":
		runPull(args[1:]) // manages its own exit codes
	case "--version", "-v", "version":
		fmt.Println("clipwire", version)
	case "--help", "-h", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintln(os.Stderr, "clipwire: unknown command:", args[0])
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
