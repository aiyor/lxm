package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// multiAddressFake returns a fake instance with an IPv4 management address and
// an IPv6 link-local address on another interface (issue #54).
func multiAddressFake(t *testing.T) *fake.FakeDriver {
	t.Helper()
	driver := fake.New()
	driver.Instances["multi"] = &provider.Instance{
		Name:       "multi",
		Type:       provider.InstanceTypeContainer,
		Status:     "Running",
		StatusCode: 103,
		Config:     map[string]string{"user.lxm.managed": "true"},
		State: &provider.InstanceState{
			Status:     "Running",
			StatusCode: 103,
			Network: map[string]provider.InstanceStateNetwork{
				"lo": {
					Addresses: []provider.InstanceStateNetworkAddress{
						{Family: "inet", Address: "127.0.0.1", Scope: "host"},
					},
				},
				"eth0": {
					Addresses: []provider.InstanceStateNetworkAddress{
						{Family: "inet", Address: "10.0.0.5", Netmask: "24", Scope: "global"},
					},
				},
				"eth1": {
					Addresses: []provider.InstanceStateNetworkAddress{
						{Family: "inet6", Address: "fe80::1", Netmask: "64", Scope: "link"},
					},
				},
			},
		},
	}
	return driver
}

func findResult(t *testing.T, env output.Envelope, name string) output.ResultItem {
	t.Helper()
	for _, result := range env.Results {
		if result.Container == name {
			return result
		}
	}
	t.Fatalf("result for %q not found in %+v", name, env.Results)
	return output.ResultItem{}
}

func TestRun_ListJSON_Addresses(t *testing.T) {
	driver := multiAddressFake(t)
	var stdout, stderr bytes.Buffer
	code := run([]string{"list", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("list returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	result := findResult(t, env, "multi")
	if len(result.Addresses) != 2 {
		t.Fatalf("addresses = %+v, want 2 non-loopback", result.Addresses)
	}
	first, second := result.Addresses[0], result.Addresses[1]
	if first.Interface != "eth0" || first.Address != "10.0.0.5" || first.Prefix != 24 || first.Family != "inet" || first.Scope != "global" {
		t.Errorf("first address = %+v", first)
	}
	if second.Interface != "eth1" || second.Address != "fe80::1" || second.Prefix != 64 || second.Family != "inet6" || second.Scope != "link" {
		t.Errorf("second address = %+v", second)
	}
}

func TestRun_List_TextStillShowsIPv4(t *testing.T) {
	driver := multiAddressFake(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"list"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("list returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "10.0.0.5") {
		t.Errorf("text list missing IPv4 address:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), "fe80::1") {
		t.Errorf("text list should keep the IPv4-only IP column:\n%s", stdout.String())
	}
}

func TestRun_Status_Addresses(t *testing.T) {
	driver := multiAddressFake(t)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"status", "multi", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("status returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	result := findResult(t, env, "multi")
	if len(result.Addresses) != 2 || result.Addresses[1].Address != "fe80::1" {
		t.Fatalf("status addresses = %+v", result.Addresses)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"status", "multi"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("text status returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "IP Address:") || !strings.Contains(stdout.String(), "10.0.0.5") {
		t.Errorf("status text missing primary IPv4:\n%s", stdout.String())
	}
}

func TestRun_ListJSON_NoAddressesOmitted(t *testing.T) {
	driver := fake.New()
	driver.Instances["noaddr"] = &provider.Instance{
		Name:       "noaddr",
		Status:     "Stopped",
		StatusCode: 102,
		State: &provider.InstanceState{
			Network: map[string]provider.InstanceStateNetwork{
				"lo": {Addresses: []provider.InstanceStateNetworkAddress{{Family: "inet", Address: "127.0.0.1"}}},
			},
		},
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"list", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("list returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	result := findResult(t, env, "noaddr")
	if len(result.Addresses) != 0 {
		t.Errorf("expected omitted/empty addresses, got %+v", result.Addresses)
	}
	if strings.Contains(stdout.String(), `"addresses"`) {
		t.Errorf("empty addresses must be omitted from JSON:\n%s", stdout.String())
	}
}

func TestRun_Status_AddressReadFailureWarns(t *testing.T) {
	driver := multiAddressFake(t)
	driver.GetInstanceAddressesFunc = func(name string) ([]provider.InstanceAddress, error) {
		return nil, errors.New("state endpoint unavailable")
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"status", "multi", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("status returned %d, want 0: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if len(env.Warnings) == 0 || !strings.Contains(env.Warnings[0], "could not read instance addresses") {
		t.Errorf("warnings = %v", env.Warnings)
	}
	result := findResult(t, env, "multi")
	if len(result.Addresses) != 0 {
		t.Errorf("addresses should be empty after a state read failure: %+v", result.Addresses)
	}
	if strings.Contains(stdout.String(), `"steps": null`) {
		t.Errorf("status warning must not fabricate a plan with null steps:\n%s", stdout.String())
	}
}
