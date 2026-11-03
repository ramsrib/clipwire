//go:build darwin

package main

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const laptopSupported = true

type ownerProcess struct {
	PID  int
	Kind string
	Argv []string
}

func interactiveProcesses(excluded map[int]bool) ([]ownerProcess, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, err
	}
	var owners []ownerProcess
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		if p.Eproc.Tdev == -1 || excluded[pid] || excluded[int(p.Eproc.Ppid)] {
			continue
		}
		kind := cString(p.Proc.P_comm[:])
		if kind != "ssh" && kind != "mosh-client" {
			continue
		}
		raw, err := unix.SysctlRaw("kern.procargs2", pid)
		if err != nil {
			continue
		} // Process may have exited between sysctl calls.
		executable, argv, err := parseProcargs2(raw)
		if err != nil || filepath.Base(executable) != kind {
			continue
		}
		owners = append(owners, ownerProcess{pid, kind, argv})
	}
	return owners, nil
}
