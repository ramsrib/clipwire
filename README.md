# clipwire

Paste clipboard **images** into a terminal program running on a **remote** machine
over SSH: the thing that normally doesn't work, because a program can only read
the clipboard of the machine it runs on.

Built for pasting screenshots into CLI coding agents (Claude Code, etc.) running
in a remote tmux/SSH session, but it's generic: it hands the remote side a PNG
file and prints its path.

## The problem, in one rule

> **A program can only read the clipboard of the machine it is running on.**

Your screenshot is on your **laptop's** clipboard. Your terminal program runs on
the **remote** host. When it tries to paste, it reads the *remote's* clipboard,
which never has your screenshot. SSH doesn't forward image clipboard data, and
tmux strips binary clipboard content entirely.

## How it works: two pieces, one per machine

The work splits across two machines, so clipwire is one binary run in two modes:

```
   LAPTOP (has the image)                       REMOTE (runs your CLI program)
   ┌────────────────────────┐                   ┌────────────────────────────┐
   │  📋 clipboard: shot     │                   │  your terminal program      │
   │                         │    SSH tunnel     │                             │
   │  clipwire serve  ◀──────┼──(reverse socket)─┼──  clipwire pull            │
   │  (launchd daemon,       │                   │   (on demand)               │
   │   reads clipboard,      │   1. "send image" │                             │
   │   returns PNG) ─────────┼──── 2. PNG bytes ─┼─▶ saves /tmp/clipwire-X.png │
   │                         │                   │   prints the path ──────────┼─▶ paste
   └────────────────────────┘                   └────────────────────────────┘
```

- **`clipwire serve`** runs on the **laptop** as a background daemon. It listens on
  a unix socket and, when asked, reads the clipboard as PNG and returns the bytes.
  It must already be running because the request originates from the remote: the
  remote can only connect to something already listening.
- **`clipwire pull`** runs on the **remote**, on demand. It reaches back through an
  SSH reverse-tunnel to the daemon, saves the PNG to a unique temp file, and prints
  the path. You (or a tmux binding) then hand that path to your program, which can
  read a file even though it can't reach your laptop's clipboard.

The SSH **reverse tunnel** maps a socket on the remote back to the daemon's socket
on the laptop. The daemon owns a separate SSH connection for each configured
target, and opens it while an interactive ssh or mosh client to that alias is
running on this laptop. Nothing on the laptop needs to be internet-reachable.

## Install

### Homebrew (recommended)

**Laptop** (macOS: runs the daemon):

```bash
brew install ramsrib/tap/clipwire
brew services start clipwire       # run the clipboard daemon under launchd
```

**Remote: macOS** (where your terminal program runs: only needs `pull`):

```bash
brew install ramsrib/tap/clipwire
```

**Remote: Linux** (`pull` only: the daemon is macOS-only, so a Linux box is always
the remote, never the clipboard source):

```bash
go install github.com/ramsrib/clipwire@latest
```

`go install` drops the binary in `$(go env GOPATH)/bin` (usually `~/go/bin`), which is
frequently **not** on your `PATH`, so `clipwire` won't be found until you add it. In
your shell rc (`~/.profile` for login bash, and/or `~/.zshrc`):

```bash
export PATH="$HOME/go/bin:$PATH"
```

