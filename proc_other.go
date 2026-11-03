//go:build !darwin

package main

const laptopSupported = false

type ownerProcess struct {
	PID  int
	Kind string
	Argv []string
}

func interactiveProcesses(_ map[int]bool) ([]ownerProcess, error) { return nil, nil }
