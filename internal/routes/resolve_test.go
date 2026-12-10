package routes

import (
	"errors"
	"strings"
	"testing"
)

func TestResolveTransports_Table(t *testing.T) {
	t.Parallel()
	base := ResolveOptions{
		Hosts:               map[string]string{"edge": "ssh://root@10.1.1.1"},
		OvsHosts:            map[string]string{"node2": "ssh://root@10.30.1.107"},
		LocalMember:         "lab",
		Clustered:           true,
		ClusteredKnown:      true,
		ClusterMembers:      []string{"lab", "node2", "edge"},
		ClusterMembersKnown: true,
		HasProvider:         true,
		ProviderIsLocal:     true,
		Hostname:            "workstation",
	}
	cases := []struct {
		name    string
		members []string
		opts    ResolveOptions
		want    map[string]string
		wantErr []string
	}{
		{
			name:    "explicit hosts wins",
			members: []string{"edge"},
			opts:    base,
			want:    map[string]string{"edge": "ssh://root@10.1.1.1"},
		},
		{
			name:    "local member name resolves local",
			members: []string{"lab"},
			opts:    base,
			want:    map[string]string{"lab": "local"},
		},
		{
			name:    "ovs.hosts fallback",
			members: []string{"node2"},
			opts:    base,
			want:    map[string]string{"node2": "ssh://root@10.30.1.107"},
		},
		{
			name:    "implicit ssh for a known cluster member",
			members: []string{"node3"},
			opts:    withClusterMembers(base, []string{"lab", "node2", "edge", "node3"}),
			want:    map[string]string{"node3": "ssh://node3"},
		},
		{
			name:    "unknown cluster member is an error",
			members: []string{"typo"},
			opts:    base,
			wantErr: []string{"not a member of the cluster", "declare its transport"},
		},
		{
			name:    "non-clustered provider requires explicit transport",
			members: []string{"node2"},
			opts: ResolveOptions{
				LocalMember: "lab", ClusteredKnown: true, HasProvider: true, ProviderIsLocal: true,
			},
			wantErr: []string{"not clustered", "declare its transport"},
		},
		{
			name:    "offline only resolves explicit transports",
			members: []string{"node2"},
			opts: ResolveOptions{
				Hosts:    map[string]string{},
				Hostname: "workstation",
			},
			wantErr: []string{"cannot decide whether host-route member", "connect to a provider"},
		},
		{
			name:    "remote endpoint local member name is untrusted",
			members: []string{"lab"},
			opts: ResolveOptions{
				LocalMember: "lab", Clustered: true, ClusteredKnown: true,
				ClusterMembers: []string{"lab", "node2"}, ClusterMembersKnown: true,
				HasProvider: true, ProviderIsLocal: false,
			},
			wantErr: []string{"provider endpoint is remote", "declare the transport under hosts:"},
		},
		{
			name:    "targeted provider local member name is untrusted",
			members: []string{"node2"},
			opts: ResolveOptions{
				LocalMember: "node2", Clustered: true, ClusteredKnown: true,
				ClusterMembers: []string{"lab", "node2"}, ClusterMembersKnown: true,
				HasProvider: true, ProviderIsLocal: true, ProviderTarget: "node2",
			},
			wantErr: []string{"targeted at \"node2\"", "declare the transport under hosts:"},
		},
		{
			name:    "remote endpoint with explicit hosts resolves the declared transport",
			members: []string{"lab"},
			opts: ResolveOptions{
				Hosts:       map[string]string{"lab": "ssh://root@10.30.1.149"},
				LocalMember: "lab",
				Clustered:   true, ClusteredKnown: true,
				ClusterMembers: []string{"lab", "node2"}, ClusterMembersKnown: true,
				HasProvider: true, ProviderIsLocal: false,
			},
			want: map[string]string{"lab": "ssh://root@10.30.1.149"},
		},
		{
			name:    "offline hostname fallback resolves local",
			members: []string{"workstation"},
			opts:    ResolveOptions{Hostname: "workstation"},
			want:    map[string]string{"workstation": "local"},
		},
		{
			// R2-P2 standalone-provider regression: a real standalone daemon has
			// no ServerName, so LocalMemberName is empty; a local Unix-socket,
			// untargeted, non-clustered provider makes the hostname unambiguous.
			name:    "standalone local provider resolves the hostname locally",
			members: []string{"workstation"},
			opts: ResolveOptions{
				HasProvider: true, ProviderIsLocal: true,
				Clustered: false, ClusteredKnown: true,
				Hostname: "workstation",
			},
			want: map[string]string{"workstation": "local"},
		},
		{
			name:    "standalone local provider still needs an explicit transport for another host",
			members: []string{"otherbox"},
			opts: ResolveOptions{
				HasProvider: true, ProviderIsLocal: true,
				Clustered: false, ClusteredKnown: true,
				Hostname: "workstation",
			},
			wantErr: []string{"not clustered", "declare its transport"},
		},
		{
			name:    "remote endpoint hostname does not resolve locally",
			members: []string{"workstation"},
			opts: ResolveOptions{
				HasProvider: true, ProviderIsLocal: false,
				Clustered: false, ClusteredKnown: true,
				Hostname: "workstation",
			},
			wantErr: []string{"not clustered", "declare its transport"},
		},
		{
			name:    "targeted local provider hostname does not resolve locally",
			members: []string{"workstation"},
			opts: ResolveOptions{
				HasProvider: true, ProviderIsLocal: true, ProviderTarget: "node2",
				Clustered: false, ClusteredKnown: true,
				Hostname: "workstation",
			},
			wantErr: []string{"not clustered", "declare its transport"},
		},
		{
			name:    "untrusted local member identity falls back to a declared ovs.hosts transport",
			members: []string{"lab"},
			opts: ResolveOptions{
				OvsHosts:    map[string]string{"lab": "ssh://root@10.30.1.149"},
				LocalMember: "lab",
				Clustered:   true, ClusteredKnown: true,
				ClusterMembers: []string{"lab", "node2"}, ClusterMembersKnown: true,
				HasProvider: true, ProviderIsLocal: false,
			},
			want: map[string]string{"lab": "ssh://root@10.30.1.149"},
		},
		{
			name:    "cluster state unknown is an error",
			members: []string{"node2"},
			opts:    ResolveOptions{HasProvider: true},
			wantErr: []string{"cluster state could not be read", "declare the transport"},
		},
		{
			name:    "conflicting hosts and ovs.hosts for one member",
			members: []string{"node2"},
			opts: withHosts(base, map[string]string{
				"edge":  "ssh://root@10.1.1.1",
				"node2": "ssh://root@10.30.1.200",
			}),
			wantErr: []string{"conflicting transports", "hosts:", "ovs.hosts:"},
		},
		{
			name:    "two members resolving to one transport",
			members: []string{"edge", "edge-alias"},
			opts: withHosts(base, map[string]string{
				"edge":       "ssh://root@10.1.1.1",
				"edge-alias": "ssh://root@10.1.1.1",
			}),
			wantErr: []string{"both resolve to transport", "distinct host"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveTransports(tc.members, tc.opts)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("expected an error, got %v", got)
				}
				var cfgErr *ConfigError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("error type = %T, want *ConfigError (%v)", err, err)
				}
				mustContain(t, err.Error(), tc.wantErr...)
				return
			}
			if err != nil {
				t.Fatalf("ResolveTransports: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("transports = %v, want %v", got, tc.want)
			}
			for member, want := range tc.want {
				if got[member] != want {
					t.Errorf("transport[%s] = %q, want %q", member, got[member], want)
				}
			}
		})
	}
}

