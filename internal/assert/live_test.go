package assert

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// ----------------------------------------------------------------------------
// FRR JSON fixtures (shapes emitted by FRR 8.x `vtysh … json`; the package must
// tolerate both the address-family envelope and the older flat shape).
// ----------------------------------------------------------------------------

const (
	frrSummaryEnvelopeJSON = `{
	  "ipv4Unicast": {
	    "routerId": "10.0.0.2",
	    "as": 65000,
	    "vrfId": 0,
	    "vrfName": "default",
	    "tableVersion": 7,
	    "peers": {
	      "10.0.0.4": {
	        "remoteAs": 65000,
	        "localAs": 65000,
	        "state": "Established",
	        "pfxRcd": 1
	      },
	      "10.0.0.3": {
	        "remoteAs": 65000,
	        "localAs": 65000,
	        "state": "Established",
	        "pfxRcd": 3
	      }
	    }
	  }
	}`

	frrSummaryFlatJSON = `{
	  "peers": {
	    "10.0.0.2": {"remoteAs": 65000, "state": "Established", "pfxRcd": "2"}
	  }
	}`

	frrBGPOriginatedJSON = `{
	  "prefix": "10.255.0.1/32",
	  "paths": [
	    {"valid": true, "bestpath": true, "installed": true,
	     "nexthops": [{"ip": "10.255.0.1", "reachable": true}]}
	  ]
	}`

	frrBGPLearnedJSON = `{
	  "prefix": "10.255.0.3/32",
	  "paths": [
	    {"valid": true, "bestpath": true, "installed": true,
	     "nexthops": [{"ip": "10.81.0.4", "reachable": true}]}
	  ]
	}`

	frrBGPUnusableJSON = `{
	  "prefix": "10.255.0.3/32",
	  "paths": [
	    {"valid": false, "inaccessible": true, "bestpath": true,
	     "nexthops": [{"ip": "10.81.0.4", "reachable": false}]}
	  ]
	}`

	frrBGPInstalledFalseJSON = `{
	  "prefix": "10.255.0.3/32",
	  "paths": [
	    {"valid": true, "bestpath": true, "installed": false,
	     "nexthops": [{"ip": "10.81.0.4", "reachable": true}]}
	  ]
	}`

	frrBGPMultiPathJSON = `{
	  "prefix": "10.255.0.3/32",
	  "paths": [
	    {"valid": true, "bestpath": true, "installed": true},
	    {"valid": true, "bestpath": false, "installed": false}
	  ]
	}`

	frrBGPMixedPathsJSON = `{
	  "prefix": "10.255.0.3/32",
	  "paths": [
	    {"valid": false, "bestpath": false},
	    {"valid": true, "bestpath": true, "installed": true}
	  ]
	}`

	frrRIBPrefixJSON = `{
	  "10.255.0.1/32": [
	    {"prefix": "10.255.0.1/32", "prefixLen": 32, "installed": true}
	  ]
	}`

	frrBGPRouteMapJSON = `{
	  "10.255.0.3/32": {
	    "paths": [
	      {"valid": true, "bestpath": true}
	    ]
	  }
	}`
)

// ----------------------------------------------------------------------------
// Helpers
// ----------------------------------------------------------------------------

// liveInstances builds the instance index Run resolves from/to against.
func liveInstances() map[string]*config.Config {
	return map[string]*config.Config{
		"rr-01": {Name: "rr-01", Networks: []config.NetworkConfig{
			{Name: "eth0", IPv4: "10.0.0.2", Parent: "transit"},
		}},
		"speaker-01": {Name: "speaker-01", Networks: []config.NetworkConfig{
			{Name: "eth0", IPv4: "10.0.0.3", Parent: "compute"},
		}},
	}
}

// execDriver returns a fake provider.Driver whose ExecInstance is served by
// handler, with the command flattened to a space-joined string.
func execDriver(t *testing.T, handler func(cmd string) (provider.ExecResult, error)) *fake.FakeDriver {
	t.Helper()
	driver := fake.New()
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		if uid != 0 {
			t.Errorf("ExecInstance uid = %d, want 0 (probes run as root)", uid)
		}
		if name == "" {
			t.Errorf("ExecInstance called with an empty instance name")
		}
		return handler(strings.Join(cmd, " "))
	}
	return driver
}

