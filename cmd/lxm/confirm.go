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

// countDestructiveSteps reports how many plan steps delete or recreate an
// instance. A delete step is destructive even when the plan marks it
// unchanged; a recreate always carries Changed=true.
func countDestructiveSteps(p *plan.Plan) (deletes, recreates int) {
	if p == nil {
		return 0, 0
	}
	for _, step := range p.Steps {
		if !step.Changed && step.Action != "delete" {
			continue
		}
		switch step.Action {
		case "delete":
			deletes++
		case "recreate":
			recreates++
		}
	}
	return deletes, recreates
}

// confirmDestructivePlan is the interactive safety gate for `lxm apply`
// (issue #25). It prompts on stderr only when the plan contains delete or
// recreate steps, stdin is a terminal, and none of the non-interactive escape
// hatches apply: --dry-run, --format json, --yes/-y, --auto-approve, or
// LXM_AUTO_APPROVE=1 (folded into opts.autoApprove). A rejected or empty
// answer aborts with exit 1 before the executor touches any object.
func confirmDestructivePlan(opts *cmdOptions, p *plan.Plan, stderr io.Writer) error {
	if opts == nil || opts.autoApprove || opts.dryRun || strings.EqualFold(opts.format, "json") {
		return nil
	}
	deletes, recreates := countDestructiveSteps(p)
	if deletes == 0 && recreates == 0 {
		return nil
	}
	if !stdinIsTerminal() {
		return nil
	}

	var parts []string
	if deletes > 0 {
		parts = append(parts, fmt.Sprintf("delete %d object(s)", deletes))
	}
	if recreates > 0 {
		parts = append(parts, fmt.Sprintf("recreate %d object(s)", recreates))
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