func withClusterMembers(opts ResolveOptions, members []string) ResolveOptions {
	opts.ClusterMembers = members
	return opts
}

func withHosts(opts ResolveOptions, hosts map[string]string) ResolveOptions {
	opts.Hosts = hosts
	return opts
}

func TestResolveTransports_NoMembers(t *testing.T) {
	t.Parallel()
	got, err := ResolveTransports(nil, ResolveOptions{})
	if err != nil || got != nil {
		t.Errorf("empty members = %v, %v", got, err)
	}
}

func TestExitCodes(t *testing.T) {
	t.Parallel()
	var cfgErr error = &ConfigError{Err: errors.New("bad")}
	var runnerErr error = &RunnerError{Member: "lab", Command: "ip route add", Err: errors.New("exit status 2")}
	var exitCoder interface{ ExitCode() int }
	if !errors.As(cfgErr, &exitCoder) || exitCoder.ExitCode() != 3 {
		t.Errorf("ConfigError must map to exit 3, got %v", exitCoder)
	}
	if !errors.As(runnerErr, &exitCoder) || exitCoder.ExitCode() != 4 {
		t.Errorf("RunnerError must map to exit 4, got %v", exitCoder)
	}
}

func TestRunnerErrorHints(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		err     *RunnerError
		want    []string
		notWant []string
	}{
		{
			name: "permission denied",
			err: &RunnerError{Member: "node2", Command: "ip route add 10.0.0.0/24 via 10.0.0.1 proto 88",
				Stderr: "RTNETLINK answers: Operation not permitted", Err: errors.New("exit status 2")},
			want: []string{"CAP_NET_ADMIN", "root", "privileged transport", "hosts:"},
		},
		{
			name: "missing ip on local host",
			err: &RunnerError{Command: "ip -j route show proto 88",
				Err: errors.New(`exec: "ip": executable file not found in $PATH`)},
			want: []string{"iproute2", "this machine"},
		},
		{
			name: "missing ip on remote member",
			err: &RunnerError{Member: "node2", Command: "ip -j route show proto 88",
				Stderr: "bash: line 1: ip: command not found", Err: errors.New("exit status 127")},
			want: []string{"iproute2", "remote member"},
			notWant: []string{
				"this machine",
			},
		},
		{
			name: "ssh batch mode failure",
			err: &RunnerError{Member: "node2", Command: "ip route add 10.0.0.0/24 via 10.0.0.1 proto 88",
				Err: errors.New("ssh: connect to host node2 port 22: exit status 255")},
			want: []string{"exit 255", "BatchMode", "known_hosts"},
		},
		{
			name: "generic failure has no speculative hint",
			err: &RunnerError{Member: "lab", Command: "ip route add 10.0.0.0/24 via 10.0.0.1 proto 88",
				Stderr: "some other error", Err: errors.New("exit status 1")},
			notWant: []string{"hint:"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg := tc.err.Error()
			mustContain(t, msg, tc.want...)
			for _, notWant := range tc.notWant {
				if strings.Contains(msg, notWant) {
					t.Errorf("message must not contain %q:\n%s", notWant, msg)
				}
			}
		})
	}
}

