package assert

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

// ----------------------------------------------------------------------------
// Live probes (ROUTING-SPEC §5, issues #27–#32).
//
// Every probe runs *inside* the declared instance through the provider exec
// API, as root, so lxm needs no agent or daemon access on the provider host.
// FRR probes speak `vtysh … json`; payload probes use ping with DF. A probe
// that cannot run (missing binary, instance unreachable, unparsable output) is
// reported as skip with the reason — never as a pass. A failed probe is drift
// whose Severity is the assertion's declared severity.
// ----------------------------------------------------------------------------

// Run executes the declared live assertions. Results preserve the input order
// so output is deterministic for a deterministic manifest set. A check that
// cannot run is a skip with a reason; Run never returns an error.
func Run(ctx context.Context, driver provider.Driver, assertions []config.AssertionConfig, instances map[string]*config.Config) []plan.CheckResult {
	out := make([]plan.CheckResult, 0, len(assertions))
	for _, a := range assertions {
		out = append(out, runOne(ctx, driver, a, instances))
	}
	return out
}

// DaemonReachable is the preflight used by verify to decide whether the live
// BGP probes are meaningful at all: it runs `vtysh -c "show version"` inside
// the instance. Missing vtysh is a skip (FRR prerequisites are absent), a
// non-zero vtysh is drift (the daemon is not running).
func DaemonReachable(ctx context.Context, driver provider.Driver, instance string) plan.CheckResult {
	result := plan.CheckResult{Name: "routing/daemon", Kind: kindRouting}
	if driver == nil {
		result.Status = plan.CheckSkip
		result.Message = "no provider driver available"
		return result
	}
	res, err := driver.ExecInstance(ctx, instance, []string{"vtysh", "-c", "show version"}, 0, nil)
	switch {
	case isMissingCommandError(err), err == nil && isMissingCommand(res):
		result.Status = plan.CheckSkip
		result.Message = fmt.Sprintf("vtysh is not available inside %s (install FRR in the image)", instance)
	case err != nil:
		result.Status = plan.CheckSkip
		result.Message = fmt.Sprintf("cannot exec inside %s: %v", instance, err)
	case res.ExitCode != 0:
		result.Status = plan.CheckDrift
		result.Message = fmt.Sprintf("routing daemon not reachable inside %s (is FRR running?): %s", instance, lastOutputLine(res))
	default:
		result.Status = plan.CheckOK
		result.Message = fmt.Sprintf("routing daemon reachable inside %s", instance)
	}
	return result
}

// isBGPAssertion reports whether the assertion type probes FRR state, in which
// case ValidateAssertion allows the instance to be given in to: as a shorthand.
func isBGPAssertion(assertionType string) bool {
	switch assertionType {
	case config.AssertionBGPPeer, config.AssertionBGPOriginate, config.AssertionBGPRIBFail, config.AssertionPathDiversity:
		return true
	}
	return false
}

// runOne resolves one assertion and dispatches the matching probe.
func runOne(ctx context.Context, driver provider.Driver, a config.AssertionConfig, instances map[string]*config.Config) plan.CheckResult {
	// bgp-* assertions put the target instance in from: (or to: as the
	// shorthand) — see config.ValidateAssertion.
	instance := a.From
	if instance == "" && isBGPAssertion(a.Type) {
		instance = a.To
	}
	switch {
	case instance == "":
		return liveResult(a, plan.CheckSkip, "assertion declares no from: instance")
	case net.ParseIP(instance) != nil:
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("from %q is an IP address; from: must name an instance", instance))
	}
	if _, ok := instances[instance]; !ok {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("from instance %q is not a declared instance", instance))
	}
	if driver == nil {
		return liveResult(a, plan.CheckSkip, "no provider driver available")
	}

	probeCtx, cancel := context.WithTimeout(ctx, a.EffectiveTimeout())
	defer cancel()
	p := &probe{ctx: probeCtx, driver: driver, instance: instance}

	switch a.Type {
	case config.AssertionReachability:
		target, err := config.ResolveAssertionTarget(a.To, instances)
		if err != nil {
			return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot resolve target %q: %v", a.To, err))
		}
		return p.reachability(a, target)
	case config.AssertionPathMTU:
		target, err := config.ResolveAssertionTarget(a.To, instances)
		if err != nil {
			return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot resolve target %q: %v", a.To, err))
		}
		return p.pathMTU(a, target)
	case config.AssertionBGPPeer:
		return p.bgpPeer(a)
	case config.AssertionBGPOriginate:
		return p.bgpOriginate(a)
	case config.AssertionBGPRIBFail:
		return p.bgpRIBFailure(a)
	case config.AssertionPathDiversity:
		return p.pathDiversity(a)
	default:
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("unknown assertion type %q", a.Type))
	}
}

