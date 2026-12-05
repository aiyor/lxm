package ovs

import (
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// OpenFlow cookies are 64 bits. lxm owns the range whose top 16 bits equal the
// configured provider prefix; the low 32 bits are crc32(flow id). The 16 bits
// between them are reserved (always zero) so the layout stays:
//
//	0xPPPP 0000 IIIIIIII
//	 ^prefix ^reserved ^crc32(id)
//
// This is byte-for-byte the layout proven by the prototype (OVS-SPEC §4).
const (
	cookiePrefixShift = 48
	cookieIDBits      = 0xffffffff
)

// CookieFor compiles a declared flow id into its lxm-owned 64-bit OpenFlow
// cookie: (prefix << 48) | crc32_ieee(id).
func CookieFor(prefix uint16, id string) uint64 {
	return uint64(prefix)<<cookiePrefixShift | uint64(crc32.ChecksumIEEE([]byte(id)))
}

// CookieID returns the 32-bit crc32 component of an lxm cookie.
func CookieID(cookie uint64) uint32 { return uint32(cookie & cookieIDBits) }

// CookiePrefixOf returns the 16-bit provider tag of a cookie.
func CookiePrefixOf(cookie uint64) uint16 { return uint16(cookie >> cookiePrefixShift) }

// IsOurs reports whether cookie belongs to the lxm range with the given
// prefix. Cookie 0 (the datapath's implicit table-miss flow) is never ours.
func IsOurs(cookie uint64, prefix uint16) bool {
	return cookie != 0 && CookiePrefixOf(cookie) == prefix
}

// FormatCookie renders a cookie the way ovs-ofctl does: 0x followed by 16
// lower-case hex digits.
func FormatCookie(cookie uint64) string {
	return fmt.Sprintf("0x%016x", cookie)
}

// ParseCookiePrefix parses the manifest's ovs.cookie_prefix ("0x6c78" or
// "6c78") into its 16-bit numeric form. The empty string selects
// config.DefaultOvsCookiePrefix.
func ParseCookiePrefix(raw string) (uint16, error) {
	if strings.TrimSpace(raw) == "" {
		raw = config.DefaultOvsCookiePrefix
	}
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "0x")
	n, err := strconv.ParseUint(trimmed, 16, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid ovs cookie prefix %q: expected a non-zero 16-bit hex value such as 0x6c78", raw)
	}
	return uint16(n), nil
}
