package main

import (
	"context"
	"fmt"
	"io"

	"github.com/aiyor/lxm/internal/assert"
	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

// appendStaticChecks evaluates the manifest-analysable routing/topology checks
// and attaches them to the plan (ROUTING-SPEC §4). Static checks are advisory:
// they never change the plan's action count and never fail a command.
func appendStaticChecks(p *plan.Plan, loaded []*config.Config) {
	if p == nil || len(loaded) == 0 {
		return
	}
	p.Checks = append(p.Checks, assert.StaticChecks(loaded)...)
}

// printChecks renders check results, one per line, to w.
func printChecks(w io.Writer, checks []plan.CheckResult) {
	for _, c := range checks {
		fmt.Fprintln(w, plan.FormatCheck(c))
	}
}

// runLiveChecks executes the declared live data-plane assertions (ROUTING-SPEC
// §5). It is called after a successful apply; a check that cannot run is a
// skip, and only "error"-severity drift fails the command. Live checks are
// attached to the plan so `--format json` surfaces them in lxm/result/v1.
func runLiveChecks(ctx context.Context, svc provider.Driver, loaded []*config.Config, p *plan.Plan, stdout io.Writer, format string) error {
	if svc == nil || p == nil || len(loaded) == 0 {
		return nil
	}
	assertions, err := config.CollectAssertions(loaded)
	if err != nil {
		return &exitError{code: 3, err: err}
	}
	if len(assertions) == 0 {
		return nil
	}
	instances := make(map[string]*config.Config, len(loaded))
	for _, conf := range loaded {
		if conf != nil && conf.Name != "" {
			instances[conf.Name] = conf
		}
	}
	results := assert.Run(ctx, svc, assertions, instances)
	p.Checks = append(p.Checks, results...)

	if format == "text" {
		fmt.Fprintln(stdout, "Data-plane checks:")
		printChecks(stdout, results)
	}
	failed := 0
	for _, r := range results {
		if r.Failed() {
			failed++
		}
	}
	if failed > 0 {
		// Exit 8 (ASSERTION_FAILED) is distinct from 1 (INTERNAL_ERROR): the
		// apply itself succeeded, but a declared data-plane invariant does not
		// hold. Automation can react to the drift without treating the fleet
		// mutation as failed.
		return &exitError{code: 8, err: fmt.Errorf("%d data-plane assertion(s) failed (run `lxm verify` for the full report)", failed)}
	}
	return nil
}
