package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
)

// Doctor provider-awareness and the Incus/Linux-7 AppArmor stacking advisory
// (issue #73). The facts and host probes are package variables so the whole
// matrix is unit-testable without an affected host.

// doctorFacts is the provider/host evidence the AppArmor advisory needs.
type doctorFacts struct {
	ProviderType    provider.ProviderType
	ServerVersion   string
	KernelVersion   string
	AppArmorEnabled bool
	AppArmorKnown   bool
	Local           bool
}

// doctorLookupGroup / doctorCurrentUser are injectable for tests.
var (
	doctorLookupGroup = user.LookupGroup
	doctorCurrentUser = user.Current
	// doctorAppArmorEnabled probes the local host. known=false means the probe
	// could not determine the state (e.g. non-Linux host).
	doctorAppArmorEnabled = func() (enabled bool, known bool) {
		if data, err := os.ReadFile("/sys/module/apparmor/parameters/enabled"); err == nil {
			return strings.TrimSpace(string(data)) == "Y", true
		}
		if _, err := os.Stat("/sys/kernel/security/apparmor"); err == nil {
			return true, true
		}
		return false, false
	}
)

// doctorProviderName renders the provider for human-facing doctor lines.
func doctorProviderName(prov provider.ProviderType) string {
	switch prov {
	case provider.ProviderTypeIncus:
		return "Incus"
	case provider.ProviderTypeLXD:
		return "LXD"
	default:
		return "Provider"
	}
}

