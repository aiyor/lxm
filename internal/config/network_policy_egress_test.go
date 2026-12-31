package config

import (
	"strings"
	"testing"
)

func TestNormalizeEgressAllow(t *testing.T) {
	tests := []struct {
		name    string
		in      EgressAllowRule
		want    EgressAllowRule
		wantErr string
	}{
		{
			name: "canonicalizes cidr, protocol, ports",
			in:   EgressAllowRule{From: " workers ", Destination: "192.0.2.0/24", Protocol: " TCP ", Ports: []string{"443,3128", "443"}},
			want: EgressAllowRule{From: "workers", Destination: "192.0.2.0/24", Protocol: "tcp", Ports: []string{"443", "3128"}},
		},
		{
			name:    "bare address suggests /32",
			in:      EgressAllowRule{From: "g", Destination: "192.0.2.10"},
			wantErr: "must be a CIDR prefix, not a bare address",
		},
		{
			name: "protocol defaults to tcp",
			in:   EgressAllowRule{From: "g", Destination: "198.51.100.0/24"},
			want: EgressAllowRule{From: "g", Destination: "198.51.100.0/24", Protocol: "tcp"},
		},
		{
			name:    "wildcard rejected",
			in:      EgressAllowRule{From: "g", Destination: "0.0.0.0/0"},
			wantErr: "wildcard",
		},
		{
			name:    "decomposition trick rejected",
			in:      EgressAllowRule{From: "g", Destination: "128.0.0.0/1"},
			wantErr: "too broad",
		},
		{
			name:    "link-local metadata rejected",
			in:      EgressAllowRule{From: "g", Destination: "169.254.169.254/32"},
			wantErr: "cloud-metadata",
		},
		{
			name:    "malformed cidr rejected",
			in:      EgressAllowRule{From: "g", Destination: "192.0.2.999/32"},
			wantErr: "not a valid CIDR",
		},
		{
			name:    "ipv6 rejected",
			in:      EgressAllowRule{From: "g", Destination: "2001:db8::/32"},
			wantErr: "only IPv4",
		},
		{
			name:    "missing group",
			in:      EgressAllowRule{Destination: "192.0.2.0/24"},
			wantErr: "from is required",
		},
		{
			name:    "bad protocol",
			in:      EgressAllowRule{From: "g", Destination: "192.0.2.0/24", Protocol: "sctp"},
			wantErr: "protocol must be tcp or udp",
		},
		{
			name:    "bad port",
			in:      EgressAllowRule{From: "g", Destination: "192.0.2.0/24", Ports: []string{"abc"}},
			wantErr: "invalid port",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeEgressAllow([]EgressAllowRule{tc.in})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeEgressAllow: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("expected 1 rule, got %+v", got)
			}
			g := got[0]
			if g.From != tc.want.From || g.Destination != tc.want.Destination || g.Protocol != tc.want.Protocol ||
				strings.Join(g.Ports, ",") != strings.Join(tc.want.Ports, ",") {
				t.Fatalf("normalized = %+v, want %+v", g, tc.want)
			}
		})
	}
}

func TestNormalizeEgressAllow_RejectsDuplicates(t *testing.T) {
	_, err := NormalizeEgressAllow([]EgressAllowRule{
		{From: "g", Destination: "192.0.2.0/24", Protocol: "tcp", Ports: []string{"443"}},
		{From: "g", Destination: "192.0.2.0/24", Protocol: "TCP", Ports: []string{"443"}},
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate rule") {
		t.Fatalf("expected duplicate-rule error, got %v", err)
	}
}

func TestNormalizeEgressAllow_DeterministicOrder(t *testing.T) {
	a, err := NormalizeEgressAllow([]EgressAllowRule{
		{From: "b", Destination: "192.0.2.0/24"},
		{From: "a", Destination: "198.51.100.0/24"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a[0].From != "a" || a[1].From != "b" {
		t.Fatalf("expected deterministic From ordering, got %+v", a)
	}
}
