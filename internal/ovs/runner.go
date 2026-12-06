package ovs

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
)

// LocalHost is the reserved host key for the machine lxm runs on. An OVS
// bridge whose ovs.hosts member is empty also resolves to the local host
// (OVS-SPEC §8).
const LocalHost = "local"

// Runner executes one program with arguments on an OVS host. host is a key in
// ovs.hosts; the empty string and "local" both mean the local machine, and an
// ssh:// target is executed over ssh with BatchMode (never prompting).
//
// Everything the provider does to a datapath goes through a Runner, so no test
// needs a real OVS daemon: tests inject a scripted implementation.
type Runner interface {
	Run(ctx context.Context, host string, argv []string) (stdout string, stderr string, err error)
}

// NewRunner returns the production Runner. hosts maps an ovs.hosts key to
// either "local" or "ssh://[user@]host[:port]"; a bridge's member names the
// key. Unknown keys are a configuration error surfaced at execution time.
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
// login shell, so an argv element such as `targets=["10.0.0.5:2055"]` would
// reach ovs-vsctl with the quotes stripped (and any shell metacharacter in a
// declared name would be interpreted). The remote command is therefore rendered
// as one POSIX-shell-quoted string (OVS-SPEC §8.1). It is split out for direct
// unit testing without a network.
func (r *execRunner) command(host string, argv []string) (string, []string, error) {
	if len(argv) == 0 {
		return "", nil, fmt.Errorf("ovs: empty command")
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

// targetFor resolves an ovs.hosts key to a transport. local=true means run on
// this machine; otherwise dest/port describe the ssh destination.
func (r *execRunner) targetFor(host string) (local bool, dest string, port string, err error) {
	if host == "" || host == LocalHost {
		return true, "", "", nil
	}
	raw, ok := r.targets[host]
	if !ok {
		return false, "", "", fmt.Errorf("ovs host %q is not declared under ovs.hosts", host)
	}
	if raw == "" || raw == LocalHost || strings.HasPrefix(raw, "local") {
		return true, "", "", nil
	}
	u, parseErr := url.Parse(raw)
	if parseErr != nil || u.Scheme != "ssh" || u.Host == "" {
		return false, "", "", fmt.Errorf("ovs host %q: unsupported transport %q (expected 'local' or 'ssh://[user@]host[:port]')", host, raw)
	}
	dest = u.Hostname()
	if dest == "" {
		return false, "", "", fmt.Errorf("ovs host %q: ssh target %q has no host", host, raw)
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
// exists for Result.Commands and error messages, never for execution.
func CommandLine(argv []string) string { return strings.Join(argv, " ") }
