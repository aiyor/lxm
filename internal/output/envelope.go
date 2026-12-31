package output

import (
	"fmt"

	"github.com/aiyor/lxm/internal/ports"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/sockets"
)

const SchemaVersion = "lxm/result/v1"

// Envelope represents the standardized lxm result envelope schema (lxm/result/v1).
type Envelope struct {
	Schema         string          `json:"schema"`
	Command        string          `json:"command"`
	OK             bool            `json:"ok"`
	Target         string          `json:"target"`
	Plan           PlanSummary     `json:"plan"`
	Results        []ResultItem    `json:"results"`
	NetworkResults []NetworkResult `json:"network_results,omitempty"`
	Images         []ImageInfo     `json:"images,omitempty"`
	OVSResults     []OVSResult     `json:"ovs_results,omitempty"`
	RouteResults   []RouteResult   `json:"route_results,omitempty"`
	// Remotes is the configured remote-endpoint map for `lxm remote list`
	// (issue #70). Additive: omitted for every other command. It replaces the
	// former raw `encoding/json` document that was written before the
	// envelope, which produced two concatenated JSON documents.
	Remotes map[string]RemoteInfo `json:"remotes,omitempty"`
	// DefaultRemote is the configured default remote name, additive alongside
	// Remotes (issue #70).
	DefaultRemote string `json:"default_remote,omitempty"`
	// RemoteCertificates reports client-certificate facts per remote for
	// `lxm remote cert-status` (issue #74). Additive.
	RemoteCertificates []RemoteCertInfo `json:"remote_certificates,omitempty"`
	// Checks is the additive diagnostic-check list for `lxm doctor --format
	// json` (issue #73): text output keeps the existing line format, machine
	// callers get status + message.
	Checks   []DoctorCheck `json:"checks,omitempty"`
	Warnings []string      `json:"warnings"`
	Errors   []ErrorInfo   `json:"errors"`
	ExitCode int           `json:"exit_code"`
}

// PlanSummary represents the plan summary structure within the envelope.
type PlanSummary struct {
	Summary map[string]int `json:"summary"`
	// SHA256 is the deterministic plan digest (issue #71), emitted by
	// plan/diff/apply so a reviewed plan can be bound to `apply
	// --expect-plan-sha256`. Additive.
	SHA256 string `json:"sha256,omitempty"`
	// Offline marks a plan computed without reading live provider state
	// (issue #71). Additive; omitted for live plans.
	Offline bool `json:"offline,omitempty"`
	// Targeting is the provider plane the digest was computed against
	// (issue #71); included in `sha256`. Additive.
	Targeting any `json:"targeting,omitempty"`
	// Force records that the plan was computed with --force (issue #71);
	// included in `sha256`. Additive.
	Force bool `json:"force,omitempty"`
	// SummaryDetails is the additive per-plane breakdown of Summary
	// (instance/network/raw-OVS counters, issue #47 D2). Omitted for fleets
	// with no network or raw-OVS steps so their envelopes stay byte-identical.
	SummaryDetails any `json:"summary_details,omitempty"`
	Steps          any `json:"steps,omitempty"`
	NetworkSteps   any `json:"network_steps,omitempty"`
	OVSSteps       any `json:"ovs_steps,omitempty"`
	RouteSteps     any `json:"route_steps,omitempty"`
	Checks         any `json:"checks,omitempty"`
}

// ResultItem represents an individual container operation result.
type ResultItem struct {
	Container string `json:"container,omitempty"`
	// Type is the instance type ("container" | "virtual-machine"), additive
	// for list/status results (issue #47 D1). The container key above stays
	// stable for machine compatibility.
	Type             string                    `json:"type,omitempty"`
	Action           string                    `json:"action,omitempty"`
	Changed          bool                      `json:"changed"`
	OK               bool                      `json:"ok"`
	DurationMS       int64                     `json:"duration_ms,omitzero"`
	PublishedPorts   []ports.PublishedPort     `json:"published_ports,omitempty"`
	PublishedSockets []sockets.PublishedSocket `json:"published_sockets,omitempty"`
	// Addresses is the instance's current network address set for list/status
	// results (issue #54). Additive: omitted when the instance has no state or
	// no non-loopback address; the JSON contract is documented in SPEC_RESULT.
	Addresses []provider.InstanceAddress `json:"addresses,omitempty"`
	// RecipesRun / RecipesSkipped expose recipe execution counts for apply
	// results (issue #48 R2). Additive: omitted when no recipe work happened.
	RecipesRun     []string `json:"recipes_run,omitempty"`
	RecipesSkipped int      `json:"recipes_skipped,omitempty"`
	// Stdout / Stderr / CommandExitCode expose command output for exec-style
	// results (`lxm script`, `lxm run`; issue #68). Additive: omitted when
	// empty, so every pre-existing command's JSON stays byte-identical.
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	CommandExitCode int    `json:"command_exit_code,omitempty"`
	// Path / Size describe the guest file of a `lxm file push|pull` result
	// (issue #67). Additive.
	Path string `json:"path,omitempty"`
	Size int64  `json:"size,omitempty"`
	// PowerTransition mirrors the plan step's power transition for apply
	// results, so a restart scheduled for a restart-required config change is
	// visible to machine callers (issue #69). Additive.
	PowerTransition string `json:"power_transition,omitempty"`
}

