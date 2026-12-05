package ovs

import (
	"testing"
)

// Prototype-verified cookie values (OVS 3.7.1, 2026-12-04): the README records
// these exact cookies for these flow ids.
func TestCookieForMatchesPrototype(t *testing.T) {
	t.Parallel()
	const prefix uint16 = 0x6c78
	cases := []struct {
		id   string
		want uint64
	}{
		{"deny-ssh", 0x6c7800006da59c4b},
		{"default-normal", 0x6c780000bd23a2b5},
		{"drop-icmp", 0x6c780000ca9721b5},
		{"allow-rest", 0x6c7800006e64d470},
	}
	for _, tc := range cases {
		if got := CookieFor(prefix, tc.id); got != tc.want {
			t.Errorf("CookieFor(%q) = %s, want %s", tc.id, FormatCookie(got), FormatCookie(tc.want))
		}
	}
}

func TestCookieLayoutAndOwnership(t *testing.T) {
	t.Parallel()
	prefix, err := ParseCookiePrefix("0x6c78")
	if err != nil {
		t.Fatalf("ParseCookiePrefix: %v", err)
	}
	cookie := CookieFor(prefix, "deny-ssh")
	if CookiePrefixOf(cookie) != prefix {
		t.Errorf("CookiePrefixOf = %#x, want %#x", CookiePrefixOf(cookie), prefix)
	}
	if !IsOurs(cookie, prefix) {
		t.Error("IsOurs(cookie) = false, want true")
	}
	if IsOurs(0, prefix) {
		t.Error("IsOurs(cookie 0) = true; cookie 0 is the implicit table-miss flow")
	}
	if IsOurs(0xdeadbeef00000001, prefix) {
		t.Error("IsOurs(foreign cookie) = true, want false")
	}
	if got := FormatCookie(cookie); got != "0x6c7800006da59c4b" {
		t.Errorf("FormatCookie = %q, want 0x6c7800006da59c4b", got)
	}
}

func TestParseCookiePrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		want    uint16
		wantErr bool
	}{
		{"", 0x6c78, false}, // default
		{"0x6c78", 0x6c78, false},
		{"6c78", 0x6c78, false},
		{"0x0001", 0x0001, false},
		{"0xffff", 0xffff, false},
		{"0x0", 0, true},
		{"0x10000", 0, true},
		{"not-hex", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseCookiePrefix(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseCookiePrefix(%q) = %#x, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseCookiePrefix(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseCookiePrefix(%q) = %#x, want %#x", tc.in, got, tc.want)
		}
	}
}
