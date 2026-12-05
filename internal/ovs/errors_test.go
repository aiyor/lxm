package ovs

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// PR-review finding F1: an unreadable OVS database socket must produce an
// actionable hint, not just the raw daemon error.
func TestRunnerErrorPermissionHint(t *testing.T) {
	err := &RunnerError{
		Host:    "lab",
		Command: "ovs-vsctl list Bridge",
		Stderr:  `ovs-vsctl: unix:/var/run/openvswitch/db.sock: database connection failed (Permission denied)`,
		Err:     errors.New("exit status 1"),
	}
	msg := err.Error()
	for _, want := range []string{"Permission denied", "hint:", "sufficient privileges", "ovs.hosts"} {
		if !strings.Contains(msg, want) {
			t.Errorf("permission error message missing %q:\n%s", want, msg)
		}
	}
}

// PR-review finding F4: a bridge without member defaults to the local host; a
// missing binary must explain how to point the bridge at the node that runs OVS.
func TestRunnerErrorMissingBinaryHintLocal(t *testing.T) {
	err := &RunnerError{
		Command: "ovs-vsctl list Bridge",
		Err:     &exec.Error{Name: "ovs-vsctl", Err: exec.ErrNotFound},
	}
	msg := err.Error()
	for _, want := range []string{"hint:", "not installed or not on PATH on this machine", "ovs.bridges[].member", "ovs.hosts"} {
		if !strings.Contains(msg, want) {
			t.Errorf("local missing-binary message missing %q:\n%s", want, msg)
		}
	}
}

func TestRunnerErrorMissingBinaryHintRemote(t *testing.T) {
	err := &RunnerError{
		Host:    "node2",
		Command: "ovs-vsctl list Bridge",
		Stderr:  "bash: line 1: ovs-vsctl: command not found",
		Err:     errors.New("exit status 127"),
	}
	msg := err.Error()
	if !strings.Contains(msg, "on the remote host") {
		t.Errorf("remote missing-binary hint not specific to remote host:\n%s", msg)
	}
	if strings.Contains(msg, "ovs.bridges[].member") {
		t.Errorf("remote hint should not suggest member for this case:\n%s", msg)
	}
}

// A generic command failure gets no speculative hint.
func TestRunnerErrorNoHintForGenericFailure(t *testing.T) {
	err := &RunnerError{Host: "lab", Command: "ovs-ofctl add-flow br0 ...", Stderr: "syntax error", Err: errors.New("exit status 1")}
	if msg := err.Error(); strings.Contains(msg, "hint:") {
		t.Errorf("unexpected hint for a generic failure:\n%s", msg)
	}
}
