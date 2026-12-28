package main

import (
	"encoding/binary"
	"reflect"
	"testing"
)

func TestMatchSSH(t *testing.T) {
	h := tunnelHost{Alias: "alias", User: "sri", Hostname: "example.test", Port: "22"}
	tests := []struct {
		name string
		argv []string
		want bool
	}{
		{"alias", []string{"ssh", "alias"}, true},
		{"user", []string{"/usr/bin/ssh", "sri@alias"}, true},
		{"other user", []string{"ssh", "otheruser@alias"}, false},
		{"resolved user mismatch", []string{"ssh", "-l", "localname", "alias"}, false},
		{"login separate", []string{"ssh", "-l", "sri", "alias"}, true},
		{"login attached", []string{"ssh", "-lsri", "alias"}, true},
		{"port separate", []string{"ssh", "-p", "22", "alias"}, true},
		{"port attached", []string{"ssh", "-p22", "alias"}, true},
		{"other port", []string{"ssh", "-p2222", "alias"}, false},
		{"combined tty", []string{"ssh", "-tt", "alias"}, true},
		{"combined IPv4 verbose", []string{"ssh", "-4v", "alias"}, true},
		{"combined argument", []string{"ssh", "-vp22", "alias"}, true},
		{"Tarp", []string{"ssh", "-o", "ControlMaster=yes", "-o", "ControlPath=~/.ssh/123", "-t", "alias", "long script -F secret"}, true},
		{"config", []string{"ssh", "-F", "other-config", "alias"}, false},
		{"jump", []string{"ssh", "-Jjump", "alias"}, false},
		{"control", []string{"ssh", "-O", "exit", "alias"}, false},
		{"stdio", []string{"ssh", "-W", "server:22", "alias"}, false},
		{"override user", []string{"ssh", "-o", "User=x", "alias"}, false},
		{"override even same", []string{"ssh", "-oUSER=sri", "alias"}, false},
		{"override whitespace", []string{"ssh", "-o", "pOrT 22", "alias"}, false},
		{"override hostname", []string{"ssh", "-oHostname=example.test", "alias"}, false},
		{"override host key", []string{"ssh", "-oHostKeyAlias=x", "alias"}, false},
		{"override proxy jump", []string{"ssh", "-oProxyJump=x", "alias"}, false},
		{"override proxy command", []string{"ssh", "-oProxyCommand=exec something", "alias"}, false},
		{"terminator", []string{"ssh", "--", "sri@alias", "-F"}, true},
		{"URI", []string{"ssh", "ssh://sri@alias"}, false},
		{"hostname is not alias", []string{"ssh", "example.test"}, false},
		{"case sensitive alias", []string{"ssh", "Alias"}, false},
		{"other port after alias", []string{"ssh", "alias", "-p", "2222"}, false},
		{"other user after alias", []string{"ssh", "alias", "-lroot"}, false},
		{"same port after alias", []string{"ssh", "alias", "-p", "22", "-t", "tmux"}, true},
		{"command options", []string{"ssh", "alias", "mosh-server", "-p", "2222"}, true},
		{"command after terminator", []string{"ssh", "alias", "--", "-p", "2222"}, true},
		{"missing argument", []string{"ssh", "-p"}, false},
		{"no destination", []string{"ssh", "-tt"}, false},
		{"unknown option", []string{"ssh", "-z", "alias"}, false},
		{"config print only", []string{"ssh", "-G", "alias"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchSSH(tc.argv, h); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	// Every argument-taking option must consume its argument, not confuse it for
	// the destination. Dangerous or diagnostic options intentionally fail closed.
	for _, opt := range "BbcDEeFIiJLlmOoPpQRSWw" {
		t.Run("consume_"+string(opt), func(t *testing.T) {
			if matchSSH([]string{"ssh", "-" + string(opt), "alias", "other"}, h) {
				t.Fatal("option argument matched as destination")
			}
		})
	}
}

func TestMatchMosh(t *testing.T) {
	h := tunnelHost{Alias: "alias", User: "sri", Hostname: "example.test", Port: "22"}
	for _, tc := range []struct {
		original string
		want     bool
	}{
		{"alias", true}, {"sri@alias", true}, {"other@alias", false},
		{"--ssh=ssh --predict=adaptive alias", true},
		{"-- alias", true}, {"--predict=always -- sri@alias", true},
		{"other", false}, {"", false}, {"--predict=always", false},
		{"ssh://sri@alias", false},
	} {
		t.Run(tc.original, func(t *testing.T) {
			argv := []string{"/usr/local/bin/mosh-client", "-# " + tc.original + " |", "192.0.2.1", "60001"}
			if got := matchMosh(argv, h); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
	for _, argv := range [][]string{nil, {"mosh-client", "garbage", "192.0.2.1", "60001"}, {"mosh-client", "-# alias |", "not-ip", "60001"}, {"mosh-client", "-# alias |", "192.0.2.1", "bad"}, {"mosh-client", "alias"}} {
		if matchMosh(argv, h) {
			t.Fatalf("matched garbage: %v", argv)
		}
	}
}

func TestParseProcargs2(t *testing.T) {
	raw := make([]byte, 4)
	binary.NativeEndian.PutUint32(raw, 4)
	raw = append(raw, []byte("/usr/bin/ssh\x00\x00\x00ssh\x00-tt\x00alias\x00\x00SECRET=never-read\x00")...)
	executable, argv, err := parseProcargs2(raw)
	if err != nil || executable != "/usr/bin/ssh" || !reflect.DeepEqual(argv, []string{"ssh", "-tt", "alias", ""}) {
		t.Fatalf("got %q %q %v", executable, argv, err)
	}
	for _, raw := range [][]byte{nil, {1, 2, 3}, make([]byte, 8), {255, 255, 255, 255, 0}, {1, 0, 0, 0, 'x', 0, 'a'}} {
		if _, _, err := parseProcargs2(raw); err == nil {
			t.Fatalf("accepted malformed bytes %v", raw)
		}
	}
}

func TestCStringStopsAtFirstNUL(t *testing.T) {
	cases := map[string]string{
		"ssh\x00pt\x00\x00sion\x00rap":    "ssh",
		"mosh-client\x00\x00\x00\x00\x00": "mosh-client",
		"sixteencharsname":                "sixteencharsname",
		"":                                "",
	}
	for in, want := range cases {
		if got := cString([]byte(in)); got != want {
			t.Errorf("cString(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRemoteForwardConflict(t *testing.T) {
	h := tunnelHost{RemoteForwards: "/tmp/clipwire.sock /Users/sri/.clipwire.sock\n[localhost]:8080 [localhost]:80"}
	if !h.RemoteForwardConflict("/tmp/clipwire.sock") {
		t.Error("expected conflict for /tmp/clipwire.sock")
	}
	if h.RemoteForwardConflict("/tmp/clipwire-other.sock") {
		t.Error("unexpected conflict for a different socket")
	}
	if (tunnelHost{}).RemoteForwardConflict("/tmp/clipwire.sock") {
		t.Error("unexpected conflict with no forwards")
	}
}
