package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Keep test names and socket filenames short for Darwin's 104-byte Unix
// socket address limit under the macOS temporary directory.
func testSocket(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "s")
}
func unixServer(t *testing.T, socket string, handler http.Handler) {
	t.Helper()
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
}
func requirePullError(t *testing.T, err error, code int, contains string) {
	t.Helper()
	var e *pullError
	if !errors.As(err, &e) || e.code != code || !strings.Contains(e.Error(), contains) {
		t.Fatalf("got %v, want code %d and %q", err, code, contains)
	}
}

func TestPullErrors(t *testing.T) {
	limits := requestTimeouts{time.Second, 30 * time.Millisecond, time.Second}
	t.Run("missing", func(t *testing.T) {
		_, err := pullImage(testSocket(t), t.TempDir(), limits, io.Discard)
		requirePullError(t, err, 4, "no tunnel:")
	})
	t.Run("not socket", func(t *testing.T) {
		sock := testSocket(t)
		if err := os.WriteFile(sock, []byte("not a socket"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := pullImage(sock, t.TempDir(), limits, io.Discard)
		requirePullError(t, err, 4, "is not a socket")
	})
	t.Run("refused", func(t *testing.T) {
		sock := testSocket(t)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		ln.SetUnlinkOnClose(false)
		_ = ln.Close()
		_, err = pullImage(sock, t.TempDir(), limits, io.Discard)
		requirePullError(t, err, 4, "tunnel socket is dead:")
	})
	t.Run("headers stalled", func(t *testing.T) {
		sock := testSocket(t)
		unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		_, err := pullImage(sock, t.TempDir(), limits, io.Discard)
		requirePullError(t, err, 4, "laptop daemon did not answer within 30ms")
	})
	for _, tc := range []struct {
		name    string
		status  int
		ct      string
		body    []byte
		code    int
		message string
	}{
		{"no image", 204, "", nil, 3, "no image on the laptop clipboard"},
		{"PNG", 200, "image/png", append(append([]byte{}, pngMagic...), 1, 2, 3), 0, ""},
		{"other status", 500, "text/plain", nil, 5, "500 Internal Server Error"},
		{"bad signature", 200, "image/png", []byte("not a PNG"), 5, "invalid signature"},
		{"bad content type", 200, "text/plain", pngMagic, 5, "Content-Type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := testSocket(t)
			unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.ct != "" {
					w.Header().Set("Content-Type", tc.ct)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			}))
			var diagnostics bytes.Buffer
			name, err := pullImage(sock, t.TempDir(), limits, &diagnostics)
			if tc.code != 0 {
				requirePullError(t, err, tc.code, tc.message)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(body, tc.body) || !filepath.IsAbs(name) {
				t.Fatalf("saved PNG: %s %v", name, err)
			}
			info, _ := os.Stat(name)
			if info.Mode().Perm() != 0600 {
				t.Fatal("image permissions")
			}
			for _, part := range []string{"owner uid=", "mode=", "dial ", "response headers ", "response body ", "save ", "total "} {
				if !strings.Contains(diagnostics.String(), part) {
					t.Fatalf("missing %q in %s", part, diagnostics.String())
				}
			}
		})
	}
	t.Run("body stalled", func(t *testing.T) {
		sock := testSocket(t)
		unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}))
		limits.body = 30 * time.Millisecond
		_, err := pullImage(sock, t.TempDir(), limits, io.Discard)
		requirePullError(t, err, 5, "body deadline 30ms")
	})
	t.Run("body truncated", func(t *testing.T) {
		sock := testSocket(t)
		unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "999")
			_, _ = w.Write(pngMagic)
		}))
		_, err := pullImage(sock, t.TempDir(), limits, io.Discard)
		requirePullError(t, err, 5, "unexpected EOF")
	})
}

func TestPullRedirect(t *testing.T) {
	sock := testSocket(t)
	unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	_, err := pullImage(sock, t.TempDir(), defaultTimeouts, io.Discard)
	requirePullError(t, err, 5, "302 Found")
}

func TestServeRouting(t *testing.T) {
	reads := 0
	handler := serveHandler("/fake/socket", time.Now(), func() ([]byte, error) { reads++; return pngMagic, nil }, func() []tunnelStatus { return []tunnelStatus{} })
	for _, path := range []string{"/health", "/status", "/missing", "/health/"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		expected := 200
		if path == "/missing" || path == "/health/" {
			expected = 404
		}
		if w.Code != expected {
			t.Fatalf("%s: %d", path, w.Code)
		}
		if expected == 200 {
			if w.Header().Get("Content-Type") != "application/json" {
				t.Fatal("not JSON")
			}
			var data map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || data["app"] != "clipwire" || data["version"] != version {
				t.Fatalf("%s: %s", path, w.Body.String())
			}
		}
	}
	if reads != 0 {
		t.Fatal("diagnostic route read clipboard")
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), pngMagic) || reads != 1 {
		t.Fatal("clipboard route")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/", nil))
	if w.Code != 405 || reads != 1 {
		t.Fatal("POST read clipboard")
	}
	handler = serveHandler("/fake", time.Now(), func() ([]byte, error) { return nil, errNoImage }, func() []tunnelStatus { return nil })
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 204 {
		t.Fatal("expected no image")
	}
}

func TestDoctorJSON(t *testing.T) {
	sock := testSocket(t)
	reads := 0
	handler := serveHandler(sock, time.Now(), func() ([]byte, error) { reads++; return pngMagic, nil }, func() []tunnelStatus { return []tunnelStatus{} })
	unixServer(t, sock, handler)
	var health healthResponse
	if err := daemonJSON(sock, "/health", &health); err != nil {
		t.Fatal(err)
	}
	var status statusResponse
	if err := daemonJSON(sock, "/status", &status); err != nil {
		t.Fatal(err)
	}
	if reads != 0 {
		t.Fatal("doctor read clipboard")
	}
	for _, tc := range []struct{ name, ct, body string }{
		{"old daemon", "image/png", string(pngMagic)},
		{"wrong app", "application/json", `{"app":"other","version":"0.2.0","pid":1,"socket":"s","uptime_s":0}`},
		{"missing schema", "application/json", `{"app":"clipwire","version":"0.2.0"}`},
		{"bad JSON", "application/json", `not JSON`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := testSocket(t)
			unixServer(t, sock, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ct)
				_, _ = io.WriteString(w, tc.body)
			}))
			if err := daemonJSON(sock, "/health", &health); err == nil {
				t.Fatal("trusted invalid health")
			}
		})
	}
}