// parseMajorMinor extracts the leading major/minor components of a version
// string ("7.0.0-56-generic", "6.0.5", "v6.0.5"). ok=false when the string does
// not start with two numeric components.
func parseMajorMinor(version string) (major, minor int, ok bool) {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	major, minor, ok = 0, 0, false
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(parts[0], "%d", &major); err != nil {
		return 0, 0, false
	}
	// Strip any non-numeric suffix from the minor component ("0-56-generic").
	digits := ""
	for _, c := range parts[1] {
		if c < '0' || c > '9' {
			break
		}
		digits += string(c)
	}
	if digits == "" {
		return 0, 0, false
	}
	if _, err := fmt.Sscanf(digits, "%d", &minor); err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

// appArmorStackingAffected reports whether the provider/kernel pair falls in
// the affected window: Incus 6.0.x on a Linux >= 7 host. Version strings that
// cannot be parsed are treated as unaffected (no false positives).
func appArmorStackingAffected(facts doctorFacts) (affected bool, known bool) {
	if facts.ProviderType != provider.ProviderTypeIncus {
		return false, true
	}
	serverMajor, serverMinor, ok := parseMajorMinor(facts.ServerVersion)
	if !ok {
		return false, false
	}
	if serverMajor != 6 || serverMinor != 0 {
		return false, true
	}
	kernelMajor, _, ok := parseMajorMinor(facts.KernelVersion)
	if !ok {
		return false, false
	}
	if kernelMajor < 7 {
		return false, true
	}
	return true, true
}

// appArmorStackingAdvice is the operator-facing mitigation for the stacked
// peer labels. It is scoped to the container profile: signal(2) and ptrace(2)
// peer checks inside the container must name the stacked label.
const appArmorPeerRules = `config:
  raw.apparmor: "signal peer=@{profile_name}//&unconfined,\n    ptrace (read) peer=@{profile_name}//&unconfined,"`

// appArmorStackingAdvisory returns the check line and optional warning for the
// issue #73 advisory. A nil result means "nothing to report" (no false
// positives for LXD, old kernels, fixed Incus versions, or disabled AppArmor).
func appArmorStackingAdvisory(facts doctorFacts, containersWithoutRawApparmor int) (check string, warning string) {
	affected, known := appArmorStackingAffected(facts)
	if !affected {
		if !known && facts.ProviderType == provider.ProviderTypeIncus {
			return "[INFO] AppArmor container-profile compatibility (provider/kernel version unknown)", ""
		}
		return "", ""
	}
	if !facts.Local || !facts.AppArmorKnown {
		return "[INFO] Incus 6.0.x on Linux 7.0+ may need scoped raw.apparmor rules (AppArmor state cannot be verified on a remote endpoint)",
			"the connected Incus server reports version 6.0.x and kernel 7.0+; if AppArmor is enabled there, intra-container signal(2)/ptrace(2) peer checks can be denied (EACCES) with stacked labels (@{profile_name}//&unconfined) — verify on the server host and add scoped raw.apparmor rules where needed"
	}
	if !facts.AppArmorEnabled {
		return "", ""
	}
	check = "[WARN] Incus 6.0.x on Linux 7.0+ AppArmor label stacking"
	warning = "Incus 6.0.x with AppArmor enabled on Linux 7.0+ generates container profiles whose peer checks (signal, ptrace) do not match the kernel's stacked labels (@{profile_name}//&unconfined); " +
		"intra-container signals and same-UID /proc inspection can fail with EACCES. Add the scoped rules below to affected container manifests: " + appArmorPeerRules
	if containersWithoutRawApparmor > 0 {
		warning += fmt.Sprintf(" (%d container manifest(s) under the target directory declare no raw.apparmor)", containersWithoutRawApparmor)
	}
	return check, warning
}

// checkProviderGroup verifies the host group that grants daemon access for the
// resolved provider (issue #73): incus-admin on Incus, lxd on LXD.
func checkProviderGroup(prov provider.ProviderType, isLocal bool) (check string, warning string) {
	if !isLocal {
		return "[SKIP] Provider group membership (host-local check; this invocation targets a remote endpoint)", ""
	}
	var groupName string
	switch prov {
	case provider.ProviderTypeIncus:
		groupName = "incus-admin"
	case provider.ProviderTypeLXD:
		groupName = "lxd"
	default:
		return "[SKIP] Provider group membership (provider type unknown)", ""
	}
	currentUser, uErr := doctorCurrentUser()
	if uErr != nil {
		return "[SKIP] Unable to inspect current user group membership", ""
	}
	group, gErr := doctorLookupGroup(groupName)
	if gErr != nil {
		return fmt.Sprintf("[SKIP] Group %q not found on host system", groupName), ""
	}
	gids, _ := currentUser.GroupIds()
	for _, gid := range gids {
		if gid == group.Gid {
			return fmt.Sprintf("[OK] %s group membership", groupName), ""
		}
	}
	if currentUser.Uid == "0" {
		return fmt.Sprintf("[OK] %s group membership (running as root)", groupName), ""
	}
	return fmt.Sprintf("[WARN] %s group membership", groupName),
		fmt.Sprintf("User %s is not in %q group (gid %s)", currentUser.Username, groupName, group.Gid)
}

// countContainersWithoutRawApparmor counts selected container manifests under
// dir that do not declare config.raw.apparmor. Unreadable/unrelated files are
// ignored: doctor inspects, it does not validate.
func countContainersWithoutRawApparmor(dir string) int {
	files, err := discoverYAMLFiles(dir, true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return 0
	}
	count := 0
	for _, file := range files {
		conf, err := config.LoadConfig(file)
		if err != nil || conf == nil {
			continue
		}
		if conf.Status == "absent" {
			continue
		}
		if conf.Type != "" && conf.Type != "container" {
			continue
		}
		if strings.TrimSpace(conf.Config["raw.apparmor"]) == "" {
			count++
		}
	}
	return count
}

// parseDoctorChecks converts the "[STATUS] message" text lines into the
// additive JSON checks[] entries (issue #73).
func parseDoctorChecks(checks []string) []output.DoctorCheck {
	out := make([]output.DoctorCheck, 0, len(checks))
	for _, line := range checks {
		status, message, found := strings.Cut(line, "] ")
		if !found {
			out = append(out, output.DoctorCheck{Status: "INFO", Message: line})
			continue
		}
		out = append(out, output.DoctorCheck{
			Status:  strings.TrimPrefix(strings.TrimSpace(status), "["),
			Message: message,
		})
	}
	return out
}