func runOneAssertion(t *testing.T, a config.AssertionConfig, handler func(cmd string) (provider.ExecResult, error)) plan.CheckResult {
	t.Helper()
	results := Run(context.Background(), execDriver(t, handler), []config.AssertionConfig{a}, liveInstances())
	if len(results) != 1 {
		t.Fatalf("Run returned %d results, want 1", len(results))
	}
	return results[0]
}

func requireStatus(t *testing.T, result plan.CheckResult, status string) {
	t.Helper()
	if result.Status != status {
		t.Fatalf("%s status = %q, want %q (message: %s)", result.Name, result.Status, status, result.Message)
	}
	if result.Kind != kindAssertion {
		t.Errorf("%s kind = %q, want %q", result.Name, result.Kind, kindAssertion)
	}
}

func requireMessage(t *testing.T, result plan.CheckResult, substring string) {
	t.Helper()
	if !strings.Contains(result.Message, substring) {
		t.Fatalf("%s message = %q, want substring %q", result.Name, result.Message, substring)
	}
}

// ----------------------------------------------------------------------------
// reachability
// ----------------------------------------------------------------------------

func TestRunReachabilityICMP(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "icmp", Type: config.AssertionReachability, From: "speaker-01", To: "10.0.0.4", Protocol: "icmp",
	}

	t.Run("ok", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			if !strings.HasPrefix(cmd, "ping -c 2 -W 9 10.0.0.4") {
				return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			return provider.ExecResult{ExitCode: 0, Stdout: "2 packets transmitted, 2 received"}, nil
		})
		requireStatus(t, result, plan.CheckOK)
		requireMessage(t, result, "ICMP reachable from speaker-01 to 10.0.0.4")
		if result.Severity != config.AssertionSeverityError {
			t.Errorf("Severity = %q, want %q", result.Severity, config.AssertionSeverityError)
		}
		if result.Failed() {
			t.Error("OK result must not report Failed()")
		}
	})

	t.Run("drift_skips_exec_transport_artifact", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{
				ExitCode: 1,
				Stdout:   "--- 10.208.0.250 ping statistics ---\n2 packets transmitted, 0 received, 100% packet loss\npipe 2\n",
			}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "2 packets transmitted, 0 received, 100% packet loss")
	})

	t.Run("drift_uses_last_output_line", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{
				ExitCode: 1,
				Stdout:   "PING 10.0.0.4 (10.0.0.4) 56(84) bytes of data.\n\n--- 10.0.0.4 ping statistics ---\n2 packets transmitted, 0 received, 100% packet loss",
			}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "2 packets transmitted, 0 received, 100% packet loss")
		if !result.Failed() {
			t.Error("error-severity drift must report Failed()")
		}
	})

	t.Run("skip_when_ping_missing", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 127, Stderr: "sh: 1: ping: not found"}, nil
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "ping is not available inside speaker-01")
		if result.Failed() {
			t.Error("skip must not report Failed()")
		}
	})

	t.Run("skip_when_exec_fails", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{}, errors.New("instance is stopped")
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "cannot exec inside speaker-01: instance is stopped")
	})

	t.Run("skip_when_provider_reports_binary_missing", func(t *testing.T) {
		// Incus surfaces a missing binary as an API error, not exit 127.
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{}, errors.New("Command not found")
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "ping is not available inside speaker-01")
	})

	t.Run("warn_severity_does_not_fail", func(t *testing.T) {
		assertion := assertion
		assertion.Severity = config.AssertionSeverityWarn
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 1, Stdout: "100% packet loss"}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		if result.Severity != config.AssertionSeverityWarn {
			t.Errorf("Severity = %q, want %q", result.Severity, config.AssertionSeverityWarn)
		}
		if result.Failed() {
			t.Error("warn-severity drift must not report Failed()")
		}
	})
}

