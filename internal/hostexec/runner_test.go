package hostexec

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestRunnerLocalAndSSHCommandConstruction(t *testing.T) {
	t.Parallel()
	runner := NewRunner(map[string]string{
		"lab":      "ssh://ops@lab.example:2222",
		"plain":    "ssh://lab.example",
		"localish": "localhost",
	})
	execRunner, ok := runner.(*execRunner)
	if !ok {
		t.Fatalf("NewRunner returned %T, want *execRunner", runner)
	}

	cases := []struct {
		name     string
		host     string
		argv     []string
		wantName string
		wantArgs []string
	}{
		{
			name:     "local empty key",
			host:     "",
			argv:     []string{"ovs-vsctl", "list-br"},
			wantName: "ovs-vsctl",
			wantArgs: []string{"list-br"},
		},
		{
			name:     "local reserved key",
			host:     LocalHost,
			argv:     []string{"ip", "-j", "addr"},
			wantName: "ip",
			wantArgs: []string{"-j", "addr"},
		},
		{
			name:     "ssh with user and port",
			host:     "lab",
			argv:     []string{"ovs-vsctl", "list-br"},
			wantName: "ssh",
			wantArgs: []string{
				"-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
				"-p", "2222", "ops@lab.example", "--", "'ovs-vsctl' 'list-br'",
			},
		},
		{
			name:     "ssh without user",
			host:     "plain",
			argv:     []string{"ovs-vsctl", "--version"},
			wantName: "ssh",
			wantArgs: []string{
				"-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
				"lab.example", "--", "'ovs-vsctl' '--version'",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, args, err := execRunner.command(tc.host, tc.argv)
			if err != nil {
				t.Fatalf("command: %v", err)
			}
			if name != tc.wantName {
				t.Errorf("program = %q, want %q", name, tc.wantName)
			}
			if strings.Join(args, " ") != strings.Join(tc.wantArgs, " ") {
				t.Errorf("args = %v, want %v", args, tc.wantArgs)
			}
		})
	}
}

// TestRunnerOnlyExactLocalTokenIsLocal pins P2-8: only the exact token "local"
// means the local machine. A value such as "localhost" or "localish" must not
// silently run privileged commands on the lxm host.
func TestRunnerOnlyExactLocalTokenIsLocal(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"localhost", "localish", "local.example"} {
		runner := NewRunner(map[string]string{"node2": target}).(*execRunner)
		_, _, err := runner.command("node2", []string{"ip", "route", "show"})
		if err == nil {
			t.Errorf("target %q must not be treated as the local host", target)
			continue
		}
		if !strings.Contains(err.Error(), "unsupported transport") {
			t.Errorf("target %q error = %v", target, err)
		}
	}
}

func TestRunnerUnknownHost(t *testing.T) {
	t.Parallel()
	runner := NewRunner(nil).(*execRunner)
	if _, _, err := runner.command("missing", []string{"true"}); err == nil {
		t.Fatal("command succeeded for an undeclared host")
	}
}

func TestRunnerLocalExecution(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("echo"); err != nil {
		t.Skip("echo not available on this host")
	}
	stdout, stderr, err := NewRunner(nil).Run(context.Background(), "", []string{"echo", "lxm-ovs"})
	if err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, stderr)
	}
	if strings.TrimSpace(stdout) != "lxm-ovs" {
		t.Errorf("stdout = %q, want lxm-ovs", stdout)
	}
}

// TestRemoteCommandSurvivesRemoteShell is the regression test for the ssh half
// of issue #41's NetFlow/sFlow defect: ssh joins its command arguments and runs
// the result through the remote login shell, which used to strip the quotes
// around a set-of-strings argument. remoteCommand must round-trip arbitrary
// argv elements through `sh -c` unchanged.
func TestRemoteCommandSurvivesRemoteShell(t *testing.T) {
	t.Parallel()
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available on this host")
	}
	argv := []string{"printf", "[%s]\n", "10.0.0.5:2055", `targets=["a:1","b:2"]`, "it's a $HOME; test"}
	remote := remoteCommand(argv)
	cmd := exec.CommandContext(t.Context(), shell, "-c", remote)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh -c %q: %v", remote, err)
	}
	var want strings.Builder
	for _, arg := range argv[2:] {
		want.WriteString("[" + arg + "]\n")
	}
	if string(out) != want.String() {
		t.Errorf("remote command round-trip = %q, want %q", out, want.String())
	}
}

// TestRemoteCommandQuotesSSHArgv pins the exact ssh command for an argument
// that contains the double quotes used by OVS set-of-strings values.
func TestRemoteCommandQuotesSSHArgv(t *testing.T) {
	t.Parallel()
	runner := NewRunner(map[string]string{"lab": "ssh://ops@lab.example"}).(*execRunner)
	_, args, err := runner.command("lab", []string{"ovs-vsctl", "--id=@nf", "create", "NetFlow", `targets=["10.0.0.5:2055"]`})
	if err != nil {
		t.Fatalf("command: %v", err)
	}
	if got, want := args[len(args)-1], `'ovs-vsctl' '--id=@nf' 'create' 'NetFlow' 'targets=["10.0.0.5:2055"]'`; got != want {
		t.Errorf("remote command = %q, want %q", got, want)
	}
}

// TestShellQuoteEmptyArgument pins that an empty argv element survives the ssh
// transport: dropping it from the remote command would silently change the
// meaning of the command line.
func TestShellQuoteEmptyArgument(t *testing.T) {
	t.Parallel()
	if got := shellQuote(""); got != "''" {
		t.Errorf("shellQuote(\"\") = %q, want \"''\"", got)
	}
	if got, want := remoteCommand([]string{"ovs-vsctl", "", "list"}), "'ovs-vsctl' '' 'list'"; got != want {
		t.Errorf("remoteCommand with an empty element = %q, want %q", got, want)
	}
}

// TestRunnerUnknownHostMessage pins the neutral wording of the transport
// error: the host-routes provider shares this Runner, so the message must not
// claim the host is declared under an OVS-specific map only.
func TestRunnerUnknownHostMessage(t *testing.T) {
	t.Parallel()
	runner := NewRunner(nil).(*execRunner)
	_, _, err := runner.command("missing", []string{"true"})
	if err == nil {
		t.Fatal("command succeeded for an undeclared host")
	}
	for _, want := range []string{`"missing"`, "no declared transport", "hosts:", "ovs.hosts"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unknown-host error missing %q: %v", want, err)
		}
	}
}

func TestRunnerUnsupportedTransport(t *testing.T) {
	t.Parallel()
	runner := NewRunner(map[string]string{"web": "http://example"}).(*execRunner)
	_, _, err := runner.command("web", []string{"true"})
	if err == nil {
		t.Fatal("command succeeded for an unsupported transport")
	}
	if !strings.Contains(err.Error(), "unsupported transport") || !strings.Contains(err.Error(), "ssh://[user@]host[:port]") {
		t.Errorf("unsupported-transport error = %v", err)
	}
}