// liveResult builds a live check result with the assertion's declared severity
// ("error" unless severity: warn was set, so callers fail the command only on
// error-severity drift).
func liveResult(a config.AssertionConfig, status, message string) plan.CheckResult {
	return plan.CheckResult{
		Name:     "assertion/" + a.Name,
		Kind:     kindAssertion,
		Status:   status,
		Message:  message,
		Severity: a.EffectiveSeverity(),
	}
}

// probe binds one live check to its execution context and instance.
type probe struct {
	ctx      context.Context
	driver   provider.Driver
	instance string
}

// exec runs a command as root inside the probe's instance.
func (p *probe) exec(cmd []string) (provider.ExecResult, error) {
	return p.driver.ExecInstance(p.ctx, p.instance, cmd, 0, nil)
}

// vtysh runs one vtysh command and returns its raw result.
func (p *probe) vtysh(command string) (provider.ExecResult, error) {
	return p.exec([]string{"vtysh", "-c", command})
}

// vtyshJSON runs one vtysh JSON command and maps the "cannot run" outcomes onto
// a skip/drift result. A nil verdict means stdout is usable.
func (p *probe) vtyshJSON(a config.AssertionConfig, command string) (string, *plan.CheckResult) {
	res, err := p.vtysh(command)
	if err != nil {
		if isMissingCommandError(err) {
			skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("vtysh is not available inside %s (install FRR in the image)", p.instance))
			return "", &skip
		}
		skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot exec inside %s: %v", p.instance, err))
		return "", &skip
	}
	if isMissingCommand(res) {
		skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("vtysh is not available inside %s (install FRR in the image)", p.instance))
		return "", &skip
	}
	if res.ExitCode != 0 {
		drift := liveResult(a, plan.CheckDrift, fmt.Sprintf(
			"routing daemon not reachable inside %s (is FRR running?): %s", p.instance, lastOutputLine(res)))
		return "", &drift
	}
	return res.Stdout, nil
}

// ----------------------------------------------------------------------------
// reachability
// ----------------------------------------------------------------------------

func (p *probe) reachability(a config.AssertionConfig, target string) plan.CheckResult {
	if a.Protocol == "tcp" {
		return p.reachabilityTCP(a, target)
	}
	res, err := p.exec(pingArgs(a, target, nil))
	if err != nil {
		if isMissingCommandError(err) {
			return liveResult(a, plan.CheckSkip, fmt.Sprintf("ping is not available inside %s (install iputils-ping)", p.instance))
		}
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot exec inside %s: %v", p.instance, err))
	}
	if isMissingCommand(res) {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("ping is not available inside %s (install iputils-ping)", p.instance))
	}
	if res.ExitCode == 0 {
		return liveResult(a, plan.CheckOK, fmt.Sprintf("ICMP reachable from %s to %s", p.instance, target))
	}
	return liveResult(a, plan.CheckDrift, lastOutputLine(res))
}