Upgrade later by re-running `go install github.com/ramsrib/clipwire@latest`.
(Prefer Homebrew? `brew install ramsrib/tap/clipwire` also works on Linux once
[Homebrew on Linux](https://docs.brew.sh/Homebrew-on-Linux) is installed.)

### Enable session-owned tunnels (0.2+)

On the **laptop**, put one SSH alias per line in `~/.config/clipwire/tunnels`:

```bash
mkdir -p ~/.config/clipwire
cat > ~/.config/clipwire/tunnels <<'EOF'
# Aliases from ~/.ssh/config
mac-personal
my-linux-host
EOF
brew services restart clipwire
```

A missing file disables tunnels. Blank lines and `#` comments are ignored. The
file is checked every 2 seconds and reloaded when its mtime changes. Override its
path with `CLIPWIRE_TUNNELS` or `clipwire serve --tunnels PATH`; use
`--remote-socket PATH` to change the target socket from `/tmp/clipwire.sock`.
The laptop socket defaults to `$CLIPWIRE_SOCKET` or `~/.clipwire.sock`.

The daemon resolves aliases through `/usr/bin/ssh -G` at configuration changes and
every 5 minutes. Aliases resolving to the same user, hostname, and port share one
supervision key; only the first alias is used. It uses `/usr/bin/ssh` with batch
authentication and the service's inherited `SSH_AUTH_SOCK`, so it works with
launchd's minimal PATH. Authentication must work without prompting. SSH stderr and
lifecycle events go to the service's stderr log.

A tunnel stays up only while an interactive ssh or mosh client to that **exact
alias** runs on this laptop. The client must have a controlling terminal. After
the last client exits, the tunnel closes after up to about **22 seconds** (20s
grace plus a 2s poll); laptop sleep can extend this. Reconnecting during grace
keeps the tunnel alive. A failed SSH connection retries after 2, 5, 10, 30, then
60 seconds while an owner still exists; it never reconnects while unowned.

The tunnel's connection ignores the alias's own `LocalForward`, `RemoteForward`,
`DynamicForward` and `RemoteCommand`: those belong to your session. Its state is
`connecting` until the target confirms the forward, then `up`.

Matching is deliberately conservative: connecting by IP or a different alias
doesn't count. An explicit `user@alias` or `-l`/`-p` (before or after the alias)
counts only if it agrees with the resolved user/port; User/Port overrides that change those values do not count.
`ssh://` destinations, `-F`, `-J`, `-O`, `-W`, and `-o` overrides of User, Port,
Hostname, HostKeyAlias, ProxyJump, or ProxyCommand do not count. Combined short
flags, ordinary mux clients, and Tarp's ControlMaster/ControlPath options work;
a background ControlMaster without a tty does not keep a tunnel alive. For
mosh, clipwire reads the original arguments recorded by `mosh-client` and splits
on whitespace; complex quoting or separate option values may not match. Prefer
`--option=value` when possible. Unknown ssh options fail closed.

**Two laptops forwarding to one target: the last bind wins.** Each laptop owns
its own tunnel, so opening a tunnel on one can displace the other's target socket.

### Migrate from 0.1

Do these in order on the laptop:

1. Remove `RemoteForward /tmp/clipwire.sock ...` from `~/.ssh/config`.
2. Close old forwarding masters with `ssh -O exit <host>` (this closes sessions
   using that master).
3. Upgrade to 0.2 and run `brew services restart clipwire`.
4. Then create the tunnels file above and open an interactive ssh/mosh session.

Do not leave the old RemoteForward active: extra connections can rebind the same
remote path and leave it dead when they exit.

### SSH server prerequisite (once per target)

clipwire does not edit your SSH config for you.

**Server (required)**: on that remote host, let sshd reclaim the socket. Add
`StreamLocalBindUnlink yes` to its `sshd_config` as a one-time drop-in (run by hand: needs sudo):

```bash
echo "StreamLocalBindUnlink yes" | sudo tee /etc/ssh/sshd_config.d/clipwire.conf
```

New connections pick it up (on macOS no reload is needed).

This server-side line is **not optional**: the reverse-forward socket is created by
the *remote's* sshd, and many systems (macOS included) leave it orphaned on
disconnect: without it, the next connection's forward fails to bind with
`remote port forwarding failed`. Note that `StreamLocalBindUnlink` in the *client*
`~/.ssh/config` does **not** help here: client-side it only governs `-L` local
forwards.

### From source

```bash
git clone https://github.com/ramsrib/clipwire && cd clipwire
./setup.sh install-daemon          # build + start the launchd daemon (laptop)
./setup.sh push <host>             # copy the binary to a remote
```
(The server-side `sshd_config` step is manual: see "Server (required)" above.)

Configure the tunnels file above and open an interactive SSH or mosh session
from this laptop, then paste away.
(For one-keypress paste, add the `prefix + C-v` tmux binding from `install/clipwire.tmux`
on the remote: see Usage below.)

## Usage

### With tmux: the point (one keypress)

Add a binding **on the machine where tmux runs** (the remote / paste target): copy
`install/clipwire.tmux`, or drop this into your tmux config:

```tmux
# prefix + C-v: pull the laptop's clipboard image over the SSH reverse tunnel and
# type the saved file path into the focused pane (so a CLI agent can read it).
bind-key C-v run-shell 'PATH="$HOME/go/bin:/opt/homebrew/bin:$PATH:$HOME/.local/bin"; e=$(mktemp) && if p=$(clipwire pull 2>"$e"); then tmux send-keys -t "#{pane_id}" " $p "; else tmux display-message -c "#{client_name}" -d 5000 "$(head -c 300 "$e" | sed "s/[##%]/&&/g")"; fi; rm -f "$e"'
```

Then: copy an image on your laptop → in the remote pane press **`prefix + C-v`** → the
image path lands in your prompt.

- **Why `C-v`, not `P`?** `P` is commonly already bound (e.g. tmux's `choose-buffer`).
- **Why set `PATH`?** The binding runs both `clipwire` and `tmux`. tmux `run-shell` uses
  a non-login shell that may not have Homebrew (`/opt/homebrew/bin`), `~/go/bin` or
  `~/.local/bin` (`setup.sh push`) on `PATH`.
- The binding needs tmux 3.2 or later.
- A failed pull types nothing into the pane; tmux displays the error for 5 seconds.
  `clipwire pull` exits **3** = no image, **4** = daemon unreachable, **5** = other
  response or file error.

### By hand

```bash
clipwire serve     # laptop daemon (normally run by launchd / brew services, not by hand)
clipwire pull      # remote: save the clipboard image to a temp file, print its path
clipwire pull --dir DIR   # save there instead, and keep it
clipwire pull -v   # remote: socket owner/mode and stage timings on stderr
clipwire doctor    # laptop and/or target diagnostics, without fetching an image
clipwire doctor --image --json  # include an image check; machine-readable results
```

Without `--dir`, images are temporary: they are named `clipwire-<number>.png`, and
each such pull first removes those older than 24 hours from the system temp
directory. With `--dir` they are named `clip-<number>.png` and never removed, even if
you choose the temp directory itself.

## Troubleshooting

Run `clipwire doctor` on the target and laptop. It detects roles from what
exists: `$CLIPWIRE_SOCKET`, `~/.clipwire.sock` or a tunnels file for the laptop
(macOS only), and `/tmp/clipwire.sock` for the target. A tunnels file without a
socket is a FAIL: the daemon is not running. Use `--socket`, `--remote-socket`, and
`--tunnels` for custom paths. A socket you name is checked even if it is missing:
`--socket` always selects the laptop, and `--remote-socket` the target unless this is
the laptop, where a missing one is only a warning. Use `--role laptop` or
`--role target` to check just that role and fail if its socket is missing, for example
on a Mac that is both. It reports `ok`, `warn`, or `FAIL` with fixes, exits
1 if any check fails, and supports `--json`. Without `--image` it probes only
`/health` and `/status`, never requests `/`; a pre-0.2 daemon may itself read the
clipboard for those paths, which is why doctor rejects non-JSON responses. With
`--image` it also reads the clipboard once for each role it detects.

| Message / check | What to do |
| --- | --- |
| `no tunnel: ... does not exist` | Connect from the laptop using an exact configured alias. Check that the tunnels file exists and `doctor` lists it. |
| `... is not a socket` | Inspect the named path; relocate the conflicting file, then reconnect. |
| `tunnel socket is dead` / connect refused | The socket is stale. Reconnect from the laptop; inspect its `doctor` tunnel state. Remove any old RemoteForward configuration. |
| `could not connect ... within 3s` | Inspect the socket holder and laptop tunnel status; reconnect the session. |
| `connected ... did not answer within 8s` | The tunnel stalled or the laptop daemon is busy. Check laptop health and logs, then restart the service if needed. |
| `no image on the laptop clipboard` (204) | Copy an image on the laptop, then retry. |
| `reading response` / non-PNG / other HTTP status | Use `pull -v` for stage timings and inspect laptop logs. Image bodies have a 60s deadline. |
| `pre-0.2 daemon`, invalid `/health`, or missing `/status` | Upgrade and run `brew services restart clipwire` on the laptop. v0.1 serves clipboard bytes at every path. |
| `another daemon is already listening` | `serve` won't take over a live socket. Stop the other daemon (`brew services stop clipwire`, or `./setup.sh uninstall`) first. |
| `owned=false` or no tunnel status | Use the exact alias from a terminal on this laptop. Check `ssh -G <alias>` and serve logs for resolution failures or duplicate destinations. |
| `backoff` with SSH stderr | Fix authentication or SSH connectivity. For bind failures, enable **server-side** `StreamLocalBindUnlink yes` and remove old forwarding masters. |
| No socket holder from `lsof` | This check is best effort: lsof may be absent or restricted, or the socket may be stale. Other checks still run. |

The daemon's `/health` endpoint reports version, PID, socket, and uptime without
reading the clipboard. `/status` reports ownership PIDs, lifecycle state and its
start time, connection attempts, last exit code, last 2KB of SSH stderr, and next
retry. Only `GET /` requests the clipboard; unknown paths return 404.

## Security notes

- The tunnel uses a **unix-domain socket** (not a TCP port), so the clipboard isn't
  exposed on any network interface. On a shared remote host, file permissions on the
  forwarded socket gate access: anyone who can read it can pull your clipboard.
- The daemon serves whatever image is on the clipboard *at request time*. It holds
  nothing and logs no image data.

## Limitations

- The daemon's clipboard reader is macOS-only today (`serve` runs on the laptop,
  which is assumed to be a Mac). `pull` runs anywhere Go runs.
- tmux blocks binary clipboard data, which is *why* this exists: clipwire never puts
  the image on a clipboard; it moves a file and passes a path.

## License

MIT: see [LICENSE](./LICENSE).