// TestRunnerErrorHints_ConnectionVersusAuth covers P2-9: ssh connection failures
// (refused/no route/timeout) must not be reported as key/known_hosts auth
// problems, and auth failures keep the auth hint.
func TestRunnerErrorHints_ConnectionVersusAuth(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		err     *RunnerError
		want    []string
		notWant []string
	}{
		{
			name: "connection refused",
			err: &RunnerError{Member: "node2", Command: "ip -j route show proto 88",
				Err: errors.New("ssh: connect to host node2 port 22: Connection refused (exit status 255)")},
			want:    []string{"could not reach the member", "sshd", "hosts:"},
			notWant: []string{"known_hosts"},
		},
		{
			name: "no route to host",
			err: &RunnerError{Member: "node2", Command: "ip -j route show proto 88",
				Err: errors.New("ssh: connect to host 10.30.1.107 port 22: No route to host (exit status 255)")},
			want:    []string{"could not reach the member"},
			notWant: []string{"known_hosts"},
		},
		{
			name: "connection timed out",
			err: &RunnerError{Member: "node2", Command: "ip -j route show proto 88",
				Err: errors.New("ssh: connect to host 10.30.1.107 port 22: Connection timed out (exit status 255)")},
			want:    []string{"could not reach the member"},
			notWant: []string{"known_hosts"},
		},
		{
			name: "publickey auth failure",
			err: &RunnerError{Member: "node2", Command: "ip -j route show proto 88",
				Err: errors.New("root@node2: Permission denied (publickey). (exit status 255)")},
			want: []string{"could not authenticate non-interactively", "key auth"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg := tc.err.Error()
			mustContain(t, msg, tc.want...)
			for _, notWant := range tc.notWant {
				if strings.Contains(msg, notWant) {
					t.Errorf("message must not contain %q:\n%s", notWant, msg)
				}
			}
		})
	}
}

