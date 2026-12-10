package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aiyor/lxm/internal/plan"
	"golang.org/x/term"
)

// stdinIsTerminal reports whether stdin is an interactive terminal. The
// apply confirmation gate (issue #25) only prompts a human; scripts keep the
// non-interactive behaviour they have always had. Tests override it.
var stdinIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// stdinReader is the stream the confirmation gate reads its answer from.
// Tests override it so the gate can be exercised without a TTY.
var stdinReader io.Reader = os.Stdin

// destructiveCounts is the destructive work a plan contains.
type destructiveCounts struct {
	// Objects counts instance deletes/recreates plus fleet-object deletions
	// (vswitch delete_vswitch, raw-OVS delete_bridge) that remove an object.
	Objects int
	// Recreates counts instance recreates.
	Recreates int
	// HostRoutes counts delete_route steps: they mutate kernel FIB state and
	// are destructive in the same "cannot be undone by re-running apply" sense
	// (a removed connected route is not restored automatically), so they join
	// the interactive gate (issue #46 P1-5).
	HostRoutes int
}

// countDestructiveSteps reports the destructive work in a plan. A delete step
// is destructive even when the plan marks it unchanged; a recreate always
// carries Changed=true. Host-route deletions are counted from plan.RouteSteps so
// a route-only apply also prompts.
func countDestructiveSteps(p *plan.Plan) destructiveCounts {
	var counts destructiveCounts
	if p == nil {
		return counts
	}
	for _, step := range p.Steps {
		if !step.Changed && step.Action != "delete" {
			continue
		}
		switch step.Action {
		case "delete":
			counts.Objects++
		case "recreate":
			counts.Recreates++
		}
	}
	for _, step := range p.NetworkSteps {
		if step.Kind == "delete_vswitch" {
			counts.Objects++
		}
	}
	for _, step := range p.OVSSteps {
		if step.Kind == "delete_bridge" && step.Changed {
			counts.Objects++
		}
	}
	for _, step := range p.RouteSteps {
		if step.Kind == "delete_route" {
			counts.HostRoutes++
		}
	}
	return counts
}

// confirmDestructivePlan is the interactive safety gate for `lxm apply`
// (issue #25). It prompts on stderr only when the plan contains delete,
// recreate or host-route delete steps, stdin is a terminal, and none of the
// non-interactive escape hatches apply: --dry-run, --format json, --yes/-y,
// --auto-approve, or LXM_AUTO_APPROVE=1 (folded into opts.autoApprove). A
// rejected or empty answer aborts with exit 1 before the executor touches any
// object.
func confirmDestructivePlan(opts *cmdOptions, p *plan.Plan, stderr io.Writer) error {
	if opts == nil || opts.autoApprove || opts.dryRun || strings.EqualFold(opts.format, "json") {
		return nil
	}
	counts := countDestructiveSteps(p)
	if counts.Objects == 0 && counts.Recreates == 0 && counts.HostRoutes == 0 {
		return nil
	}
	if !stdinIsTerminal() {
		return nil
	}

	var parts []string
	if counts.Objects > 0 {
		parts = append(parts, fmt.Sprintf("delete %d object(s)", counts.Objects))
	}
	if counts.Recreates > 0 {
		parts = append(parts, fmt.Sprintf("recreate %d object(s)", counts.Recreates))
	}
	if counts.HostRoutes > 0 {
		parts = append(parts, fmt.Sprintf("delete %d host route(s)", counts.HostRoutes))
	}
	fmt.Fprintf(stderr, "Plan will %s. Apply this plan? [y/N]: ", strings.Join(parts, " and "))

	answer, _ := bufio.NewReader(stdinReader).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	default:
		return &exitError{code: 1, err: errors.New("apply cancelled; the plan was not executed")}
	}
}