// reachabilityTCP probes a TCP port with bash's /dev/tcp (falling back to nc).
// Tool absence is a skip: the image does not ship a way to probe.
func (p *probe) reachabilityTCP(a config.AssertionConfig, target string) plan.CheckResult {
	connect := fmt.Sprintf("</dev/tcp/%s/%d", target, a.Port)
	secs := strconv.Itoa(probeTimeoutSeconds(a.EffectiveTimeout()))

	attempt := func(cmd []string) (provider.ExecResult, error, bool) {
		res, err := p.exec(cmd)
		if err != nil {
			// Some providers surface ENOENT as an API error; treat it as the
			// tool being absent so the fallback chain advances.
			return res, err, isMissingCommandError(err)
		}
		if isMissingCommand(res) {
			return res, nil, true
		}
		return res, nil, false
	}

	// Preferred: bounded bash /dev/tcp. The timeout binary may be absent while
	// bash is present, so retry bash directly (the probe context still bounds
	// the execution).
	res, err, missing := attempt([]string{"timeout", secs, "bash", "-c", connect})
	if err == nil && !missing {
		return tcpVerdict(p.instance, a, target, res)
	}
	res, err, missing = attempt([]string{"bash", "-c", connect})
	if err == nil && !missing {
		return tcpVerdict(p.instance, a, target, res)
	}

	res, err, missing = attempt([]string{"nc", "-z", "-w", secs, target, strconv.Itoa(a.Port)})
	switch {
	case err != nil && !missing:
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot exec inside %s: %v", p.instance, err))
	case missing:
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("neither bash nor nc is available inside %s for TCP probes", p.instance))
	}
	return tcpVerdict(p.instance, a, target, res)
}

func tcpVerdict(instance string, a config.AssertionConfig, target string, res provider.ExecResult) plan.CheckResult {
	if res.ExitCode == 0 {
		return liveResult(a, plan.CheckOK, fmt.Sprintf("TCP connect to %s:%d succeeded from %s", target, a.Port, instance))
	}
	return liveResult(a, plan.CheckDrift, lastOutputLine(res))
}

// ----------------------------------------------------------------------------
// path-mtu
// ----------------------------------------------------------------------------

func (p *probe) pathMTU(a config.AssertionConfig, target string) plan.CheckResult {
	payload := a.EffectivePayload()
	res, err := p.exec(pingArgs(a, target, []string{"-M", "do", "-s", strconv.Itoa(payload)}))
	if err != nil {
		if isMissingCommandError(err) {
			return liveResult(a, plan.CheckSkip, fmt.Sprintf("ping is not available inside %s (install iputils-ping)", p.instance))
		}
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot exec inside %s: %v", p.instance, err))
	}
	if isMissingCommand(res) {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("ping is not available inside %s (install iputils-ping)", p.instance))
	}
	if res.ExitCode == 0 {
		return liveResult(a, plan.CheckOK, "MTU/payload end-to-end usable")
	}
	return liveResult(a, plan.CheckDrift, fmt.Sprintf(
		"payload probe failed: path MTU is below the declared value (payload %d bytes)", payload))
}

// pingArgs builds `ping -c 2 -W <wait> [-M do -s N] <target>`.
func pingArgs(a config.AssertionConfig, target string, extra []string) []string {
	args := []string{"ping", "-c", "2", "-W", strconv.Itoa(probeTimeoutSeconds(a.EffectiveTimeout()))}
	args = append(args, extra...)
	return append(args, target)
}

// probeTimeoutSeconds converts the per-assertion timeout to the ping/timeout
// integer window: ceil(timeout-1), at least 1 second (ROUTING-SPEC §5.2).
func probeTimeoutSeconds(d time.Duration) int {
	secs := int(math.Ceil(d.Seconds() - 1))
	if secs < 1 {
		secs = 1
	}
	return secs
}

// ----------------------------------------------------------------------------
// bgp-peer (#27)
// ----------------------------------------------------------------------------

