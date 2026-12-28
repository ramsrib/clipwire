package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The test binary stands in for clipwire: startTunnel re-executes it.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "_tunnel-exec" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
