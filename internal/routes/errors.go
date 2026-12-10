package routes

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/aiyor/lxm/internal/hostexec"
)

// ConfigError marks a host-route plan/apply failure caused by the declaration
// or by a foreign-route conflict: refusing to hijack a route lxm does not own,
// an unresolvable member, a proto collision. The CLI maps it to exit code 3
// (CONFIG_ERROR, ROUTES-SPEC §8).
type ConfigError struct {
	Err error
}

func (e *ConfigError) Error() string {
	if e == nil || e.Err == nil {
		return "host routes configuration error"
	}
	return e.Err.Error()
}

func (e *ConfigError) Unwrap() error { return e.Err }

// ExitCode satisfies the CLI/apply exit-code contract.
func (e *ConfigError) ExitCode() int { return 3 }

// RunnerError marks a failure to execute an `ip` command through the host
// transport (permission denied, missing iproute2, unreachable ssh host,
// unparsable output). The CLI maps it to exit code 4 (PROVIDER_ERROR,
// ROUTES-SPEC §8).
type RunnerError struct {
	Member  string // logical member name the command ran on
	Command string // rendered argv, for diagnostics
	Stderr  string // captured stderr, trimmed
	Err     error
}

func (e *RunnerError) Error() string {
	member := e.Member
	if member == "" {
		member = hostexec.LocalHost
	}
	msg := fmt.Sprintf("host-route command failed on member %q: %s: %v", member, e.Command, e.Err)
	stderr := strings.TrimSpace(e.Stderr)
	if stderr != "" {
		msg += ": " + stderr
	}
	if hint := routeErrorHint(e.Member, e.Command, stderr, e.Err); hint != "" {
		msg += "\n  hint: " + hint
	}
	return msg
}

func (e *RunnerError) Unwrap() error { return e.Err }

// ExitCode satisfies the CLI/apply exit-code contract.
func (e *RunnerError) ExitCode() int { return 4 }

// routeErrorHint turns the failures operators hit first into actionable
// guidance instead of a raw ip/ssh error (ROUTES-SPEC §8).
func routeErrorHint(member, command, stderr string, err error) string {
	combined := strings.ToLower(stderr)
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	// ssh failures are classified before the generic permission check: an ssh
	// auth failure also says "Permission denied", but it is not a kernel
	// capability problem.
	if strings.Contains(combined, "host key verification failed") || strings.Contains(combined, "permission denied (publickey") {
		return "ssh could not authenticate non-interactively: BatchMode=yes never prompts, so configure key auth and a known_hosts entry for the member, or fix the transport under hosts:"
	}
	if strings.Contains(combined, "connection refused") || strings.Contains(combined, "no route to host") ||
		strings.Contains(combined, "network is unreachable") || strings.Contains(combined, "connection timed out") ||
		strings.Contains(combined, "operation timed out") {
		return "ssh could not reach the member (connection refused / no route / timeout): check that sshd is running and reachable, and that the transport under hosts: names the right address and port"
	}
	if strings.Contains(combined, "permission denied") || strings.Contains(combined, "operation not permitted") ||
		strings.Contains(combined, "not permitted") {
		return "kernel route changes need CAP_NET_ADMIN (permission denied): run lxm as root (or with that capability), or declare a privileged transport for this member under hosts: (for example ssh://root@node)"
	}
	var execErr *exec.Error
	missingBinary := errors.As(err, &execErr) ||
		strings.Contains(combined, "executable file not found") ||
		strings.Contains(combined, "not found in $path") ||
		strings.Contains(combined, "command not found") ||
		strings.Contains(combined, "no such file or directory")
	if missingBinary && firstCommandWord(command) == "ip" {
		if member == "" || member == hostexec.LocalHost {
			return "the iproute2 package is not installed or 'ip' is not on PATH on this machine; install iproute2 (the ip command manages kernel routes)"
		}
		return "the iproute2 package is not installed or 'ip' is not on PATH on the remote member; install iproute2 there"
	}
	if strings.Contains(combined, "option \"-j\" is unknown") || strings.Contains(combined, "option '-j' is unknown") ||
		strings.Contains(combined, "unknown option \"-j\"") || strings.Contains(combined, "unknown option '-j'") {
		return "iproute2 on this host is too old to print JSON route tables: install a modern iproute2 build (with JSON output enabled), or route the member over a transport whose host has one"
	}
	if strings.Contains(combined, "exit status 255") {
		return "ssh transport failed before the remote command ran (exit 255): BatchMode ssh needs a usable key and a known_hosts entry for this member; check `ssh -o BatchMode=yes <target> true`"
	}
	if strings.Contains(combined, "rtnetlink answers") && strings.Contains(combined, "file exists") {
		return "a route for this destination already exists with the same FIB key; refresh the plan (the live state changed since it was computed) or set override: true after removing the conflicting route"
	}
	return ""
}

// firstCommandWord returns the program name of a rendered command line.
func firstCommandWord(command string) string {
	if fields := strings.Fields(command); len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// runnerErrorf builds a RunnerError; the caller supplies the rendered command.
func runnerErrorf(member, command, stderr string, err error) error {
	return &RunnerError{Member: member, Command: command, Stderr: strings.TrimSpace(stderr), Err: err}
}