func TestRunReachabilityTCP(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "tcp", Type: config.AssertionReachability, From: "speaker-01", To: "rr-01",
		Protocol: "tcp", Port: 179,
	}

	t.Run("ok_via_bash_dev_tcp", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			if !strings.Contains(cmd, "</dev/tcp/10.0.0.2/179") {
				return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			return provider.ExecResult{ExitCode: 0}, nil
		})
		requireStatus(t, result, plan.CheckOK)
		requireMessage(t, result, "TCP connect to 10.0.0.2:179 succeeded from speaker-01")
	})

	t.Run("falls_back_to_nc", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			switch {
			case strings.Contains(cmd, "bash"):
				return provider.ExecResult{ExitCode: 127, Stderr: "bash: not found"}, nil
			case strings.HasPrefix(cmd, "nc -z -w 9 10.0.0.2 179"):
				return provider.ExecResult{ExitCode: 0}, nil
			}
			return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
		})
		requireStatus(t, result, plan.CheckOK)
	})

	t.Run("skip_when_no_client_tool", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			if strings.Contains(cmd, "bash") || strings.HasPrefix(cmd, "nc ") || strings.HasPrefix(cmd, "timeout ") {
				return provider.ExecResult{ExitCode: 127, Stderr: "not found"}, nil
			}
			return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "neither bash nor nc is available inside speaker-01")
	})

	t.Run("drift_on_connection_refused", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 1, Stderr: "bash: connect: Connection refused"}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "Connection refused")
	})
}

// ----------------------------------------------------------------------------
// path-mtu
// ----------------------------------------------------------------------------

func TestRunPathMTU(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "mtu", Type: config.AssertionPathMTU, From: "rr-01", To: "speaker-01", MTU: 1500,
	}

	t.Run("ok", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			if !strings.HasPrefix(cmd, "ping -c 2 -W 9 -M do -s 1472 10.0.0.3") {
				return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			return provider.ExecResult{ExitCode: 0}, nil
		})
		requireStatus(t, result, plan.CheckOK)
		if result.Message != "MTU/payload end-to-end usable" {
			t.Errorf("message = %q, want the documented OK text", result.Message)
		}
	})

	t.Run("drift", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{
				ExitCode: 1,
				Stdout:   "ping: local error: message too long, mtu=1400\n2 packets transmitted, 0 received",
			}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "payload probe failed: path MTU is below the declared value (payload 1472 bytes)")
	})

	t.Run("skip_when_ping_missing", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 127, Stderr: "ping: not found"}, nil
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "ping is not available inside rr-01")
	})
}

// ----------------------------------------------------------------------------
// bgp-peer
// ----------------------------------------------------------------------------

