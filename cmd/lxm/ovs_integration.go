package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/ovs"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

// ovsManager is the raw-OVS façade used by the command layer (OVS-SPEC §9).
// It is an interface with a package-level factory so command tests can inject
// a fake without a real Open vSwitch daemon.
type ovsManager interface {
	Plan(ctx context.Context) ([]plan.OVSStep, error)
	Apply(ctx context.Context, steps []plan.OVSStep) ([]ovs.Result, error)
}

var newOvsManager = func(cfg *config.OvsConfig) ovsManager {
	return ovs.NewManager(cfg)
}

// ovsStatusProbe is the doctor-facing subset of the raw-OVS manager; it is
// separate from ovsManager so doctor tests do not need plan/apply fakes.
type ovsStatusProbe interface {
	Status(ctx context.Context) (*ovs.Status, error)
}

var newOvsStatusProbe = func(cfg *config.OvsConfig) ovsStatusProbe {
	return ovs.NewManager(cfg)
}

// planOvs unions the fleet-scoped ovs: blocks, observes live OVS state and
// returns the reconciliation steps. The manager is returned so apply can reuse
// the same configuration without a second union.
//
// Configuration errors (ownership conflict, invalid flow id, immutable drift)
// are CONFIG_ERROR (exit 3); transport/daemon failures are PROVIDER_ERROR
// (exit 4) — OVS-SPEC §9.
func planOvs(ctx context.Context, loaded []*config.Config) (*config.OvsConfig, []plan.OVSStep, ovsManager, error) {
	cfg, err := config.CollectOvs(loaded)
	if err != nil {
		return nil, nil, nil, &exitError{code: 3, err: err}
	}
	if cfg == nil || len(cfg.Bridges) == 0 {
		return nil, nil, nil, nil
	}
	mgr := newOvsManager(cfg)
	steps, err := mgr.Plan(ctx)
	if err != nil {
		return nil, nil, nil, ovsError("planning raw-OVS state", err)
	}
	return cfg, steps, mgr, nil
}

// applyOvs executes the planned raw-OVS steps. It runs before the instance
// phase so lxm-managed bridges and flows exist on the datapath first. Results
// are recorded for `--format json` and printed in text mode.
func applyOvs(ctx context.Context, mgr ovsManager, steps []plan.OVSStep, stdout io.Writer, format string) error {
	if mgr == nil || len(steps) == 0 {
		return nil
	}
	results, err := mgr.Apply(ctx, steps)
	if err != nil {
		return ovsError("applying raw-OVS state", err)
	}
	for _, r := range results {
		lastOvsResults = append(lastOvsResults, output.OVSResult{
			Kind:    r.Kind,
			Bridge:  r.Bridge,
			Host:    r.Host,
			Changed: r.Changed,
			OK:      r.Error == "",
			Error:   r.Error,
		})
	}
	if format == "text" {
		changed := 0
		for _, r := range results {
			if r.Changed && !r.Skipped {
				changed++
			}
			if r.Error != "" {
				fmt.Fprintf(stdout, "OVS %s %s: error: %s\n", r.Kind, r.Bridge, r.Error)
			}
		}
		if changed > 0 {
			fmt.Fprintf(stdout, "Applied %d raw-OVS step(s)\n", changed)
		}
	}
	failed := 0
	for _, r := range results {
		if r.Error != "" {
			failed++
		}
	}
	if failed > 0 {
		return &exitError{code: 4, err: fmt.Errorf("%d raw-OVS step(s) failed", failed)}
	}
	return nil
}

// ovsError maps an ovs package error to the CLI exit code contract
// (OVS-SPEC §9): configuration errors are exit 3, transport/daemon errors
// exit 4.
func ovsError(context string, err error) error {
	if err == nil {
		return nil
	}
	var cfgErr *ovs.ConfigError
	if errors.As(err, &cfgErr) {
		return &exitError{code: 3, err: fmt.Errorf("%s: %w", context, err)}
	}
	return &exitError{code: 4, err: fmt.Errorf("%s: %w", context, err)}
}

// printOvsSteps renders the planned raw-OVS steps for text plan output. It
// counts changes separately from steps (observational steps are not changes)
// and returns the warnings it printed inline so the caller can avoid printing
// the same warning twice (issue #47 nearby defect N8).
func printOvsSteps(w io.Writer, steps []plan.OVSStep, quiet bool) []string {
	if len(steps) == 0 {
		return nil
	}
	changes := 0
	for _, step := range steps {
		if step.Changed {
			changes++
		}
	}
	fmt.Fprintf(w, "OVS: %d change(s), %d step(s)\n", changes, len(steps))
	var printedWarnings []string
	for _, step := range steps {
		host := step.Host
		if host == "" {
			host = "local"
		}
		line := fmt.Sprintf("  %s %s", step.Kind, step.Bridge)
		if step.Host != "" || step.Kind == "create_bridge" {
			line += fmt.Sprintf(" on %s", host)
		}
		if step.Summary != "" {
			line += " — " + step.Summary
		}
		fmt.Fprintln(w, line)
		for _, d := range step.Diff {
			fmt.Fprintf(w, "      %s: %v -> %v\n", d.Field, d.Old, d.New)
		}
		if !quiet {
			for _, warn := range step.Warnings {
				fmt.Fprintf(w, "      warning: %s\n", warn)
				printedWarnings = append(printedWarnings, warn)
			}
		}
	}
	return printedWarnings
}

