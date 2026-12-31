package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/spf13/cobra"
)

type cmdOptions struct {
	dryRun         bool
	debug          bool
	wait           bool
	force          bool
	includeHidden  bool
	groupFilters   []string
	excludeFilters []string

	// Provider & Remote Targeting flags
	provider string
	remote   string
	target   string
	project  string

	// Subcommand flags
	nameFilter string
	renameTo   string
	prune      bool
	noStart    bool
	format     string
	runAs      string
	envVars    []string
	prefix     string
	inPlace    bool
	skipRemote bool
	jobs       int

	// Non-interactive approval (issue #25): --yes/--auto-approve or
	// LXM_AUTO_APPROVE=1; destructive plans are confirmed interactively when
	// stdin is a terminal and this is false.
	autoApprove bool

	// quietWarnings suppresses text-mode `Warning:` lines (issue #47 D4). The
	// JSON warnings array and exit codes are unaffected.
	quietWarnings bool

	// offline forces a daemon-less preview for plan/diff (issue #71): the plan
	// is computed from manifests only and marked plan.offline in JSON.
	offline bool
	// expectPlanSHA256 binds `apply` to a previously reviewed plan digest
	// (issue #71). A mismatch aborts before any mutation.
	expectPlanSHA256 string
}

type serviceGetter func() (provider.Driver, error)

func newRootCmd(ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) (*cobra.Command, *cmdOptions) {
	opts := &cmdOptions{}

	rootCmd := &cobra.Command{
		Use:           "lxm",
		Short:         "Declarative Incus/LXD dev fleet manager",
		Long:          "lxm is a tool for declarative reconciliation and management of Incus and LXD development container and VM fleets.",
		Version:       fmt.Sprintf("%s (commit: %s, built: %s)", version, commit, date),
		SilenceErrors: true,
		SilenceUsage:  true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			fmtLower := strings.ToLower(opts.format)
			if fmtLower != "" && fmtLower != "text" && fmtLower != "json" {
				return &exitError{code: 2, err: fmt.Errorf("invalid format %q, expected text|json", opts.format)}
			}
			if opts.debug {
				logLevelVar.Set(slog.LevelDebug)
				logger.Debug("Debug mode enabled. Verbose logging activated.")
			} else {
				logLevelVar.Set(slog.LevelInfo)
			}
			if opts.dryRun {
				logger.Info("Dry-run mode enabled. No changes will be made.")
			}
			// LXM_AUTO_APPROVE=1 is the environment equivalent of --yes
			// (issue #25); explicit flags still win.
			if v := os.Getenv("LXM_AUTO_APPROVE"); v != "" {
				if v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes") {
					opts.autoApprove = true
				}
			}
			if opts.wait {
				logger.Info("Wait mode enabled. Will wait for cloud-init to finish.")
			}
			if opts.force {
				logger.Info("Force mode enabled. Will re-run recipes even if hashes match.")
			}
			if opts.quietWarnings {
				logger.Debug("Quiet warnings mode enabled; text warning lines are suppressed.")
			}
			if opts.includeHidden {
				logger.Info("Including hidden (_-prefixed) config files.")
			}
			if len(opts.groupFilters) > 0 {
				logger.Info("Group filter enabled", "groups", opts.groupFilters)
			}
			if len(opts.excludeFilters) > 0 {
				logger.Info("Exclude group filter enabled", "exclude", opts.excludeFilters)
			}
			if opts.provider != "" {
				logger.Debug("Provider target specified", "provider", opts.provider)
			}
			if opts.remote != "" {
				logger.Debug("Remote target specified", "remote", opts.remote)
			}
			if opts.target != "" {
				logger.Debug("Cluster member target specified", "target", opts.target)
			}
			if opts.project != "" {
				logger.Debug("Project target specified", "project", opts.project)
			}
			return nil
		},
	}

	pf := rootCmd.PersistentFlags()
	pf.BoolVar(&opts.dryRun, "dry-run", false, "Show what would change without applying")
	pf.BoolVar(&opts.debug, "debug", false, "Show verbose output")
	pf.BoolVar(&opts.wait, "wait", false, "Wait for cloud-init to finish")
	pf.BoolVar(&opts.force, "force", false, "Re-run recipes even if hashes match, and allow destructive recreate/rebuild gates")
	pf.BoolVar(&opts.includeHidden, "include-hidden", false, "Include _-prefixed base config files")
	pf.BoolVar(&opts.quietWarnings, "quiet-warnings", false, "Suppress warning lines in text output (warnings stay in --format json)")
	pf.StringVar(&opts.format, "format", "text", "Output format (text, json)")
	pf.StringSliceVarP(&opts.groupFilters, "group", "g", nil, "Filter to instances matching ANY tag (OR)")
	pf.StringSliceVar(&opts.excludeFilters, "exclude-group", nil, "Exclude instances matching ANY tag (OR)")

	pf.StringVar(&opts.provider, "provider", "", "Provider type for this invocation (incus, lxd, auto); overrides every manifest")
	pf.StringVar(&opts.remote, "remote", "", "Remote for this invocation, from remotes.yaml; overrides every manifest")
	pf.StringVar(&opts.target, "target", "", "Cluster member node for this invocation; overrides every manifest's target:")
	pf.StringVar(&opts.project, "project", "", "Project for this invocation; overrides every manifest")

	registerCommands(rootCmd, opts, ctx, stdout, stderr, getSvc, logger)

	return rootCmd, opts
}