func TestRunBGPPeer(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "peer", Type: config.AssertionBGPPeer, From: "rr-01", Peer: "10.0.0.3",
		RemoteAS: 65000, MinPrefixes: 2,
	}

	t.Run("ok_address_family_envelope", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			if cmd != "vtysh -c show bgp summary json" {
				return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			return provider.ExecResult{ExitCode: 0, Stdout: frrSummaryEnvelopeJSON}, nil
		})
		requireStatus(t, result, plan.CheckOK)
		requireMessage(t, result, "peer 10.0.0.3 Established (PfxRcd=3)")
	})

	t.Run("ok_flat_shape_numeric_string", func(t *testing.T) {
		flatAssertion := assertion
		flatAssertion.Peer = "10.0.0.2"
		result := runOneAssertion(t, flatAssertion, func(cmd string) (provider.ExecResult, error) {
			if cmd != "vtysh -c show bgp summary json" {
				return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			return provider.ExecResult{ExitCode: 0, Stdout: frrSummaryFlatJSON}, nil
		})
		requireStatus(t, result, plan.CheckOK)
		requireMessage(t, result, "peer 10.0.0.2 Established (PfxRcd=2)")
	})

	t.Run("ok_via_ipv4_unicast_fallback", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
			switch cmd {
			case "vtysh -c show bgp summary json":
				return provider.ExecResult{ExitCode: 1, Stderr: "failed to connect to any daemons"}, nil
			case "vtysh -c show bgp ipv4 unicast summary json":
				return provider.ExecResult{ExitCode: 0, Stdout: frrSummaryEnvelopeJSON}, nil
			}
			return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
		})
		requireStatus(t, result, plan.CheckOK)
	})

	t.Run("skip_when_vtysh_missing", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 127, Stderr: "vtysh: not found"}, nil
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "vtysh is not available inside rr-01")
	})

	t.Run("skip_when_provider_reports_vtysh_missing", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{}, errors.New("Command not found")
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "vtysh is not available inside rr-01")
	})

	t.Run("drift_when_daemon_unreachable", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 1, Stderr: "failed to connect to any daemons"}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "routing daemon not reachable inside rr-01 (is FRR running?): failed to connect to any daemons")
	})

	t.Run("drift_when_peer_absent", func(t *testing.T) {
		assertion := assertion
		assertion.Peer = "10.0.0.99"
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrSummaryFlatJSON}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "peer 10.0.0.99 not found in the BGP summary")
	})

	t.Run("drift_when_session_not_established", func(t *testing.T) {
		summary := `{"peers":{"10.0.0.3":{"remoteAs":65000,"state":"Active","pfxRcd":0}}}`
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: summary}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "peer 10.0.0.3 is Active (expected Established)")
	})

	t.Run("drift_when_prefix_count_too_low", func(t *testing.T) {
		summary := `{"peers":{"10.0.0.3":{"remoteAs":65000,"state":"Established","pfxRcd":1}}}`
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: summary}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "session Established but PfxRcd=1 (expected >= 2) — policy may be rejecting routes")
	})

	t.Run("skip_when_summary_unparsable", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: "BGP router identifier 10.0.0.2"}, nil
		})
		requireStatus(t, result, plan.CheckSkip)
		requireMessage(t, result, "cannot interpret the BGP summary JSON inside rr-01")
	})

	t.Run("drift_when_remote_as_mismatches", func(t *testing.T) {
		summary := `{"peers":{"10.0.0.3":{"remoteAs":65100,"state":"Established","pfxRcd":5}}}`
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: summary}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "remote AS is 65100 (expected 65000)")
	})
}

// ----------------------------------------------------------------------------
// bgp-originate
// ----------------------------------------------------------------------------

func TestRunBGPOriginate(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "originate", Type: config.AssertionBGPOriginate, From: "rr-01", Prefix: "10.255.0.1/32",
	}

	handler := func(rib, table provider.ExecResult) func(string) (provider.ExecResult, error) {
		return func(cmd string) (provider.ExecResult, error) {
			switch cmd {
			case "vtysh -c show ip route 10.255.0.1/32 json":
				return rib, nil
			case "vtysh -c show bgp ipv4 unicast 10.255.0.1/32 json":
				return table, nil
			}
			return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
		}
	}

	t.Run("ok", func(t *testing.T) {
		result := runOneAssertion(t, assertion, handler(
			provider.ExecResult{ExitCode: 0, Stdout: frrRIBPrefixJSON},
			provider.ExecResult{ExitCode: 0, Stdout: frrBGPOriginatedJSON},
		))
		requireStatus(t, result, plan.CheckOK)
	})

	t.Run("drift_when_absent_from_rib", func(t *testing.T) {
		result := runOneAssertion(t, assertion, handler(
			provider.ExecResult{ExitCode: 0, Stdout: "{}"},
			provider.ExecResult{ExitCode: 0, Stdout: frrBGPOriginatedJSON},
		))
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "declared for origination but absent from the local RIB — FRR only originates prefixes present in the RIB, so it will not be advertised")
	})

	t.Run("drift_when_absent_from_bgp_table", func(t *testing.T) {
		result := runOneAssertion(t, assertion, handler(
			provider.ExecResult{ExitCode: 0, Stdout: frrRIBPrefixJSON},
			provider.ExecResult{ExitCode: 0, Stdout: "{}"},
		))
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "present in RIB but not in the BGP table (network statement missing or not effective?)")
	})

	t.Run("skip_when_vtysh_missing", func(t *testing.T) {
		result := runOneAssertion(t, assertion, handler(
			provider.ExecResult{ExitCode: 127, Stderr: "vtysh: not found"},
			provider.ExecResult{},
		))
		requireStatus(t, result, plan.CheckSkip)
	})
}

