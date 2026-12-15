package common

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"

	"github.com/aiyor/lxm/internal/provider"
)

// ExtractAddresses flattens daemon network state into a deterministic list of
// non-loopback instance addresses (issue #54). The interface name is the map
// key of the daemon's network table; the prefix length is derived from the
// netmask the daemon reports. Loopback interfaces and loopback addresses are
// omitted because they cannot be used to reach the instance.
func ExtractAddresses(networks map[string]provider.InstanceStateNetwork) []provider.InstanceAddress {
	if len(networks) == 0 {
		return nil
	}
	out := make([]provider.InstanceAddress, 0, len(networks))
	for _, iface := range sortedInterfaces(networks) {
		if isLoopbackInterface(iface) {
			continue
		}
		netState := networks[iface]
		for _, addr := range netState.Addresses {
			address := strings.TrimSpace(addr.Address)
			if address == "" {
				continue
			}
			family := strings.TrimSpace(addr.Family)
			if family == "" {
				if strings.Contains(address, ":") {
					family = "inet6"
				} else {
					family = "inet"
				}
			}
			if isLoopbackAddress(address) {
				continue
			}
			out = append(out, provider.InstanceAddress{
				Family:    family,
				Address:   address,
				Prefix:    PrefixLength(family, addr.Netmask),
				Interface: iface,
				Scope:     strings.TrimSpace(addr.Scope),
			})
		}
	}
	sortAddresses(out)
	return out
}

// ExtractIPv4 extracts the primary non-loopback IPv4 address from instance
// network state. It is the single-address convenience used by GetIP and the
// text status line; the result is deterministic (see PrimaryIPv4).
func ExtractIPv4(networks map[string]provider.InstanceStateNetwork) (string, error) {
	if ip := PrimaryIPv4(ExtractAddresses(networks)); ip != "" {
		return ip, nil
	}
	return "", fmt.Errorf("no global IPv4 address found")
}

// PrimaryIPv4 returns the address a single-value consumer (the text status line)
// should show: the first global IPv4 address in deterministic order, then the
// first IPv4 address of any scope. It returns "" when there is none.
func PrimaryIPv4(addresses []provider.InstanceAddress) string {
	for _, addr := range addresses {
		if addr.Family == "inet" && addr.Scope == "global" {
			return addr.Address
		}
	}
	for _, addr := range addresses {
		if addr.Family == "inet" {
			return addr.Address
		}
	}
	return ""
}

// PrefixLength converts a daemon netmask string ("255.255.255.0",
// "ffff:ffff:ffff:ffff::") into a prefix length. It returns 0 when the mask is
// empty, malformed or non-contiguous (the JSON field is omitted then).
func PrefixLength(family, netmask string) int {
	netmask = strings.TrimSpace(netmask)
	if netmask == "" {
		return 0
	}
	parsed := net.ParseIP(netmask)
	if parsed == nil {
		return 0
	}
	var mask net.IPMask
	expectedBits := 32
	if family == "inet6" {
		mask = net.IPMask(parsed.To16())
		expectedBits = 128
	} else {
		mask = net.IPMask(parsed.To4())
	}
	ones, bits := mask.Size()
	if ones < 0 || bits != expectedBits {
		return 0
	}
	return ones
}

// sortedInterfaces returns the daemon network map keys in deterministic order.
func sortedInterfaces(networks map[string]provider.InstanceStateNetwork) []string {
	interfaces := make([]string, 0, len(networks))
	for iface := range networks {
		interfaces = append(interfaces, iface)
	}
	sort.Strings(interfaces)
	return interfaces
}

// isLoopbackInterface reports whether the daemon interface is the loopback
// interface (including VLAN-style "lo:..." names).
func isLoopbackInterface(name string) bool {
	return name == "lo" || strings.HasPrefix(name, "lo:")
}

// isLoopbackAddress reports whether the textual address is a loopback address.
func isLoopbackAddress(address string) bool {
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// sortAddresses orders addresses deterministically: interface, family
// (inet before inet6), scope (global before site/link/host), then address.
func sortAddresses(addresses []provider.InstanceAddress) {
	sort.SliceStable(addresses, func(i, j int) bool {
		a, b := addresses[i], addresses[j]
		if a.Interface != b.Interface {
			return a.Interface < b.Interface
		}
		if familyRank(a.Family) != familyRank(b.Family) {
			return familyRank(a.Family) < familyRank(b.Family)
		}
		if scopeRank(a.Scope) != scopeRank(b.Scope) {
			return scopeRank(a.Scope) < scopeRank(b.Scope)
		}
		return a.Address < b.Address
	})
}

func familyRank(family string) int {
	if family == "inet" {
		return 0
	}
	if family == "inet6" {
		return 1
	}
	return 2
}

func scopeRank(scope string) int {
	switch scope {
	case "global":
		return 0
	case "site":
		return 1
	case "link":
		return 2
	case "host":
		return 3
	default:
		return 4
	}
}