func (p *probe) bgpPeer(a config.AssertionConfig) plan.CheckResult {
	peers, verdict := p.bgpSummary(a)
	if verdict != nil {
		return *verdict
	}
	peer, ok := lookupBGPPeer(peers, a.Peer)
	if !ok {
		return liveResult(a, plan.CheckDrift, fmt.Sprintf(
			"peer %s not found in the BGP summary at %s (session not configured?)", a.Peer, p.instance))
	}
	state := peer.State
	if state == "" {
		state = "unknown"
	}
	if !strings.EqualFold(strings.TrimSpace(peer.State), "Established") {
		return liveResult(a, plan.CheckDrift, fmt.Sprintf("peer %s is %s (expected Established)", a.Peer, state))
	}
	if a.RemoteAS > 0 && peer.HasRemoteAS && peer.RemoteAS != a.RemoteAS {
		return liveResult(a, plan.CheckDrift, fmt.Sprintf(
			"peer %s is Established but the remote AS is %d (expected %d)", a.Peer, peer.RemoteAS, a.RemoteAS))
	}
	if a.MinPrefixes > 0 && (!peer.HasPfx || peer.PfxRcd < a.MinPrefixes) {
		return liveResult(a, plan.CheckDrift, fmt.Sprintf(
			"session Established but PfxRcd=%d (expected >= %d) — policy may be rejecting routes", peer.PfxRcd, a.MinPrefixes))
	}
	return liveResult(a, plan.CheckOK, fmt.Sprintf("peer %s Established (PfxRcd=%d)", a.Peer, peer.PfxRcd))
}

// bgpSummary runs the FRR BGP summary probe, tolerating both the FRR 8.x
// address-family envelope (`{"ipv4Unicast": {"peers": …}}`) and the older flat
// shape (`{"peers": …}`), and the documented `show bgp ipv4 unicast summary`
// fallback.
func (p *probe) bgpSummary(a config.AssertionConfig) (map[string]bgpPeerSummary, *plan.CheckResult) {
	commands := []string{
		"show bgp summary json",
		"show bgp ipv4 unicast summary json",
	}
	sawNonZero := false
	var lastDaemonFailure string
	for _, command := range commands {
		res, err := p.vtysh(command)
		if err != nil {
			if isMissingCommandError(err) {
				skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("vtysh is not available inside %s (install FRR in the image)", p.instance))
				return nil, &skip
			}
			skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot exec inside %s: %v", p.instance, err))
			return nil, &skip
		}
		if isMissingCommand(res) {
			skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("vtysh is not available inside %s (install FRR in the image)", p.instance))
			return nil, &skip
		}
		if res.ExitCode != 0 {
			sawNonZero = true
			lastDaemonFailure = lastOutputLine(res)
			continue
		}
		peers, parseErr := parseBGPSummary(res.Stdout)
		if parseErr != nil {
			continue
		}
		return peers, nil
	}
	if sawNonZero {
		drift := liveResult(a, plan.CheckDrift, fmt.Sprintf(
			"routing daemon not reachable inside %s (is FRR running?): %s", p.instance, lastDaemonFailure))
		return nil, &drift
	}
	skip := liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot interpret the BGP summary JSON inside %s", p.instance))
	return nil, &skip
}

// bgpPeerSummary is the tolerant view of one FRR BGP neighbour.
type bgpPeerSummary struct {
	State       string
	PfxRcd      int
	HasPfx      bool
	RemoteAS    int64
	HasRemoteAS bool
}

// parseBGPSummary parses the FRR `show bgp summary json` family. The peers
// object may sit at the top level or inside an address-family envelope; the
// search is breadth-first so the shallowest (most specific) peers object wins.
func parseBGPSummary(stdout string) (map[string]bgpPeerSummary, error) {
	var root any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &root); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	peersRaw, ok := findJSONKey(root, "peers")
	if !ok {
		return nil, fmt.Errorf("no peers object in BGP summary")
	}
	peersMap, ok := peersRaw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("peers is not an object")
	}
	out := make(map[string]bgpPeerSummary, len(peersMap))
	for addr, raw := range peersMap {
		fields, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		out[addr] = bgpPeerSummary{
			State:       jsonString(fields["state"]),
			PfxRcd:      jsonInt(fields["pfxRcd"]),
			HasPfx:      hasJSONKey(fields, "pfxRcd"),
			RemoteAS:    int64(jsonInt(fields["remoteAs"])),
			HasRemoteAS: hasJSONKey(fields, "remoteAs"),
		}
	}
	return out, nil
}