// ovsConfigFromDir best-effort loads the manifests under targetDir and unions
// their ovs: blocks, so `lxm doctor [dir]` can report raw-OVS state for the
// fleet an operator is working on. Unreadable/non-manifest files are skipped:
// doctor must never fail because of a YAML it was only asked to inspect.
func ovsConfigFromDir(targetDir string, logger *slog.Logger) (*config.OvsConfig, error) {
	files, err := discoverYAMLFiles(targetDir, true, logger)
	if err != nil {
		if targetDir == "." {
			return nil, nil
		}
		return nil, nil
	}
	// Deterministic load order for conflict attribution.
	sort.Strings(files)
	var loaded []*config.Config
	for _, file := range files {
		conf, err := config.LoadConfig(file)
		if err != nil || conf == nil {
			continue
		}
		loaded = append(loaded, conf)
	}
	if len(loaded) == 0 {
		return nil, nil
	}
	return config.CollectOvs(loaded)
}

// conntrackUnknownWarning returns the probe warning that explains why a host's
// conntrack capability could not be decided (no datapath yet, timed-out dump,
// unusable control channel), and whether such a warning exists. A host whose
// datapath simply lacks conntrack produces no warning, so this distinguishes
// "unsupported" from "unknown".
// isConntrackUnknown reports whether the probe could not decide the capability.
func isConntrackUnknown(warnings []string) bool {
	_, ok := conntrackUnknownWarning(warnings)
	return ok
}

func conntrackUnknownWarning(warnings []string) (string, bool) {
	for _, warning := range warnings {
		if strings.Contains(warning, "conntrack") {
			return warning, true
		}
	}
	return "", false
}

// runOvsDoctor appends raw-OVS diagnostics to a doctor run (OVS-SPEC §10,
// issue #26): per-host daemon/datapath capability, conntrack support, and the
// per-bridge ownership classification. A bridge that also exists as an Incus
// network is flagged as a dual-ownership risk.
func runOvsDoctor(ctx context.Context, svc provider.Driver, cfg *config.OvsConfig, checks *[]string, warnings *[]string) {
	if cfg == nil || len(cfg.Bridges) == 0 {
		return
	}
	status, err := newOvsStatusProbe(cfg).Status(ctx)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("raw OVS status probe failed: %v", err))
		*checks = append(*checks, "[WARN] provider raw OVS capability (probe failed)")
		return
	}
	for _, host := range status.Hosts {
		name := host.Host
		if name == "" {
			name = "local"
		}
		switch {
		case !host.Available:
			*warnings = append(*warnings, fmt.Sprintf("raw OVS host %q is unavailable: %s", name, host.Error))
			*checks = append(*checks, fmt.Sprintf("[WARN] raw OVS host %s (unavailable)", name))
		case !host.Conntrack && isConntrackUnknown(host.Warnings):
			// The probe could not determine the capability (no datapath yet, a
			// timed-out dump, or an unusable control channel): say so instead of
			// asserting that ct_state flows will not enforce.
			unknown, _ := conntrackUnknownWarning(host.Warnings)
			unknown = strings.ReplaceAll(unknown, "\n", " ")
			*checks = append(*checks, fmt.Sprintf("[INFO] raw OVS host %s (%s, datapath conntrack unknown — %s)", name, host.Version, unknown))
			*warnings = append(*warnings, fmt.Sprintf("raw OVS host %q: %s", name, unknown))
		case !host.Conntrack:
			*checks = append(*checks, fmt.Sprintf("[INFO] raw OVS host %s (%s, no datapath conntrack — ct_state flows will not enforce)", name, host.Version))
		default:
			*checks = append(*checks, fmt.Sprintf("[OK] raw OVS host %s (%s, datapath conntrack available)", name, host.Version))
		}
		managed := 0
		for _, bridge := range host.Bridges {
			if bridge.Ownership == ovs.OwnershipLxm {
				managed++
			}
		}
		if managed > 0 {
			*checks = append(*checks, fmt.Sprintf("[OK] raw OVS ownership on %s: %d lxm-managed bridge(s)", name, managed))
		}
		// Surface probe warnings so a partially usable host is never silent. The
		// conntrack warning was already reported above via the verdict.
		for _, warning := range host.Warnings {
			if _, isConntrack := conntrackUnknownWarning([]string{warning}); isConntrack {
				continue
			}
			*warnings = append(*warnings, fmt.Sprintf("raw OVS host %q: %s", name, warning))
		}
	}

	// Dual-ownership check against Incus-managed networks: a bridge may be
	// Incus-managed or lxm-managed, never both (OVS-SPEC §2).
	if svc != nil {
		if nets, err := svc.GetNetworks(ctx); err == nil {
			for _, netw := range nets {
				if netw.Type != "bridge" || netw.Config["bridge.driver"] != "openvswitch" {
					continue
				}
				for _, declared := range cfg.Bridges {
					if declared.Name == netw.Name {
						*warnings = append(*warnings, fmt.Sprintf("bridge %q is both an Incus-managed OVS network (bridge.driver=openvswitch) and declared in ovs.bridges[]; a bridge must have exactly one owner", declared.Name))
						*checks = append(*checks, "[WARN] raw OVS ownership conflict")
					}
				}
			}
		}
	}

}
