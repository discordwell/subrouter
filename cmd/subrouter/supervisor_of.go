package main

import (
	"errors"
	"slices"
)

// supervisorOf is how this worker's supervisor was started: which private address it opens, and where it takes commands. The worker
// gets a socket of the supervisor's own as --addr, and no supervisor says what stands before it; that of the Mac is of 2026-11-22
// until step 14b. But each has it in the command line that it was started with, and that is what args reads.
func supervisorOf(args func() ([]string, error)) (supervisorConfig, error) {
	line, err := args()
	if err != nil {
		return supervisorConfig{}, err
	}
	verb := slices.Index(line, "supervise")
	if verb < 0 {
		return supervisorConfig{}, errors.New("it was not started by subrouter supervise")
	}
	config, err := parseSupervisorConfig(line[verb+1:])
	if err == nil && config.ExpectProxyProtocol {
		err = errors.New("it stands behind a front, whose address it does not know")
	}
	if err != nil {
		return supervisorConfig{}, err
	}
	return config, nil
}