// lookupBGPPeer matches a declared neighbour address against the summary keys,
// normalising IP spellings (e.g. IPv6 "::1" vs "0:0:…:1").
func lookupBGPPeer(peers map[string]bgpPeerSummary, address string) (bgpPeerSummary, bool) {
	if peer, ok := peers[address]; ok {
		return peer, true
	}
	want := address
	if ip := net.ParseIP(address); ip != nil {
		want = ip.String()
	}
	keys := make([]string, 0, len(peers))
	for k := range peers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if k == want {
			return peers[k], true
		}
		if ip := net.ParseIP(k); ip != nil && net.ParseIP(want) != nil && ip.Equal(net.ParseIP(want)) {
			return peers[k], true
		}
	}
	return bgpPeerSummary{}, false
}

// ----------------------------------------------------------------------------
// bgp-originate (#27)
// ----------------------------------------------------------------------------

// bgpOriginate verifies the two-stage FRR origination contract: the prefix must
// be in the local RIB (or `network` cannot originate it) and in the BGP table
// (otherwise the network statement / its route-map is not effective).
func (p *probe) bgpOriginate(a config.AssertionConfig) plan.CheckResult {
	rib, verdict := p.vtyshJSON(a, fmt.Sprintf("show ip route %s json", a.Prefix))
	if verdict != nil {
		return *verdict
	}
	if !isJSONDocument(rib) {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot interpret the local RIB JSON inside %s", p.instance))
	}
	if !jsonHasPrefix(rib, a.Prefix) {
		return liveResult(a, plan.CheckDrift,
			"declared for origination but absent from the local RIB — FRR only originates prefixes present in the RIB, so it will not be advertised")
	}
	bgpTable, verdict := p.vtyshJSON(a, fmt.Sprintf("show bgp ipv4 unicast %s json", a.Prefix))
	if verdict != nil {
		return *verdict
	}
	if !isJSONDocument(bgpTable) {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot interpret the BGP table JSON inside %s", p.instance))
	}
	if !jsonHasPrefix(bgpTable, a.Prefix) {
		return liveResult(a, plan.CheckDrift,
			"present in RIB but not in the BGP table (network statement missing or not effective?)")
	}
	return liveResult(a, plan.CheckOK, fmt.Sprintf("originated %s is present in the RIB and the BGP table", a.Prefix))
}

// ----------------------------------------------------------------------------
// bgp-rib-failure (#28)
// ----------------------------------------------------------------------------

// bgpRIBFailure detects a route that was accepted into the BGP table but whose
// best path cannot be used (unreachable next-hop / RIB failure), the typical
// symptom of missing next-hop-self on a route reflector.
func (p *probe) bgpRIBFailure(a config.AssertionConfig) plan.CheckResult {
	table, verdict := p.vtyshJSON(a, fmt.Sprintf("show bgp ipv4 unicast %s json", a.Prefix))
	if verdict != nil {
		return *verdict
	}
	var root any
	if err := json.Unmarshal([]byte(strings.TrimSpace(table)), &root); err != nil {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot interpret the BGP table JSON inside %s", p.instance))
	}
	if !jsonHasPrefix(table, a.Prefix) {
		return liveResult(a, plan.CheckDrift, fmt.Sprintf("no BGP route for %s learned at %s", a.Prefix, p.instance))
	}
	paths := pathObjectsIn(root)
	if len(paths) == 0 {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot interpret the BGP table JSON inside %s", p.instance))
	}

	// Prefer the best path(s): non-best invalid paths are normal (policy
	// rejects, loop prevention) and are not rib failures. With no bestpath
	// marker, every accepted path is a candidate.
	candidates := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		if isBestPath(path) {
			candidates = append(candidates, path)
		}
	}
	if len(candidates) == 0 {
		candidates = paths
	}
	unusable := func() plan.CheckResult {
		return liveResult(a, plan.CheckDrift,
			"route accepted into the BGP table but not usable: next-hop unreachable or RIB failure (consider next-hop-self on the reflector or a shared segment)")
	}
	for _, path := range candidates {
		if valid, ok := jsonBoolField(path, "valid"); ok && !valid {
			return unusable()
		}
		if inaccessible, ok := jsonBoolField(path, "inaccessible"); ok && inaccessible {
			return unusable()
		}
		if isBestPath(path) {
			if installed, ok := jsonBoolField(path, "installed"); ok && !installed {
				return unusable()
			}
		}
	}
	return liveResult(a, plan.CheckOK, fmt.Sprintf("BGP route %s learned at %s with a usable path", a.Prefix, p.instance))
}