// TestResolveTransports_ExplicitLocalIdentity covers issue #51: a `local`
// transport is a machine, not a cluster identity. Declaring `hosts: {lab:
// local}` is only valid when lxm really runs on member "lab"; otherwise it
// silently observes/mutates the wrong FIB while reporting member "lab".
func TestResolveTransports_ExplicitLocalIdentity(t *testing.T) {
	t.Parallel()
	cluster := func() ResolveOptions {
		return ResolveOptions{
			Hosts:               map[string]string{"lab": "local"},
			LocalMember:         "lab",
			LocalMemberKnown:    true,
			Clustered:           true,
			ClusteredKnown:      true,
			ClusterMembers:      []string{"lab", "node2"},
			ClusterMembersKnown: true,
			HasProvider:         true,
			ProviderIsLocal:     true,
			Hostname:            "m710q",
		}
	}
	cases := []struct {
		name    string
		members []string
		opts    ResolveOptions
		want    map[string]string
		wantErr []string
	}{
		{
			name:    "matching local member resolves local",
			members: []string{"lab"},
			opts:    cluster(),
			want:    map[string]string{"lab": "local"},
		},
		{
			name:    "remote endpoint cannot claim a local member",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.ProviderIsLocal = false
				return o
			}(),
			wantErr: []string{`hosts: "lab" is declared local`, "remote provider endpoint", "declare lab: ssh://<address>"},
		},
		{
			name:    "targeted provider cannot claim a local member",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.ProviderTarget = "node2"
				return o
			}(),
			wantErr: []string{`hosts: "lab" is declared local`, "targeted at cluster member \"node2\"", "--target"},
		},
		{
			name:    "wrong machine is rejected with both identities",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.LocalMember = "node2"
				return o
			}(),
			wantErr: []string{`hosts: "lab" is declared local`, `this machine is cluster member "node2"`, "ssh://<address>"},
		},
		{
			name:    "unreadable cluster state cannot verify local",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.ClusteredKnown = false
				return o
			}(),
			wantErr: []string{`hosts: "lab" is declared local`, "cluster state could not be read"},
		},
		{
			name:    "unknown local member name cannot verify local",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.LocalMemberKnown = false
				o.LocalMember = ""
				return o
			}(),
			wantErr: []string{`hosts: "lab" is declared local`, "did not report this machine's cluster member name"},
		},
		{
			name:    "standalone local daemon is this machine",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.Clustered = false
				o.LocalMember = ""
				o.LocalMemberKnown = false
				return o
			}(),
			want: map[string]string{"lab": "local"},
		},
		{
			name:    "offline plan allows local (verification is deferred)",
			members: []string{"lab"},
			opts: ResolveOptions{
				Hosts: map[string]string{"lab": "local"},
			},
			want: map[string]string{"lab": "local"},
		},
		{
			name:    "ovs.hosts local is verified too",
			members: []string{"lab"},
			opts: func() ResolveOptions {
				o := cluster()
				o.Hosts = nil
				o.OvsHosts = map[string]string{"lab": "local"}
				o.ProviderIsLocal = false
				return o
			}(),
			wantErr: []string{`ovs.hosts: "lab" is declared local`, "remote provider endpoint"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTransports(tc.members, tc.opts)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("expected error containing %v, got transports %v", tc.wantErr, got)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not contain %q", err.Error(), want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for member, want := range tc.want {
				if got[member] != want {
					t.Errorf("transport[%q] = %q, want %q (all: %v)", member, got[member], want, got)
				}
			}
		})
	}
}