// OVSResult is one executed raw-Open vSwitch reconciliation step (OVS-SPEC §9).
type OVSResult struct {
	Kind    string `json:"kind"`
	Bridge  string `json:"bridge"`
	Host    string `json:"host,omitempty"`
	Changed bool   `json:"changed"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// RouteResult is one executed host-route reconciliation step (ROUTES-SPEC §5).
// Additive to lxm/result/v1: omitted when the plan has no host routes.
type RouteResult struct {
	Kind        string `json:"kind"`
	Member      string `json:"member"`
	Destination string `json:"destination"`
	Changed     bool   `json:"changed"`
	OK          bool   `json:"ok"`
	DurationMS  int64  `json:"duration_ms,omitzero"`
	Error       string `json:"error,omitempty"`
}

// ImageInfo describes one image present in the provider's local store
// (lxm image list, issue #21).
type ImageInfo struct {
	Fingerprint  string   `json:"fingerprint"`
	Type         string   `json:"type,omitempty"`
	Architecture string   `json:"architecture,omitempty"`
	Aliases      []string `json:"aliases,omitempty"`
	OS           string   `json:"os,omitempty"`
	Release      string   `json:"release,omitempty"`
}

// RemoteInfo describes one configured remote endpoint (`lxm remote list`,
// issue #70). Certificate material is intentionally limited to the public
// server fingerprint; client key paths are not part of the list surface.
type RemoteInfo struct {
	Address     string `json:"address"`
	Provider    string `json:"provider,omitempty"`
	Project     string `json:"project,omitempty"`
	Protocol    string `json:"protocol,omitempty"`
	Default     bool   `json:"default,omitempty"`
	Fingerprint string `json:"server_fingerprint,omitempty"`
}

// DoctorCheck is one diagnostic line reported by `lxm doctor` (issue #73).
type DoctorCheck struct {
	Status  string `json:"status"` // OK | WARN | SKIP | INFO
	Message string `json:"message"`
}

// RemoteCertInfo describes one remote's client-certificate state
// (`lxm remote cert-status`, issue #74).
type RemoteCertInfo struct {
	Remote            string `json:"remote"`
	Certificate       string `json:"certificate"`
	Key               string `json:"key,omitempty"`
	Source            string `json:"source"` // per-remote | shared
	CommonName        string `json:"common_name,omitempty"`
	NotBefore         string `json:"not_before,omitempty"`
	NotAfter          string `json:"not_after,omitempty"`
	DaysRemaining     int    `json:"days_remaining"`
	Expired           bool   `json:"expired"`
	ServerFingerprint string `json:"server_fingerprint,omitempty"`
}

// NetworkResult represents an individual network-step operation result.
type NetworkResult struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Changed    bool   `json:"changed"`
	OK         bool   `json:"ok"`
	DurationMS int64  `json:"duration_ms,omitzero"`
	Error      string `json:"error,omitempty"`
}

// ErrorInfo represents a structured error entry inside the envelope.
type ErrorInfo struct {
	Code      string `json:"code"`
	Container string `json:"container,omitempty"`
	Name      string `json:"name,omitempty"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// NewEnvelope creates a new initialized Envelope for a command.
// Empty slices and maps are explicitly initialized so they serialize as [] and {}, never null.
func NewEnvelope(command string, target string) *Envelope {
	return &Envelope{
		Schema:   SchemaVersion,
		Command:  command,
		OK:       true,
		Target:   target,
		Plan:     PlanSummary{Summary: make(map[string]int)},
		Results:  make([]ResultItem, 0),
		Warnings: make([]string, 0),
		Errors:   make([]ErrorInfo, 0),
		ExitCode: 0,
	}
}

// ExitCodeToErrorCode maps a numeric exit code to its corresponding error code string (F8 catalog).
func ExitCodeToErrorCode(code int) string {
	switch code {
	case 0:
		return ""
	case 1:
		return "INTERNAL_ERROR"
	case 2:
		return "USAGE_ERROR"
	case 3:
		return "CONFIG_ERROR"
	case 4:
		return "PROVIDER_ERROR"
	case 5:
		return "TARGET_NOT_FOUND"
	case 6:
		return "EXEC_FAILED"
	case 7:
		return "WAIT_TIMEOUT"
	case 8:
		return "ASSERTION_FAILED"
	default:
		return "INTERNAL_ERROR"
	}
}

// ErrorCodeToExitCode maps an error code string (F8 catalog) to its corresponding numeric exit code.
func ErrorCodeToExitCode(code string) int {
	switch code {
	case "INTERNAL_ERROR":
		return 1
	case "USAGE_ERROR":
		return 2
	case "CONFIG_ERROR":
		return 3
	case "PROVIDER_ERROR":
		return 4
	case "TARGET_NOT_FOUND":
		return 5
	case "EXEC_FAILED":
		return 6
	case "WAIT_TIMEOUT":
		return 7
	default:
		return 1
	}
}

// SelectWorstExitCode chooses the worse exit code according to precedence:
// 1 (internal) > 4 (provider) > 5 (target not found) > 6 (execution) > 7 (wait) > 2/3 > 0.
func SelectWorstExitCode(current, newCode int) int {
	if current == 1 || newCode == 1 {
		return 1
	}
	precedence := map[int]int{
		4: 5,
		5: 4,
		6: 3,
		7: 2,
		2: 1,
		3: 1,
		0: 0,
	}
	if precedence[newCode] > precedence[current] {
		return newCode
	}
	return current
}

// SetExitCode sets the numeric exit code, updates the OK flag, and appends an ErrorInfo if code != 0.
func (e *Envelope) SetExitCode(code int, err error, container string, retryable bool) {
	e.ExitCode = code
	e.OK = (code == 0)

	if code != 0 {
		msg := ""
		if err != nil {
			msg = err.Error()
		} else {
			msg = fmt.Sprintf("command failed with exit code %d", code)
		}

		errCode := ExitCodeToErrorCode(code)
		e.Errors = append(e.Errors, ErrorInfo{
			Code:      errCode,
			Container: container,
			Message:   msg,
			Retryable: retryable,
		})
	}
}