// ----------------------------------------------------------------------------
// path-diversity (#29)
// ----------------------------------------------------------------------------

func (p *probe) pathDiversity(a config.AssertionConfig) plan.CheckResult {
	table, verdict := p.vtyshJSON(a, fmt.Sprintf("show bgp ipv4 unicast %s json", a.Prefix))
	if verdict != nil {
		return *verdict
	}
	minPaths := a.MinPaths
	if minPaths < 1 {
		minPaths = 2
	}
	paths, ok := decodePathObjects(table)
	if !ok {
		return liveResult(a, plan.CheckSkip, fmt.Sprintf("cannot interpret the BGP table JSON inside %s", p.instance))
	}
	if len(paths) >= minPaths {
		return liveResult(a, plan.CheckOK, fmt.Sprintf(
			"%d path(s) available for %s (expected >= %d)", len(paths), a.Prefix, minPaths))
	}
	return liveResult(a, plan.CheckDrift, fmt.Sprintf(
		"only %d path(s) available (expected >= %d); the topology cannot exercise path selection or a path was withdrawn",
		len(paths), minPaths))
}

// ----------------------------------------------------------------------------
// FRR JSON helpers
// ----------------------------------------------------------------------------

// jsonHasPrefix reports whether a vtysh JSON document contains the prefix, in
// any of the FRR shapes:
//
//	{"10.0.0.0/24": [ … ]}                        show ip route <prefix> json
//	{"prefix": "10.0.0.0/24", "paths": [ … ]}     show bgp ipv4 unicast <prefix> json
//	{"10.0.0.0/24": {"paths": [ … ]}}             show bgp ipv4 unicast json (all)
//
// Unparsable output falls back to a substring check so a newer FRR release
// does not silently turn every check into a skip.
func jsonHasPrefix(stdout, prefix string) bool {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return false
	}
	var root any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return strings.Contains(trimmed, prefix)
	}
	found := false
	walkJSON(root, func(m map[string]any) {
		if found {
			return
		}
		if v, ok := m[prefix]; ok && !emptyJSONValue(v) {
			found = true
			return
		}
		if v, ok := m["prefix"]; ok {
			if s, ok := v.(string); ok && s == prefix {
				found = true
			}
		}
	})
	return found
}

// decodePathObjects decodes a vtysh JSON document and extracts its BGP path
// objects. It returns ok == false when the document is not valid JSON.
func decodePathObjects(stdout string) ([]map[string]any, bool) {
	var root any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &root); err != nil {
		return nil, false
	}
	return pathObjectsIn(root), true
}

// pathObjectsIn extracts every FRR path object from a decoded JSON document.
func pathObjectsIn(root any) []map[string]any {
	var paths []map[string]any
	walkJSON(root, func(m map[string]any) {
		if looksLikePath(m) {
			paths = append(paths, m)
		}
	})
	return paths
}

// isJSONDocument reports whether stdout decodes as JSON at all. Used to tell
// "the route is absent" ({} — a valid document) from "vtysh emitted something
// we do not understand" (a skip, never a false drift).
func isJSONDocument(stdout string) bool {
	var root any
	return json.Unmarshal([]byte(strings.TrimSpace(stdout)), &root) == nil
}

