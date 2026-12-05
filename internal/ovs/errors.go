package ovs

import (
	"fmt"
	"strings"
)

// ConfigError marks a raw-OVS plan/apply failure caused by the desired-state
// declaration itself: an immutable bridge attribute that drifted, two flow ids
// colliding on one cookie, a mirror referencing a port that does not exist, or
// a malformed compiled match. The CLI maps it to exit code 3 (CONFIG_ERROR,
// OVS-SPEC §9).
type ConfigError struct {
	Err error
}

func (e *ConfigError) Error() string {
	if e == nil || e.Err == nil {
		return "ovs configuration error"
	}
	return e.Err.Error()
}

func (e *ConfigError) Unwrap() error { return e.Err }

// RunnerError marks a failure to execute an OVS/IP command through the
// transport runner (missing binary, non-zero exit, unreachable ssh host). The
// CLI maps it to exit code 4 (PROVIDER_ERROR, OVS-SPEC §9).
type RunnerError struct {
	Host    string // ovs.hosts key; empty = local host
	Command string // rendered argv, for diagnostics
	Stderr  string // captured stderr, trimmed
	Err     error
}

func (e *RunnerError) Error() string {
	host := e.Host
	if host == "" {
		host = LocalHost
	}
	msg := fmt.Sprintf("ovs command failed on host %q: %s: %v", host, e.Command, e.Err)
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

func (e *RunnerError) Unwrap() error { return e.Err }

// runnerErrorf builds a RunnerError; the caller supplies the rendered command.
func runnerErrorf(host, command string, stderr string, err error) error {
	return &RunnerError{Host: host, Command: command, Stderr: strings.TrimSpace(stderr), Err: err}
}
