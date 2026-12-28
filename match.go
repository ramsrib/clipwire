package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
)

type tunnelHost struct {
	Alias    string
	User     string
	Hostname string
	Port     string
	// RemoteForwards holds the `remoteforward` lines from `ssh -G`, newline-joined.
	RemoteForwards string
}

// RemoteForwardConflict reports whether the user's ssh config already forwards
// remoteSocket for this host (the pre-0.2 setup). The user's own sessions would
// then rebind the tunnel's path and leave it dead when they exit.
func (h tunnelHost) RemoteForwardConflict(remoteSocket string) bool {
	for _, line := range strings.Split(h.RemoteForwards, "\n") {
		if f := strings.Fields(line); len(f) > 0 && (f[0] == remoteSocket || strings.HasPrefix(f[0], remoteSocket+":")) {
			return true
		}
	}
	return false
}

func (h tunnelHost) key() string { return h.User + "@" + h.Hostname + ":" + h.Port }

func destinationMatches(dest string, h tunnelHost) bool {
	if strings.HasPrefix(dest, "ssh://") {
		return false
	}
	host := dest
	if i := strings.IndexByte(dest, '@'); i >= 0 {
		if dest[:i] == "" || dest[:i] != h.User {
			return false
		}
		host = dest[i+1:]
	}
	return host == h.Alias
}

// Match only the documented ssh subset. Unknown options fail closed. Like ssh,
// accept options on both sides of the destination, and stop at the remote
// command, which is possibly secret.
func matchSSH(argv []string, h tunnelHost) bool {
	if len(argv) < 2 || filepath.Base(argv[0]) != "ssh" {
		return false
	}
	const withArg = "BbcDEeFIiJLlmOoPpQRSWw"
	const noArg = "1246AaCfGgKkMNnqsTtVvXxYy"
	matched := false
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if matched && (arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-") {
			return true
		}
		if arg == "--" {
			return i+1 < len(argv) && destinationMatches(argv[i+1], h)
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if !destinationMatches(arg, h) {
				return false
			}
			matched = true
			continue
		}
		for j := 1; j < len(arg); j++ {
			opt := arg[j]
			if strings.ContainsRune(withArg, rune(opt)) {
				value := arg[j+1:]
				if value == "" {
					i++
					if i == len(argv) {
						return false
					}
					value = argv[i]
				}
				switch opt {
				case 'F', 'J', 'O', 'W', 'Q':
					return false
				case 'l':
					if value != h.User {
						return false
					}
				case 'p':
					if value != h.Port {
						return false
					}
				case 'o':
					fields := strings.FieldsFunc(value, func(r rune) bool { return r == '=' || r == ' ' || r == '\t' })
					if len(fields) < 2 {
						return false
					}
					switch strings.ToLower(fields[0]) {
					case "user", "port", "hostname", "hostkeyalias", "proxyjump", "proxycommand":
						return false
					}
				}
				break
			}
			if !strings.ContainsRune(noArg, rune(opt)) {
				return false
			}
			// These print configuration/version rather than establishing a session.
			if opt == 'G' || opt == 'V' {
				return false
			}
		}
	}
	return matched
}

func matchMosh(argv []string, h tunnelHost) bool {
	if len(argv) != 4 || filepath.Base(argv[0]) != "mosh-client" ||
		!strings.HasPrefix(argv[1], "-# ") || !strings.HasSuffix(argv[1], " |") {
		return false
	}
	if net.ParseIP(argv[2]) == nil {
		return false
	}
	port, err := strconv.Atoi(argv[3])
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	original := strings.TrimSuffix(strings.TrimPrefix(argv[1], "-# "), " |")
	options := true
	for _, arg := range strings.Fields(original) {
		if options && arg == "--" {
			options = false
			continue
		}
		if options && strings.HasPrefix(arg, "-") {
			continue
		}
		return destinationMatches(arg, h)
	}
	return false
}

// kern.procargs2: native int32 argc, executable path, NUL padding, argc
// NUL-terminated argv strings. Environment bytes after argv are never inspected.
func parseProcargs2(raw []byte) (string, []string, error) {
	invalid := fmt.Errorf("invalid kern.procargs2")
	if len(raw) < 4 {
		return "", nil, invalid
	}
	argc := int(int32(binary.NativeEndian.Uint32(raw[:4])))
	raw = raw[4:]
	if argc < 1 || argc > len(raw) {
		return "", nil, invalid
	}
	end := bytes.IndexByte(raw, 0)
	if end <= 0 {
		return "", nil, invalid
	}
	executable := string(raw[:end])
	raw = raw[end:]
	raw = bytes.TrimLeft(raw, "\x00")
	argv := make([]string, 0, argc)
	for range argc {
		end = bytes.IndexByte(raw, 0)
		if end < 0 {
			return "", nil, invalid
		}
		argv = append(argv, string(raw[:end]))
		raw = raw[end+1:]
	}
	return executable, argv, nil
}

// cString returns b up to its first NUL. Kernel fixed-size name fields are not
// zero-filled past the terminator (p_comm can read "ssh\x00pt\x00..."), so
// trimming trailing NULs is not enough.
func cString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}