// looksLikePath reports whether a JSON object carries FRR path attributes.
func looksLikePath(m map[string]any) bool {
	for _, key := range []string{"valid", "inaccessible", "installed", "bestpath", "best", "nexthops"} {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return false
}

// isBestPath reports whether a path object is marked best, tolerating the
// scalar and the `{"overall": true}` shapes FRR has used.
func isBestPath(path map[string]any) bool {
	for _, key := range []string{"bestpath", "best"} {
		v, ok := path[key]
		if !ok {
			continue
		}
		if b, ok := jsonBool(v); ok {
			return b
		}
		if m, ok := v.(map[string]any); ok {
			if b, ok := jsonBool(m["overall"]); ok {
				return b
			}
		}
	}
	return false
}

// walkJSON visits every JSON object in the document, keys in sorted order so
// findings do not depend on map iteration order.
func walkJSON(node any, visit func(map[string]any)) {
	switch t := node.(type) {
	case map[string]any:
		visit(t)
		for _, key := range slices.Sorted(maps.Keys(t)) {
			walkJSON(t[key], visit)
		}
	case []any:
		for _, el := range t {
			walkJSON(el, visit)
		}
	}
}

// findJSONKey breadth-first searches the decoded document for the first object
// key match, preferring shallower nodes.
func findJSONKey(root any, key string) (any, bool) {
	queue := []any{root}
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		switch t := node.(type) {
		case map[string]any:
			if v, ok := t[key]; ok {
				return v, true
			}
			for _, k := range slices.Sorted(maps.Keys(t)) {
				queue = append(queue, t[k])
			}
		case []any:
			queue = append(queue, t...)
		}
	}
	return nil, false
}

func hasJSONKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

// jsonInt parses a JSON number or a numeric string (FRR mixes both across
// releases, e.g. pfxRcd emitted as 3 or "3"). Counts and AS numbers are small
// relative to the platform int width, so the callers keep plain int and widen
// to int64 only for the AS comparison.
func jsonInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case json.Number:
		if n, err := strconv.Atoi(t.String()); err == nil {
			return n
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
			return n
		}
	}
	return 0
}

func jsonString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	}
	return ""
}

func jsonBool(v any) (bool, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case string:
		if strings.EqualFold(strings.TrimSpace(t), "true") {
			return true, true
		}
		if strings.EqualFold(strings.TrimSpace(t), "false") {
			return false, true
		}
	case float64:
		return t != 0, true
	}
	return false, false
}

func jsonBoolField(m map[string]any, key string) (bool, bool) {
	v, ok := m[key]
	if !ok {
		return false, false
	}
	return jsonBool(v)
}

func emptyJSONValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}

// isMissingCommand reports whether the exec result says the binary is absent.
// Shell-less provider exec surfaces ENOENT as exit 127 or a "not found" line;
// both are a skip, never a drift (the probe simply cannot run).
func isMissingCommand(res provider.ExecResult) bool {
	if res.ExitCode == 127 {
		return true
	}
	text := strings.ToLower(res.Combined())
	for _, marker := range []string{
		"command not found",
		"not found",
		"no such file or directory",
		"executable file not found",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// isMissingCommandError reports whether a provider exec error says the binary
// does not exist. Some providers surface ENOENT as an API error ("Command not
// found") instead of an exit code, so both forms must degrade to a skip.
func isMissingCommandError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{
		"command not found",
		"not found",
		"no such file or directory",
		"executable file not found",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// lastOutputLine returns the last non-empty line of the probe output, which is
// the diagnostic an operator needs in a drift message.
func lastOutputLine(res provider.ExecResult) string {
	text := strings.TrimSpace(res.Combined())
	if text == "" {
		return fmt.Sprintf("command exited %d with no output", res.ExitCode)
	}
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || isExecTransportArtifact(line) {
			continue
		}
		return line
	}
	return text
}

// isExecTransportArtifact filters the bare "pipe N" line that the LXD/Incus
// exec transport can append to stdout when a command exits non-zero (observed
// on a failed `ping`). Reporting it as the drift message would hide the real
// diagnostic, which is the preceding line.
func isExecTransportArtifact(line string) bool {
	rest, ok := strings.CutPrefix(line, "pipe ")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
