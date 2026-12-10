// Package hostexec is the shared host-execution transport for provider
// features that must run commands on the machine lxm runs on or on another
// fleet host over ssh (raw OVS, host routes). It is deliberately small: one
// Runner interface and one production implementation with a strict ssh
// contract.
//
// Security posture (shared by every caller):
//   - the transport is either local execution of an argv array (no shell) or
//     ssh with BatchMode=yes (never prompts for a password or host-key
//     confirmation) and ConnectTimeout=10;
//   - lxm never injects sudo: privilege is the operator's business (run lxm
//     privileged, or declare a transport whose user can run the command);
//   - the remote command is rendered as one POSIX-shell-quoted string, because
//     ssh joins its arguments and hands the result to the remote login shell.
package hostexec

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
)

// LocalHost is the reserved host key for the machine lxm runs on. A host key
// that is empty also resolves to the local host.
const LocalHost = "local"

// Runner executes one program with arguments on a fleet host. host is a key in
// the caller's transport map; the empty string and "local" both mean the local
// machine, and an ssh:// target is executed over ssh with BatchMode (never
// prompting).
//
// Everything a provider does to a host goes through a Runner, so no test needs
// a real daemon or a live remote: tests inject a scripted implementation.
type Runner interface {
	Run(ctx context.Context, host string, argv []string) (stdout string, stderr string, err error)
}

// NewRunner returns the production Runner. hosts maps a transport key to either
// "local" or "ssh://[user@]host[:port]". Unknown keys are a configuration
// error surfaced at execution time; callers should resolve every host before
// they run anything so an unresolved host never becomes a silent skip.
func NewRunner(hosts map[string]string) Runner {
	targets := make(map[string]string, len(hosts))
	for name, target := range hosts {
		targets[name] = strings.TrimSpace(target)
	}
	return &execRunner{targets: targets}
}

type execRunner struct {
	targets map[string]string
}

// Run implements Runner by executing argv locally or over ssh.
func (r *execRunner) Run(ctx context.Context, host string, argv []string) (string, string, error) {
	name, args, err := r.command(host, argv)
	if err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	return stdout.String(), stderr.String(), err
}

// command resolves the transport for host and returns the program and argv to
// execute. For ssh hosts the contract is exactly:
//
//	ssh -o BatchMode=yes -o ConnectTimeout=10 [-p PORT] [USER@]HOST -- SHELL-QUOTED-COMMAND
//
// The local host executes the argv array directly. An ssh invocation, however,
// joins its command arguments with spaces and hands the result to the remote
// login shell, so an argv element containing spaces, quotes or shell
// metacharacters would otherwise change meaning. The remote command is
// therefore rendered as one POSIX-shell-quoted string. It is split out for
// direct unit testing without a network.
func (r *execRunner) command(host string, argv []string) (string, []string, error) {
	if len(argv) == 0 {
		return "", nil, fmt.Errorf("hostexec: empty command")
	}
	local, dest, port, err := r.targetFor(host)
	if err != nil {
		return "", nil, err
	}
	if local {
		return argv[0], argv[1:], nil
	}
	sshArgs := make([]string, 0, 8)
	sshArgs = append(sshArgs, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10")
	if port != "" {
		sshArgs = append(sshArgs, "-p", port)
	}
	sshArgs = append(sshArgs, dest, "--", remoteCommand(argv))
	return "ssh", sshArgs, nil
}

// targetFor resolves a transport key to a transport. local=true means run on
// this machine; otherwise dest/port describe the ssh destination.
func (r *execRunner) targetFor(host string) (local bool, dest string, port string, err error) {
	if host == "" || host == LocalHost {
		return true, "", "", nil
	}
	raw, ok := r.targets[host]
	if !ok {
		return false, "", "", fmt.Errorf("host %q has no declared transport; declare it under hosts: or ovs.hosts", host)
	}
	if raw == LocalHost {
		return true, "", "", nil
	}
	u, parseErr := url.Parse(raw)
	if parseErr != nil || u.Scheme != "ssh" || u.Host == "" {
		return false, "", "", fmt.Errorf("host %q: unsupported transport %q (expected 'local' or 'ssh://[user@]host[:port]')", host, raw)
	}
	dest = u.Hostname()
	if dest == "" {
		return false, "", "", fmt.Errorf("host %q: ssh target %q has no host", host, raw)
	}
	if u.User != nil {
		if user := u.User.Username(); user != "" {
			dest = user + "@" + dest
		}
	}
	return false, dest, u.Port(), nil
}

// remoteCommand renders argv as one POSIX-shell-quoted command line for the
// remote login shell that sshd runs (see command). Single quotes preserve every
// character except the quote itself, which is spliced as '\”.
func remoteCommand(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// shellQuote quotes one argument for a POSIX shell.
func shellQuote(arg string) string {
	if arg == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// CommandLine renders argv as one diagnostic line. It is not shell-quoted; it
// exists for result records and error messages, never for execution.
func CommandLine(argv []string) string { return strings.Join(argv, " ") }
