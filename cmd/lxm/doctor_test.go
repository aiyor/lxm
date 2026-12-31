package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// TestAppArmorStackingAffected pins the issue #73 gating matrix: only Incus
// 6.0.x on a Linux >= 7 kernel is affected; nothing else warns.
func TestAppArmorStackingAffected(t *testing.T) {
	cases := []struct {
		name   string
		facts  doctorFacts
		expect bool
	}{
		{"incus 6.0.5 kernel 7.0", doctorFacts{ProviderType: provider.ProviderTypeIncus, ServerVersion: "6.0.5", KernelVersion: "7.0.0-56-generic"}, true},
		{"incus 6.0.0 kernel 7.1", doctorFacts{ProviderType: provider.ProviderTypeIncus, ServerVersion: "v6.0.0", KernelVersion: "7.1.2"}, true},
		{"incus 6.1.0 kernel 7.0", doctorFacts{ProviderType: provider.ProviderTypeIncus, ServerVersion: "6.1.0", KernelVersion: "7.0.0"}, false},
		{"incus 7.3.0 kernel 7.0", doctorFacts{ProviderType: provider.ProviderTypeIncus, ServerVersion: "7.3.0", KernelVersion: "7.0.0"}, false},
		{"lxd 5.21 kernel 7.0", doctorFacts{ProviderType: provider.ProviderTypeLXD, ServerVersion: "5.21.11", KernelVersion: "7.0.0"}, false},
		{"incus 6.0.5 kernel 6.8", doctorFacts{ProviderType: provider.ProviderTypeIncus, ServerVersion: "6.0.5", KernelVersion: "6.8.0-45-generic"}, false},
		{"unparseable", doctorFacts{ProviderType: provider.ProviderTypeIncus, ServerVersion: "dev", KernelVersion: "7.0.0"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := appArmorStackingAffected(tc.facts)
			if got != tc.expect {
				t.Fatalf("appArmorStackingAffected(%+v) = %v, want %v", tc.facts, got, tc.expect)
			}
		})
	}
}

func TestAppArmorStackingAdvisory_Matrix(t *testing.T) {
	affected := doctorFacts{
		ProviderType: provider.ProviderTypeIncus, ServerVersion: "6.0.5",
		KernelVersion: "7.0.0-56-generic", AppArmorEnabled: true, AppArmorKnown: true, Local: true,
	}
	check, warning := appArmorStackingAdvisory(affected, 2)
	if !strings.HasPrefix(check, "[WARN]") {
		t.Fatalf("expected WARN for the affected combination, got %q", check)
	}
	for _, want := range []string{"raw.apparmor", "profile_name", "unconfined", "2 container manifest(s)"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("warning missing %q: %s", want, warning)
		}
	}

	// AppArmor disabled -> no warning (no false positive).
	disabled := affected
	disabled.AppArmorEnabled = false
	if check, _ := appArmorStackingAdvisory(disabled, 1); check != "" {
		t.Fatalf("AppArmor disabled must not warn, got %q", check)
	}

	// Remote endpoint: AppArmor state unknowable -> INFO, never WARN.
	remote := affected
	remote.Local = false
	remote.AppArmorKnown = false
	check, _ = appArmorStackingAdvisory(remote, 0)
	if !strings.HasPrefix(check, "[INFO]") {
		t.Fatalf("remote affected combination must be INFO, got %q", check)
	}

	// LXD -> nothing.
	lxd := affected
	lxd.ProviderType = provider.ProviderTypeLXD
	if check, _ := appArmorStackingAdvisory(lxd, 0); check != "" {
		t.Fatalf("LXD must not warn, got %q", check)
	}
}

// TestParseDoctorChecks pins the [STATUS] splitting used for checks[] JSON.
func TestParseDoctorChecks(t *testing.T) {
	got := parseDoctorChecks([]string{"[OK] socket reachable", "[WARN] group membership", "bare line"})
	if len(got) != 3 || got[0].Status != "OK" || got[0].Message != "socket reachable" ||
		got[1].Status != "WARN" || got[2].Status != "INFO" {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

// TestRun_DoctorJSONWithChecks pins the issue #73 machine interface: one
// document carrying checks[] and warnings[] (and the provider-aware label).
func TestRun_DoctorJSONWithChecks(t *testing.T) {
	driver := fake.New()
	driver.ProviderTypeVal = provider.ProviderTypeLXD
	driver.ServerVersionValue = "5.21.11"
	driver.KernelVersionValue = "7.0.0-56-generic"

	var stdout, stderr bytes.Buffer
	if code := run([]string{"doctor", "--skip-remote", ".", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("doctor returned %d: %s", code, stderr.String())
	}
	var doc struct {
		Command  string           `json:"command"`
		Checks   []map[string]any `json:"checks"`
		Warnings []string         `json:"warnings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("doctor JSON invalid: %v\n%s", err, stdout.String())
	}
	if doc.Command != "doctor" || len(doc.Checks) == 0 {
		t.Fatalf("expected doctor checks[] in JSON, got %+v", doc)
	}
}