// ----------------------------------------------------------------------------
// bgp-rib-failure
// ----------------------------------------------------------------------------

func TestRunBGPRIBFailure(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "rib", Type: config.AssertionBGPRIBFail, From: "rr-01", Prefix: "10.255.0.3/32",
	}

	t.Run("ok", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPLearnedJSON}, nil
		})
		requireStatus(t, result, plan.CheckOK)
	})

	t.Run("drift_when_route_absent", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: "{}"}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "no BGP route for 10.255.0.3/32 learned at rr-01")
	})

	t.Run("drift_when_best_path_invalid", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPUnusableJSON}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "route accepted into the BGP table but not usable: next-hop unreachable or RIB failure")
	})

	t.Run("drift_when_best_path_not_installed", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPInstalledFalseJSON}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "not usable")
	})

	t.Run("ok_when_non_best_path_is_invalid", func(t *testing.T) {
		// A rejected non-best path is normal (policy/loop prevention); only the
		// best path decides whether the route is usable.
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPMixedPathsJSON}, nil
		})
		requireStatus(t, result, plan.CheckOK)
	})

	t.Run("tolerates_prefix_map_shape", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPRouteMapJSON}, nil
		})
		requireStatus(t, result, plan.CheckOK)
	})

	t.Run("skip_when_output_unparsable", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: "BGP router identifier 10.0.0.2"}, nil
		})
		requireStatus(t, result, plan.CheckSkip)
	})
}

// ----------------------------------------------------------------------------
// path-diversity
// ----------------------------------------------------------------------------

func TestRunPathDiversity(t *testing.T) {
	assertion := config.AssertionConfig{
		Name: "diversity", Type: config.AssertionPathDiversity, From: "speaker-01",
		Prefix: "10.255.0.3/32", MinPaths: 2,
	}

	t.Run("ok", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPMultiPathJSON}, nil
		})
		requireStatus(t, result, plan.CheckOK)
		requireMessage(t, result, "2 path(s) available")
	})

	t.Run("drift_on_single_path", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: frrBGPLearnedJSON}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "only 1 path(s) available (expected >= 2); the topology cannot exercise path selection or a path was withdrawn")
	})

	t.Run("drift_when_route_absent", func(t *testing.T) {
		result := runOneAssertion(t, assertion, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: "{}"}, nil
		})
		requireStatus(t, result, plan.CheckDrift)
		requireMessage(t, result, "only 0 path(s) available")
	})
}

// ----------------------------------------------------------------------------
// Run preconditions and DaemonReachable
// ----------------------------------------------------------------------------

func TestRunSkipsUnresolvableAssertions(t *testing.T) {
	driver := execDriver(t, func(cmd string) (provider.ExecResult, error) {
		t.Fatalf("should not exec for an unresolved assertion (cmd %q)", cmd)
		return provider.ExecResult{}, nil
	})

	tests := []struct {
		name       string
		assertion  config.AssertionConfig
		wantReason string
	}{
		{
			name:       "literal from IP",
			assertion:  config.AssertionConfig{Name: "ip-from", Type: config.AssertionReachability, From: "10.0.0.2", To: "10.0.0.3"},
			wantReason: "from \"10.0.0.2\" is an IP address; from: must name an instance",
		},
		{
			name:       "unknown from instance",
			assertion:  config.AssertionConfig{Name: "ghost", Type: config.AssertionReachability, From: "ghost", To: "10.0.0.3"},
			wantReason: "from instance \"ghost\" is not a declared instance",
		},
		{
			name:       "missing from",
			assertion:  config.AssertionConfig{Name: "empty", Type: config.AssertionReachability, To: "10.0.0.3"},
			wantReason: "assertion declares no from: instance",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			results := Run(context.Background(), driver, []config.AssertionConfig{tc.assertion}, liveInstances())
			requireStatus(t, results[0], plan.CheckSkip)
			requireMessage(t, results[0], tc.wantReason)
		})
	}

	t.Run("nil driver", func(t *testing.T) {
		assertion := config.AssertionConfig{Name: "nil", Type: config.AssertionReachability, From: "rr-01", To: "10.0.0.3"}
		results := Run(context.Background(), nil, []config.AssertionConfig{assertion}, liveInstances())
		requireStatus(t, results[0], plan.CheckSkip)
		requireMessage(t, results[0], "no provider driver available")
	})

	t.Run("empty assertion list", func(t *testing.T) {
		results := Run(context.Background(), nil, nil, liveInstances())
		if results == nil || len(results) != 0 {
			t.Fatalf("Run(nil) = %#v, want empty non-nil slice", results)
		}
	})
}

