package main

import "errors"

// Windows has none of what a supervisor needs: a socket that two processes accept on, and a signal that says to leave.
var errNoSupervisor = errors.New("there is no supervisor on Windows")

type supervisorConfig struct{ Addr, ControlSocket, WorkerBin, WorkerConfig, file string }

func fileID(string) string { return "" }

func supervise([]string) error { return errNoSupervisor }

func supervisorOf(func() ([]string, error)) (supervisorConfig, error) {
	return supervisorConfig{}, errNoSupervisor
}

func resolveWorkerLaunch(supervisorConfig) ([]string, map[string]string, error) {
	return nil, nil, errNoSupervisor
}
