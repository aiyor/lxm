package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/ovs"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/spf13/cobra"
)

// newOvsCmd exposes raw OVS ownership/reconciliation inspection (OVS-SPEC,
// issue #26). Nothing here connects to the Incus/LXD provider: the raw-OVS
// provider talks to ovs-vsctl/ovs-ofctl/ip through its own local-or-ssh
// transport, so these commands work without a provider configured.
func newOvsCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ovs",
		Short: "Inspect raw Open vSwitch state that lxm owns (bridges, flows, L3, SPAN)",
		Long: "Inspect raw Open vSwitch state declared under the fleet-scoped ovs: block.\n\n" +
			"lxm owns the OVS objects it creates (bridges marked other-config:lxm-managed=true and\n" +
			"flows in its cookie range) and never touches foreign flows. See OVS-SPEC.md.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newOvsStatusCmd(opts, ctx, stdout, stderr, logger))
	cmd.AddCommand(newOvsPlanCmd(opts, ctx, stdout, stderr, logger))
	return cmd
}

// ovsHostNameRe mirrors the ovs.hosts key grammar validated by config.NormalizeOvs.
var ovsHostNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,30}$`)

// newOvsStatusCmd reports daemon/datapath capability and per-bridge ownership
// classification. It is the raw-OVS doctor surface (OVS-SPEC §10).
func newOvsStatusCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	var hostFlags []string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Report OVS version, datapath capabilities and bridge ownership",
		Long: "Probe each OVS host with ovs-vsctl/ovs-dpctl and classify every bridge as\n" +
			"lxm-managed (carries the lxm marker) or unmanaged (ownership unknown from OVS alone).\n" +
			"Without --hosts the local machine is probed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.format != "text" && opts.format != "json" {
				return &exitError{code: 2, err: fmt.Errorf("invalid format %q, expected text|json", opts.format)}
			}
			hosts, err := parseOvsHostFlags(hostFlags)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			status, err := newOvsStatusProbe(&config.OvsConfig{Hosts: hosts}).Status(ctx)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("collecting raw OVS status: %w", err)}
			}
			warnings := ovsStatusWarnings(status)
			if opts.format == "json" {
				lastComputedPlan = &plan.Plan{
					Schema:   "lxm/plan/v1",
					Checks:   ovsStatusChecks(status),
					Warnings: warnings,
				}
			} else {
				printOvsStatus(stdout, status)
				for _, warning := range warnings {
					fmt.Fprintf(stderr, "Warning: %s\n", warning)
				}
			}
			if !ovsAnyHostAvailable(status) {
				return &exitError{code: 4, err: errors.New("no OVS host available (install openvswitch-switch or fix the ssh transport)")}
			}
			_ = logger
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&hostFlags, "hosts", nil, "OVS host mapping NAME=TARGET, repeatable (TARGET: local or ssh://[user@]host[:port])")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

// parseOvsHostFlags parses repeated --hosts NAME=TARGET values into an
// ovs.hosts map, rejecting malformed usage with exit code 2.
func parseOvsHostFlags(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	hosts := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		name, target, ok := strings.Cut(pair, "=")
		if !ok || name == "" || target == "" {
			return nil, fmt.Errorf("--hosts %q must be NAME=TARGET", pair)
		}
		if !ovsHostNameRe.MatchString(name) {
			return nil, fmt.Errorf("--hosts %q: invalid host name %q (allowed: [a-zA-Z][a-zA-Z0-9_-]{0,30})", pair, name)
		}
		if target != "local" && !strings.HasPrefix(target, "ssh://") {
			return nil, fmt.Errorf("--hosts %q: target must be 'local' or 'ssh://[user@]host[:port]'", pair)
		}
		if _, duplicate := hosts[name]; duplicate {
			return nil, fmt.Errorf("--hosts %q: host %q declared twice", pair, name)
		}
		hosts[name] = target
	}
	return hosts, nil
}

// ovsAnyHostAvailable reports whether at least one probed host answered.
func ovsAnyHostAvailable(status *ovs.Status) bool {
	for _, host := range status.Hosts {
		if host.Available {
			return true
		}
	}
	return false
}

// ovsStatusWarnings collects per-host warnings (e.g. ovs-dpctl failures) in a
// deterministic order.
func ovsStatusWarnings(status *ovs.Status) []string {
	warnings := make([]string, 0)
	for _, host := range status.Hosts {
		for _, warning := range host.Warnings {
			warnings = append(warnings, ovsHostLabel(host.Host)+": "+warning)
		}
	}
	return warnings
}

// ovsStatusChecks projects the status report onto the plan.CheckResult schema
// so `--format json` emits it inside the standard lxm result envelope.
func ovsStatusChecks(status *ovs.Status) []plan.CheckResult {
	checks := make([]plan.CheckResult, 0)
	for _, host := range status.Hosts {
		label := ovsHostLabel(host.Host)
		check := plan.CheckResult{Name: "ovs:" + label, Kind: "ovs", Status: plan.CheckOK}
		switch {
		case !host.Available:
			check.Status = plan.CheckSkip
			check.Message = "unavailable: " + host.Error
		default:
			parts := []string{host.Version}
			if len(host.Datapaths) > 0 {
				parts = append(parts, "datapath="+strings.Join(host.Datapaths, ","))
			}
			if host.Conntrack {
				parts = append(parts, "conntrack=yes")
			} else {
				parts = append(parts, "conntrack=no")
			}
			check.Message = strings.Join(parts, "; ")
		}
		checks = append(checks, check)
		for _, bridge := range host.Bridges {
			bridgeCheck := plan.CheckResult{
				Name:   "ovs:" + label + "/" + bridge.Name,
				Kind:   "ovs",
				Status: plan.CheckOK,
			}
			parts := []string{"ownership=" + bridge.Ownership}
			if bridge.FailMode != "" {
				parts = append(parts, "fail_mode="+bridge.FailMode)
			}
			if bridge.DatapathID != "" {
				parts = append(parts, "datapath_id="+bridge.DatapathID)
			}
			if bridge.Note != "" {
				parts = append(parts, bridge.Note)
			}
			bridgeCheck.Message = strings.Join(parts, "; ")
			checks = append(checks, bridgeCheck)
		}
	}
	return checks
}

// ovsHostLabel renders an ovs.hosts key for human output.
func ovsHostLabel(host string) string {
	if host == "" || host == ovs.LocalHost {
		return "local"
	}
	return host
}

// printOvsStatus renders the human-readable status report.
func printOvsStatus(w io.Writer, status *ovs.Status) {
	fmt.Fprintln(w, "Raw OVS status:")
	for _, host := range status.Hosts {
		target := host.Target
		if target == "" {
			target = "local"
		}
		if !host.Available {
			fmt.Fprintf(w, "  [SKIP] %s (%s): unavailable: %s\n", ovsHostLabel(host.Host), target, host.Error)
			continue
		}
		version := host.Version
		if version == "" {
			version = "ovs-vsctl responded"
		}
		fmt.Fprintf(w, "  [OK]   %s (%s): %s\n", ovsHostLabel(host.Host), target, version)
		if len(host.Datapaths) > 0 {
			fmt.Fprintf(w, "         datapath: %s\n", strings.Join(host.Datapaths, ", "))
		}
		if len(host.DatapathTypes) > 0 {
			fmt.Fprintf(w, "         datapath types: %s\n", strings.Join(host.DatapathTypes, ", "))
		}
		if len(host.DatapathCapabilities) > 0 {
			fmt.Fprintf(w, "         datapath capabilities: %s\n", strings.Join(host.DatapathCapabilities, ", "))
		}
		fmt.Fprintf(w, "         conntrack: %s\n", ovsYesNo(host.Conntrack))
		if len(host.Bridges) == 0 {
			fmt.Fprintln(w, "         bridges: none")
			continue
		}
		fmt.Fprintln(w, "         bridges:")
		for _, bridge := range host.Bridges {
			detail := []string{bridge.Ownership}
			if bridge.FailMode != "" {
				detail = append(detail, "fail_mode="+bridge.FailMode)
			}
			if bridge.DatapathID != "" {
				detail = append(detail, "datapath_id="+bridge.DatapathID)
			}
			line := fmt.Sprintf("           %s [%s]", bridge.Name, strings.Join(detail, " "))
			if bridge.Note != "" {
				line += " — " + bridge.Note
			}
			fmt.Fprintln(w, line)
		}
	}
}

func ovsYesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

// newOvsPlanCmd computes the raw-OVS reconciliation plan (OVS-SPEC §9). It is
// always read-only; the global --dry-run flag is accepted as a no-op.
func newOvsPlanCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	var hostFlags []string
	cmd := &cobra.Command{
		Use:   "plan <file|dir>",
		Short: "Compute the raw-OVS reconciliation plan without applying it",
		Long: "Load manifests, union their ovs: blocks, observe live OVS state over the\n" +
			"configured transport and print the reconciliation steps. No live state is mutated;\n" +
			"--dry-run is accepted as a no-op. Applying raw-OVS state is performed by lxm apply.\n\n" +
			"--hosts NAME=TARGET overrides the target of a host declared in ovs.hosts (the same NAME\n" +
			"key concept as lxm ovs status), for example to point a lab manifest at a reachable node.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.format != "text" && opts.format != "json" {
				return &exitError{code: 2, err: fmt.Errorf("invalid format %q, expected text|json", opts.format)}
			}
			hostOverrides, err := parseOvsHostFlags(hostFlags)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			target := args[0]
			if _, statErr := os.Stat(target); statErr != nil {
				return &exitError{code: 5, err: fmt.Errorf("target %q not found: %w", target, statErr)}
			}
			configFiles, err := discoverYAMLFiles(target, opts.includeHidden, logger)
			if err != nil || len(configFiles) == 0 {
				return &exitError{code: 5, err: fmt.Errorf("no manifests found in target %q", target)}
			}

			var loaded []*config.Config
			for _, configFile := range configFiles {
				conf, err := config.LoadConfig(configFile)
				if err != nil {
					return &exitError{code: 3, err: fmt.Errorf("loading manifest %q: %w", configFile, err)}
				}
				if err := conf.Validate(filepath.Dir(configFile)); err != nil {
					return &exitError{code: 3, err: fmt.Errorf("config validation %q: %w", configFile, err)}
				}
				loaded = append(loaded, conf)
			}

			// Fleet-scoped union + the Incus-managed XOR lxm-managed
			// ownership invariant (OVS-SPEC §2.2).
			unioned, err := config.CollectOvs(loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}
			if unioned == nil || len(unioned.Bridges) == 0 {
				if opts.format == "text" {
					fmt.Fprintf(stdout, "No ovs: bridges declared in %s; nothing to reconcile.\n", target)
				}
				return nil
			}

			// --hosts override (PR-review finding F2): the manifest declares the
			// logical host keys; the flag retargets an address without editing
			// the manifest, matching `lxm ovs status --hosts` semantics.
			if len(hostOverrides) > 0 {
				if unioned.Hosts == nil {
					unioned.Hosts = make(map[string]string, len(hostOverrides))
				}
				for name, target := range hostOverrides {
					unioned.Hosts[name] = target
				}
			}

			manager := newOvsManager(unioned)
			steps, err := manager.Plan(ctx)
			if err != nil {
				var configErr *ovs.ConfigError
				if errors.As(err, &configErr) {
					return &exitError{code: 3, err: err}
				}
				return &exitError{code: 4, err: fmt.Errorf("computing raw OVS plan: %w", err)}
			}
			warnings := ovs.CollectWarnings(steps)
			lastComputedPlan = &plan.Plan{
				Schema:   "lxm/plan/v1",
				OVSSteps: steps,
				Warnings: warnings,
			}

			if opts.format == "text" {
				printOvsPlan(stdout, steps)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().StringArrayVar(&hostFlags, "hosts", nil, "Override an ovs.hosts target as NAME=TARGET, repeatable (TARGET: local or ssh://[user@]host[:port])")
	return cmd
}

// printOvsPlan renders raw-OVS steps deterministically. Changed steps are
// marked with "*"; observational steps ("-") only carry warnings and are never
// applied.
func printOvsPlan(w io.Writer, steps []plan.OVSStep) {
	changed := 0
	for _, step := range steps {
		if step.Changed {
			changed++
		}
	}
	fmt.Fprintf(w, "Raw OVS plan: %d change(s), %d step(s)\n", changed, len(steps))
	for _, step := range steps {
		marker := "-"
		if step.Changed {
			marker = "*"
		}
		location := "local"
		if step.Host != "" {
			location = fmt.Sprintf("member %s", step.Host)
		}
		fmt.Fprintf(w, "  %s %s %s (%s)", marker, step.Kind, step.Bridge, location)
		if step.Summary != "" {
			fmt.Fprintf(w, ": %s", step.Summary)
		}
		fmt.Fprintln(w)
		for _, warning := range step.Warnings {
			fmt.Fprintf(w, "      warning: %s\n", warning)
		}
	}
}