func TestRunResolvesToInstanceAddress(t *testing.T) {
	// to: names an instance; the probe must target its declared IPv4.
	assertion := config.AssertionConfig{
		Name: "resolve", Type: config.AssertionReachability, From: "rr-01", To: "speaker-01", Protocol: "icmp",
	}
	var sawCommand string
	result := runOneAssertion(t, assertion, func(cmd string) (provider.ExecResult, error) {
		sawCommand = cmd
		return provider.ExecResult{ExitCode: 0}, nil
	})
	requireStatus(t, result, plan.CheckOK)
	if !strings.HasSuffix(sawCommand, " 10.0.0.3") {
		t.Errorf("probe command = %q, want it to target 10.0.0.3", sawCommand)
	}
}

func TestDaemonReachable(t *testing.T) {
	instance := "rr-01"
	t.Run("ok", func(t *testing.T) {
		driver := execDriver(t, func(cmd string) (provider.ExecResult, error) {
			if cmd != "vtysh -c show version" {
				return provider.ExecResult{}, fmt.Errorf("unexpected command %q", cmd)
			}
			return provider.ExecResult{ExitCode: 0, Stdout: "FRRouting 8.5"}, nil
		})
		result := DaemonReachable(context.Background(), driver, instance)
		if result.Status != plan.CheckOK {
			t.Fatalf("status = %q, want ok (message: %s)", result.Status, result.Message)
		}
	})

	t.Run("skip_when_vtysh_missing", func(t *testing.T) {
		driver := execDriver(t, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 127, Stderr: "not found"}, nil
		})
		result := DaemonReachable(context.Background(), driver, instance)
		if result.Status != plan.CheckSkip || !strings.Contains(result.Message, "vtysh is not available") {
			t.Fatalf("got %q / %q, want skip with vtysh reason", result.Status, result.Message)
		}
	})

	t.Run("drift_when_daemon_down", func(t *testing.T) {
		driver := execDriver(t, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 1, Stderr: "failed to connect to any daemons"}, nil
		})
		result := DaemonReachable(context.Background(), driver, instance)
		if result.Status != plan.CheckDrift || !strings.Contains(result.Message, "is FRR running?") {
			t.Fatalf("got %q / %q, want drift with FRR hint", result.Status, result.Message)
		}
	})

	t.Run("skip_when_provider_reports_vtysh_missing", func(t *testing.T) {
		driver := execDriver(t, func(string) (provider.ExecResult, error) {
			return provider.ExecResult{}, errors.New("Command not found")
		})
		result := DaemonReachable(context.Background(), driver, instance)
		if result.Status != plan.CheckSkip || !strings.Contains(result.Message, "vtysh is not available") {
			t.Fatalf("got %q / %q, want skip with vtysh reason", result.Status, result.Message)
		}
	})

	t.Run("nil driver", func(t *testing.T) {
		result := DaemonReachable(context.Background(), nil, instance)
		if result.Status != plan.CheckSkip {
			t.Fatalf("status = %q, want skip", result.Status)
		}
	})
}
