package plan

import (
	"fmt"
)

// Check statuses. Static checks are evaluated by plan; live checks by apply
// and `lxm verify`.
const (
	CheckOK    = "ok"
	CheckDrift = "drift" // a declared intent is not honoured
	CheckWarn  = "warn"  // advisory finding (topology risk, non-fatal)
	CheckSkip  = "skip"  // could not be evaluated; reason in Message
)

// CheckResult is one static or live data-plane assertion result. It is part of
// the plan/output schema, so it is intentionally flat and string-typed.
type CheckResult struct {
	Name    string `json:"name"`
	Kind    string `json:"kind,omitempty"` // routing | mtu | topology | rt-assertion | ovs
	Status  string `json:"status"`         // ok | drift | warn | skip
	Message string `json:"message,omitempty"`
	Static  bool   `json:"static,omitempty"`
	// Severity is the declared severity for live assertions ("error" fails the
	// command; "warn" only reports). Static checks are always advisory.
	Severity string `json:"severity,omitempty"`
}

// Failed reports whether the check represents a failed (non-ok, non-skip,
// non-warn) result.
func (c CheckResult) Failed() bool {
	return c.Status == CheckDrift && c.Severity != "warn"
}

// FormatCheck renders one check line for human output.
func FormatCheck(c CheckResult) string {
	label := c.Name
	if c.Kind != "" {
		label = fmt.Sprintf("[%s] %s", c.Kind, c.Name)
	}
	msg := c.Message
	if msg == "" {
		return fmt.Sprintf("%-4s %s", checkStatusLabel(c.Status), label)
	}
	return fmt.Sprintf("%-4s %s: %s", checkStatusLabel(c.Status), label, msg)
}

func checkStatusLabel(status string) string {
	switch status {
	case CheckOK:
		return "OK"
	case CheckDrift:
		return "FAIL"
	case CheckWarn:
		return "WARN"
	case CheckSkip:
		return "SKIP"
	}
	return status
}
