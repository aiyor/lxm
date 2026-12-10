package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/aiyor/lxm/internal/assert"
	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider/remote"
	"github.com/spf13/cobra"
)

// newVerifyCmd implements `lxm verify`: it evaluates the static routing
// topology rules and then runs the declared live data-plane assertions inside
// the target instances (ROUTING-SPEC §4–§5, issues #27–#32).
//
// It is the on-demand counterpart of the probes `apply` runs after
// reconciliation: nothing is mutated, so verify is safe against a production
// fleet. Exit codes follow the assertion contract: drift with severity: error
// (the default) fails with exit 8 (ASSERTION_FAILED); severity: warn and skip
// do not fail.
func newVerifyCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	var staticOnly bool
	var skipStatic bool

	cmd := &cobra.Command{
		Use:   "verify <file|dir>",
		Short: "Run declared data-plane assertions against the live fleet",
		Long: "Evaluate routing and data-plane assertions without applying manifests.\n\n" +
			"Static checks analyse the declared topology (route-reflector redundancy, prefix overlap,\n" +
			"next-hop and MTU risks) and need no daemon. Live probes run inside the declared instances\n" +
			"through the provider exec API: reachability (icmp/tcp), path-MTU payload probes, and FRR\n" +
			"vtysh inspection (peer state, origination, RIB failure, path diversity).\n\n" +
			"Exit code is 8 (ASSERTION_FAILED) when an assertion with severity: error (the default)\n" +
			"drifts; skips and severity: warn findings do not fail the command.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if staticOnly && skipStatic {
				return &exitError{code: 2, err: fmt.Errorf("--static-only and --skip-static are mutually exclusive")}
			}
			if opts.format != "text" && opts.format != "json" {
				return &exitError{code: 2, err: fmt.Errorf("invalid format %q, expected text|json", opts.format)}
			}

			target := args[0]
			if _, err := os.Stat(target); err != nil {
				return &exitError{code: 5, err: fmt.Errorf("target %q not found: %w", target, err)}
			}
			configFiles, err := discoverYAMLFiles(target, opts.includeHidden, logger)
			if err != nil || len(configFiles) == 0 {
				return &exitError{code: 5, err: fmt.Errorf("no manifests found in target %q", target)}
			}

			var loaded []*config.Config
			instances := make(map[string]*config.Config)
			for _, configFile := range configFiles {
				conf, loadErr := config.LoadConfig(configFile)
				if loadErr != nil {
					return &exitError{code: 3, err: fmt.Errorf("loading manifest %q: %w", configFile, loadErr)}
				}
				if validateErr := conf.Validate(filepath.Dir(configFile)); validateErr != nil {
					return &exitError{code: 3, err: fmt.Errorf("config validation %q: %w", configFile, validateErr)}
				}
				loaded = append(loaded, conf)
				if conf.Name != "" {
					instances[conf.Name] = conf
				}
			}

			assertions, err := config.CollectAssertions(loaded)
			if err != nil {
				return &exitError{code: 3, err: fmt.Errorf("collecting assertions: %w", err)}
			}

			// Static layer: always evaluated unless --skip-static (it is pure
			// manifest analysis, so it is also all that --dry-run does).
			var staticResults []plan.CheckResult
			if !skipStatic {
				staticResults = assert.StaticChecks(loaded)
			}

			// Live layer: only when asked for and when assertions exist.
			liveRequested := !staticOnly && !opts.dryRun && len(assertions) > 0
			var liveResults []plan.CheckResult
			if liveRequested {
				driver, resolveErr := resolveFleetService(getSvc, loaded, opts, remote.ResolveDriver)
				if resolveErr != nil {
					if isFleetConflict(resolveErr) {
						return &exitError{code: 3, err: resolveErr}
					}
					if hasExplicitTargeting(opts, loaded) {
						return &exitError{code: 4, err: fmt.Errorf("resolving provider for live probes: %w", resolveErr)}
					}
					// No targeting declared and no default daemon: the probes
					// cannot run. Report each one as a skip with the reason —
					// never as a pass (ROUTING-SPEC §5.1).
					for _, a := range assertions {
						liveResults = append(liveResults, plan.CheckResult{
							Name:     "assertion/" + a.Name,
							Kind:     "rt-assertion",
							Status:   plan.CheckSkip,
							Message:  fmt.Sprintf("provider unavailable: %v", resolveErr),
							Severity: a.EffectiveSeverity(),
						})
					}
				} else {
					liveResults = assert.Run(cmd.Context(), driver, assertions, instances)
				}
			}

			results := make([]plan.CheckResult, 0, len(staticResults)+len(liveResults))
			results = append(results, staticResults...)
			results = append(results, liveResults...)
			lastComputedPlan = &plan.Plan{
				Schema: "lxm/plan/v1",
				Checks: results,
				Steps:  []plan.Step{},
			}

			if opts.format == "text" {
				printVerifyReport(stdout, assertions, staticResults, liveResults, staticOnly, skipStatic, opts.dryRun)
			}

			failed := 0
			for _, result := range results {
				if result.Failed() {
					failed++
				}
			}
			if failed > 0 {
				return &exitError{code: 8, err: fmt.Errorf("%d data-plane check(s) failed", failed)}
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&staticOnly, "static-only", false, "Evaluate the static topology checks only; do not run live probes")
	cmd.Flags().BoolVar(&skipStatic, "skip-static", false, "Skip the static topology checks; run only the declared live assertions")
	return cmd
}

// printVerifyReport renders the human-readable verify output. It is kept out of
// the RunE closure so the output contract lives in one place.
func printVerifyReport(stdout io.Writer, assertions []config.AssertionConfig, staticResults, liveResults []plan.CheckResult, staticOnly, skipStatic, dryRun bool) {
	switch {
	case len(assertions) == 0 && !skipStatic:
		fmt.Fprintln(stdout, "No assertions declared (add an assertions: block to a base manifest) — running static topology checks only")
	case len(assertions) == 0:
		fmt.Fprintln(stdout, "No assertions declared (add an assertions: block to a base manifest)")
	case dryRun:
		fmt.Fprintln(stdout, "[DRY-RUN] Live probes skipped; running static topology checks only")
	case staticOnly:
		fmt.Fprintf(stdout, "Running static topology checks only (--static-only); %d live assertion(s) not run\n", len(assertions))
	default:
		fmt.Fprintf(stdout, "Running %d data-plane check(s) against live fleet...\n", len(assertions))
	}
	for _, result := range staticResults {
		fmt.Fprintln(stdout, plan.FormatCheck(result))
	}
	for _, result := range liveResults {
		fmt.Fprintln(stdout, plan.FormatCheck(result))
	}
}

// hasExplicitTargeting mirrors the plan command's degrade rule: a provider
// resolution failure is fatal when the user (or manifest) explicitly named a
// provider/remote/target/project; otherwise verify skips the live probes.
func hasExplicitTargeting(opts *cmdOptions, configs []*config.Config) bool {
	if opts != nil && (opts.provider != "" || opts.remote != "" || opts.target != "" || opts.project != "") {
		return true
	}
	for _, conf := range configs {
		if conf == nil {
			continue
		}
		if conf.Provider != "" || conf.Remote != "" || conf.Target != "" || conf.Project != "" {
			return true
		}
	}
	return false
}
