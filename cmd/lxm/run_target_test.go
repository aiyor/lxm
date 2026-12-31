package main

import (
	"errors"
	"io"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/remote"
)

func TestRunManifestTarget(t *testing.T) {
	dir := t.TempDir()
	path := writeSummaryManifest(t, dir, "demo.yaml", `name: demo
image: ubuntu:24.04
remote: lab
project: staging
provider: incus
target: node1
remotes:
  lab:
    address: https://lab.example.org:8443
    provider: incus
`)
	base := func() (provider.Driver, error) {
		return nil, errors.New("unexpected default connection")
	}
	for _, tc := range []struct {
		name, path                        string
		opts                              cmdOptions
		remote, project, provider, target string
	}{
		{"file", path, cmdOptions{}, "lab", "staging", "incus", "node1"},
		{"directory with overrides", dir, cmdOptions{remote: "other", project: "test", provider: "lxd", target: "node2"}, "other", "test", "lxd", "node2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := errors.New("stop before connecting")
			resolve := func(got remote.ResolveOptions) (provider.Driver, error) {
				if got.RemoteName != tc.remote || got.Project != tc.project ||
					string(got.Provider) != tc.provider || got.TargetNode != tc.target ||
					got.ManifestRemotes["lab"].Address != "https://lab.example.org:8443" {
					t.Errorf("unexpected resolver options: %+v", got)
				}
				return nil, stop
			}
			cmd := newRunCmd(&tc.opts, io.Discard, base, nil, resolve)
			err := cmd.RunE(cmd, []string{tc.path, "script.sh"})
			var exit *exitError
			if !errors.As(err, &exit) || exit.code != 4 || !errors.Is(exit.err, stop) {
				t.Fatalf("expected provider error, got %v", err)
			}
		})
	}
}

func TestRunConflictingManifestTargets(t *testing.T) {
	dir := t.TempDir()
	writeSummaryManifest(t, dir, "a.yaml", "name: a\nimage: ubuntu:24.04\nproject: first\n")
	writeSummaryManifest(t, dir, "b.yaml", "name: b\nimage: ubuntu:24.04\nproject: second\n")
	cmd := newRunCmd(&cmdOptions{}, io.Discard, func() (provider.Driver, error) {
		return nil, errors.New("unexpected default connection")
	}, nil, unexpectedResolve(t))
	err := cmd.RunE(cmd, []string{dir, "script.sh"})
	var exit *exitError
	if !errors.As(err, &exit) || exit.code != 3 || !isFleetConflict(exit.err) {
		t.Fatalf("expected a fleet conflict, got %v", err)
	}
}
