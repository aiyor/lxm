package ovs

import (
	"errors"
	"fmt"
	"os/exec"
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
	stderr := strings.TrimSpace(e.Stderr)
	if stderr != "" {
		msg += ": " + stderr
	}
	if hint := ovsErrorHint(host, e.Command, stderr, e.Err); hint != "" {
		msg += "\n  hint: " + hint
	}
	return msg
}

// ovsErrorHint turns the two failures operators hit first — an unreadable OVS
// database socket and a missing OVS CLI binary — into actionable guidance
// instead of a raw daemon error (PR-review findings F1/F4). The binary name is
// derived from the failed command, because `ovs-vsctl`, `ovs-ofctl`,
// `ovs-dpctl` and `ovs-appctl` come from different packages and the status
// probe now runs more than one of them. It returns "" when it has nothing
// specific to add.
func ovsErrorHint(host, command, stderr string, err error) string {
	combined := strings.ToLower(stderr)
	if err != nil {
		combined += " " + strings.ToLower(err.Error())
	}
	if strings.Contains(combined, "permission denied") || strings.Contains(combined, "access denied") {
		return "the OVS database socket is not accessible to this user; run lxm with sufficient privileges (root, or a user in the group owning /var/run/openvswitch/db.sock), grant that access, or declare a privileged transport for this host in ovs.hosts (e.g. ssh://root@node)"
	}
	var execErr *exec.Error
	missingBinary := errors.As(err, &execErr) ||
		strings.Contains(combined, "executable file not found") ||
		strings.Contains(combined, "not found in $path") ||
		strings.Contains(combined, "command not found")
	if missingBinary {
		binary := firstCommandWord(command)
		packageName := "openvswitch-switch (ovs-vsctl, ovs-dpctl) and openvswitch-common (ovs-ofctl, ovs-appctl); the official packages install both"
		if host == "" || host == LocalHost {
			return binary + " is not installed or not on PATH on this machine (package: " + packageName + "); if this bridge runs on another node, set ovs.bridges[].member and declare that node under ovs.hosts"
		}
		return binary + " is not installed or not on PATH on the remote host; install " + packageName + " there"
	}
	return ""
}

// firstCommandWord returns the program name of a rendered command line, for
// hints that must name the missing binary. It returns "an OVS CLI binary" when
// the command line is empty.
func firstCommandWord(command string) string {
	if fields := strings.Fields(command); len(fields) > 0 {
		return fields[0]
	}
	return "an OVS CLI binary"
}

func (e *RunnerError) Unwrap() error { return e.Err }

// runnerErrorf builds a RunnerError; the caller supplies the rendered command.
func runnerErrorf(host, command string, stderr string, err error) error {
	return &RunnerError{Host: host, Command: command, Stderr: strings.TrimSpace(stderr), Err: err}
}
