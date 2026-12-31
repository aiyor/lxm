package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/fleet"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/ovs"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/ports"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/common"
	"github.com/aiyor/lxm/internal/provider/remote"
	"github.com/aiyor/lxm/internal/recipe"
	"github.com/aiyor/lxm/internal/sockets"
	"github.com/spf13/cobra"
)

func registerCommands(rootCmd *cobra.Command, opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) {
	rootCmd.AddCommand(newApplyCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newPlanCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newDiffCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newListCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newStatusCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newInitCmd(opts, ctx, stdout, stderr, logger))
	rootCmd.AddCommand(newRunCmd(opts, stdout, getSvc, logger, remote.ResolveDriver))
	rootCmd.AddCommand(newScriptCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newSnapshotCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newRollbackCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newSSHCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newShellCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newIncludeCmd(opts, ctx, stdout, stderr, logger))
	rootCmd.AddCommand(newCompileCmd(opts, ctx, stdout, stderr, logger))
	rootCmd.AddCommand(newDoctorCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newDiskCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newVSwitchCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newRemoteCmd(opts, ctx, stdout, stderr, logger))
	rootCmd.AddCommand(newImageCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newFileCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newVerifyCmd(opts, ctx, stdout, stderr, getSvc, logger))
	rootCmd.AddCommand(newOvsCmd(opts, ctx, stdout, stderr, logger))
}

func newApplyCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apply <file|dir>",
		Short: "Reconcile desired state (manifests) against live instances",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			info, err := os.Stat(target)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("target %q not found: %w", target, err)}
			}

			if opts.prune && !info.IsDir() {
				return &exitError{code: 2, err: fmt.Errorf("--prune is only allowed on directory targets")}
			}

			if opts.renameTo != "" && info.IsDir() {
				return &exitError{code: 2, err: fmt.Errorf("--rename-to is only allowed on single-file targets")}
			}

			configFiles, err := discoverYAMLFiles(target, opts.includeHidden, logger)
			if err != nil || len(configFiles) == 0 {
				return &exitError{code: 5, err: fmt.Errorf("no YAML manifests found in target %q", target)}
			}

			var loaded []*config.Config
			for _, configFile := range configFiles {
				conf, err := config.LoadConfig(configFile)
				if err != nil {
					return &exitError{code: 3, err: fmt.Errorf("loading manifest %q: %w", configFile, err)}
				}
				configBaseDir := filepath.Dir(configFile)
				if err := conf.Validate(configBaseDir); err != nil {
					return &exitError{code: 3, err: fmt.Errorf("config validation %q: %w", configFile, err)}
				}

				if opts.wait {
					conf.WaitPolicy.Required = true
				}
				loaded = append(loaded, conf)
			}

			if err := config.ValidateFleetVolumes(loaded); err != nil {
				return &exitError{code: 3, err: err}
			}
			portWarnings, err := config.ValidateFleetPorts(loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}
			socketWarnings, err := config.ValidateFleetSockets(loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}

			sel, err := fleet.NewSelector(fleet.SelectorOpts{
				Groups:        opts.groupFilters,
				ExcludeGroups: opts.excludeFilters,
				Name:          opts.nameFilter,
			})
			if err != nil {
				return &exitError{code: 2, err: err}
			}

			selectedConfigs, err := sel.FilterConfigs(loaded)
			if err != nil {
				return &exitError{code: 5, err: err}
			}
			if err := config.ValidateFleetMountScopes(selectedConfigs, loaded); err != nil {
				return &exitError{code: 3, err: err}
			}

			if opts.renameTo != "" && !info.IsDir() {
				for _, conf := range selectedConfigs {
					conf.Name = opts.renameTo
				}
			}

			svc, err := resolveFleetService(getSvc, selectedConfigs, opts, remote.ResolveDriver)
			if err != nil {
				if isFleetConflict(err) {
					return &exitError{code: 3, err: err}
				}
				return &exitError{code: 4, err: err}
			}

			// Mount sources live on the member that runs the instance, not
			// necessarily on this machine (issue #53). Validate locally only
			// when placement is provably local; otherwise warn and let the
			// provider enforce it. Skip the provider identity probes entirely
			// when no selected manifest mounts anything.
			var mountWarnings []string
			if fleetHasMountSources(selectedConfigs) {
				var mountErr error
				mountWarnings, mountErr = validateFleetMountSources(selectedConfigs, resolveMountPlacement(ctx, svc, opts, selectedConfigs))
				if mountErr != nil {
					return mountErr
				}
			}
			mountWarnings = append(mountWarnings, config.SharedWritableMountWarnings(selectedConfigs)...)

			if err := checkDiskExtensions(svc, selectedConfigs); err != nil {
				return err
			}
			if err := checkSocketExtensions(svc, selectedConfigs); err != nil {
				return err
			}

			liveSnapshots, liveVolumes, err := fetchLiveSnapshots(ctx, svc, selectedConfigs)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("fetching live instance state: %w", err)}
			}

			// Effective image-remotes registry (builtins ∪ declared union) and
			// the live local-alias inventory drive the remote:alias fetch
			// decision (§4.1/§4.3). A failed inventory probe is fatal here:
			// an empty inventory would plan redundant pulls for every cached
			// remote image (M1).
			imageRemotes, err := config.EffectiveImageRemotesForProvider(resolveProviderType(opts, svc, loaded), loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}
			imageAliases, err := fetchImageAliases(ctx, svc)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("listing local image aliases: %w", err)}
			}

			reconciler := plan.NewReconcilerWithProvider(resolveProviderType(opts, svc, loaded))
			hasRebuild := svc.HasExtension("instances_rebuild")

			combinedPlan := &plan.Plan{
				Schema:   "lxm/plan/v1",
				Steps:    []plan.Step{},
				Warnings: append([]string(nil), mountWarnings...),
			}

			for _, conf := range selectedConfigs {
				p, err := reconciler.Compute(conf, liveSnapshots, liveVolumes, imageAliases, imageRemotes, hasRebuild)
				if err != nil {
					return planComputeError(err)
				}
				combinedPlan.Steps = append(combinedPlan.Steps, p.Steps...)
				combinedPlan.Warnings = append(combinedPlan.Warnings, p.Warnings...)
			}

			// Fleet-scoped network reconciliation (full loaded set, §7.2/§7.4).
			netReconciler, netOK := reconciler.(plan.NetworkReconciler)
			if !netOK {
				return &exitError{code: 1, err: fmt.Errorf("reconciler does not support network operations (network_policy unavailable)")}
			}
			netPlan, netWarnings, netErr := computeNetworkPlan(ctx, svc, loaded, netReconciler)
			if netErr != nil {
				return netErr
			}
			combinedPlan.NetworkSteps = append(combinedPlan.NetworkSteps, netPlan.Steps...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, netWarnings...)

			// Raw Open vSwitch reconciliation (OVS-SPEC §5, issue #26): the
			// ovs: block is lxm-owned host-local state, reconciled separately
			// from Incus-managed networks.
			_, ovsSteps, ovsMgr, ovsErr := planOvs(ctx, loaded)
			if ovsErr != nil {
				return ovsErr
			}
			combinedPlan.OVSSteps = append(combinedPlan.OVSSteps, ovsSteps...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, ovs.CollectWarnings(ovsSteps)...)

			// Fleet-scoped host routes (ROUTES-SPEC §5, issue #46). They are
			// executed by the apply executor after the network phase and
			// before instance steps; a failure aborts before instance
			// mutation.
			_, routeSteps, routeWarnings, routeMgr, _, routeErr := planHostRoutes(ctx, svc, loaded)
			if routeErr != nil {
				return routeErr
			}
			combinedPlan.RouteSteps = append(combinedPlan.RouteSteps, routeSteps...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, routeWarnings...)

			if opts.prune && info.IsDir() && svc != nil {
				inv, err := fleet.GetInventory(ctx, svc)
				if err == nil && inv != nil {
					orphans := fleet.FindOrphans(inv.Instances, loaded, sel)
					for _, orphan := range orphans {
						orphanETag := ""
						if snap, ok := liveSnapshots[orphan.Name]; ok {
							orphanETag = snap.ETag
						}
						orphanStep := plan.Step{
							Container: orphan.Name,
							Action:    "delete",
							Changed:   true,
							ETag:      orphanETag,
							Diff: []plan.FieldDiff{
								{Field: "status", Old: "present", New: "absent"},
							},
						}
						combinedPlan.Steps = append(combinedPlan.Steps, orphanStep)
					}
				}
			}

			combinedPlan.Warnings = append(combinedPlan.Warnings, portWarnings...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, socketWarnings...)
			if svc != nil {
				combinedPlan.Warnings = append(combinedPlan.Warnings, plan.DetectListenerHandoffs(loaded, liveSnapshots, combinedPlan.Steps)...)
			}

			// Static routing/topology checks from the declared intent
			// (ROUTING-SPEC §5.1). Advisory only: they never change the plan.
			appendStaticChecks(combinedPlan, loaded)
			// Member-homed segments (issue #45): warn when a live instance sits
			// on a different cluster member than the segment's home.
			combinedPlan.Warnings = append(combinedPlan.Warnings, memberSegmentPlacementWarnings(loaded, liveSnapshots)...)

			lastPlanDetails = finalizePlanSummary(combinedPlan)
			lastComputedPlan = combinedPlan

			combinedPlan.Targeting = effectivePlanTargeting(opts, selectedConfigs)
			combinedPlan.Force = opts != nil && opts.force
			// Plan-digest binding (issue #71): compute the digest of the plan
			// apply is about to execute, and — when the caller passed
			// --expect-plan-sha256 — refuse to mutate anything unless it
			// matches the reviewed plan.
			if err := finalizePlanDigest(combinedPlan); err != nil {
				return err
			}
			if opts.expectPlanSHA256 != "" {
				// --no-start has no plan-side equivalent (plan cannot preview a
				// post-apply power suppression), so binding it would be a silent
				// bypass: a reviewed "start" digest would execute without the
				// start. Refuse the combination instead of guessing.
				if opts.noStart {
					return &exitError{code: 2, err: fmt.Errorf("--expect-plan-sha256 cannot be combined with --no-start: the reviewed plan cannot express the post-apply power suppression; re-run without --no-start or without the digest")}
				}
				if err := checkExpectedPlanDigest(opts.expectPlanSHA256, combinedPlan); err != nil {
					return err
				}
			}

			// Interactive safety gate for destructive plans (issue #25). It
			// runs after every plan step (including prune-orphan deletes) is
			// counted and before the executor mutates anything; scripts and
			// JSON consumers never see a prompt.
			if err := confirmDestructivePlan(opts, combinedPlan, stderr); err != nil {
				return err
			}

			// Raw-OVS steps run before the instance phase (bridges/flows
			// first); they are idempotent and a failure aborts before any
			// instance mutation. Dry runs execute nothing.
			if !opts.dryRun {
				if err := applyOvs(ctx, ovsMgr, ovsSteps, stdout, opts.format); err != nil {
					return err
				}
			}

			executorOpts := make([]apply.ExecutorOption, 0, 1)
			if routeMgr != nil {
				executorOpts = append(executorOpts, apply.WithRouteApplier(hostRoutesApplier{mgr: routeMgr}))
			}
			executor := apply.NewExecutor(svc, executorOpts...)
			concurrency := opts.jobs
			if concurrency <= 0 {
				concurrency = 5
			}
			report, applyErr := executor.Apply(ctx, combinedPlan, apply.ApplyOpts{
				Jobs:         concurrency,
				DryRun:       opts.dryRun,
				Force:        opts.force,
				Prune:        opts.prune,
				IsSingleFile: !info.IsDir(),
				NoStart:      opts.noStart,
			})
			lastApplyReport = report

			if applyErr != nil {
				if opts.format == "text" {
					printWarnings(stderr, combinedPlan.Warnings, opts.quietWarnings)
					if report != nil {
						printWarnings(stderr, report.Warnings, opts.quietWarnings)
					}
				}
				return &exitError{code: 1, err: applyErr}
			}

			if report != nil && report.ExitCode != 0 {
				if opts.format == "text" {
					printWarnings(stderr, combinedPlan.Warnings, opts.quietWarnings)
					printWarnings(stderr, report.Warnings, opts.quietWarnings)
				}
				errMsg := "apply failed"
				if len(report.Errors) > 0 {
					errMsg = report.Errors[0].Message
				}
				return &exitError{code: report.ExitCode, err: errors.New(errMsg)}
			}

			if opts.format == "text" && report != nil {
				netCount := len(report.NetworkResults)
				fmt.Fprintln(stdout, formatApplySummaryLine(report, netCount, opts.dryRun, len(combinedPlan.RouteSteps), countChangedRouteSteps(combinedPlan.RouteSteps)))
				printWarnings(stderr, combinedPlan.Warnings, opts.quietWarnings)
				printWarnings(stderr, report.Warnings, opts.quietWarnings)
				if len(combinedPlan.Checks) > 0 {
					fmt.Fprintln(stdout, "Checks:")
					printChecks(stdout, combinedPlan.Checks)
				}
				fmt.Fprintf(stdout, "Plan SHA-256: %s\n", combinedPlan.SHA256)
			}

			// Live data-plane assertions (ROUTING-SPEC §5.2): run once the
			// fleet has converged. They are observations, not rollbacks — a
			// failure fails the command (exit 1) but leaves the applied state
			// in place, and `lxm verify` re-runs them without touching
			// anything. Dry runs make no probes.
			if !opts.dryRun {
				if err := runLiveChecks(ctx, svc, loaded, combinedPlan, stdout, opts.format); err != nil {
					return err
				}
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&opts.nameFilter, "name", "", "Filter instance name by pattern")
	cmd.Flags().StringVar(&opts.renameTo, "rename-to", "", "Rename instance (single-file target only)")
	cmd.Flags().BoolVar(&opts.prune, "prune", false, "Garbage-collect orphaned managed instances (deletes instances with user.lxm.managed=true missing from target dir)")
	cmd.Flags().BoolVar(&opts.noStart, "no-start", false, "Do not start stopped instances after apply")
	cmd.Flags().IntVarP(&opts.jobs, "jobs", "j", 5, "Number of concurrent instance operations")
	cmd.Flags().BoolVarP(&opts.autoApprove, "yes", "y", false, "Approve the plan without the interactive confirmation gate (destructive plans only); equivalent to --auto-approve")
	cmd.Flags().BoolVar(&opts.autoApprove, "auto-approve", false, "Approve the plan without the interactive confirmation gate (alias of --yes)")
	cmd.Flags().StringVar(&opts.expectPlanSHA256, "expect-plan-sha256", "", "Abort before mutating unless the fresh plan's SHA-256 matches this reviewed digest")
	return cmd
}

func newPlanCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plan <file|dir>",
		Short: "Compute and print the reconciliation Plan without mutating live state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.format != "text" && opts.format != "json" {
				return &exitError{code: 2, err: fmt.Errorf("invalid format %q, expected text|json", opts.format)}
			}

			target := args[0]
			info, err := os.Stat(target)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("target %q not found: %w", target, err)}
			}

			if opts.prune && !info.IsDir() {
				return &exitError{code: 2, err: fmt.Errorf("--prune is only allowed on directory targets")}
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
				configBaseDir := filepath.Dir(configFile)
				if err := conf.Validate(configBaseDir); err != nil {
					return &exitError{code: 3, err: fmt.Errorf("config validation %q: %w", configFile, err)}
				}
				loaded = append(loaded, conf)
			}

			if err := config.ValidateFleetVolumes(loaded); err != nil {
				return &exitError{code: 3, err: err}
			}
			portWarnings, err := config.ValidateFleetPorts(loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}
			socketWarnings, err := config.ValidateFleetSockets(loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}

			sel, err := fleet.NewSelector(fleet.SelectorOpts{
				Groups:        opts.groupFilters,
				ExcludeGroups: opts.excludeFilters,
				Name:          opts.nameFilter,
			})
			if err != nil {
				return &exitError{code: 2, err: err}
			}

			selectedConfigs, err := sel.FilterConfigs(loaded)
			if err != nil {
				return &exitError{code: 5, err: err}
			}
			if err := config.ValidateFleetMountScopes(selectedConfigs, loaded); err != nil {
				return &exitError{code: 3, err: err}
			}

			preview, err := preparePreviewLiveState(ctx, getSvc, selectedConfigs, opts, remote.ResolveDriver, 2)
			if err != nil {
				return err
			}
			svc := preview.svc
			liveSnapshots := preview.liveSnapshots
			liveVolumes := preview.liveVolumes
			hasRebuild := preview.hasRebuild
			if liveSnapshots == nil {
				liveSnapshots = make(map[string]*plan.InstanceSnapshot)
			}
			if liveVolumes == nil {
				liveVolumes = make(map[string]map[string]*provider.StorageVolume)
			}

			// Mount sources are member-relative (issue #53): validate locally
			// only when placement is provably this machine, otherwise warn and
			// leave enforcement to the provider. Skip the provider identity
			// probes entirely when no selected manifest mounts anything.
			var mountWarnings []string
			if fleetHasMountSources(selectedConfigs) {
				var mountErr error
				mountWarnings, mountErr = validateFleetMountSources(selectedConfigs, resolveMountPlacement(ctx, svc, opts, selectedConfigs))
				if mountErr != nil {
					return mountErr
				}
			}
			mountWarnings = append(mountWarnings, config.SharedWritableMountWarnings(selectedConfigs)...)

			provType := resolveProviderType(opts, svc, loaded)
			reconciler := plan.NewReconcilerWithProvider(provType)
			combinedPlan := &plan.Plan{
				Schema:   "lxm/plan/v1",
				Steps:    []plan.Step{},
				Warnings: append([]string(nil), mountWarnings...),
			}

			imageRemotes, err := config.EffectiveImageRemotesForProvider(provType, loaded)
			if err != nil {
				return &exitError{code: 3, err: err}
			}
			// A reached provider whose alias inventory cannot be read is a hard
			// error (issue #71); only an explicitly/latently offline preview
			// plans remote references as uncached.
			imageAliases, aliasWarnings := fetchPreviewImageAliases(ctx, svc)
			combinedPlan.Warnings = append(combinedPlan.Warnings, aliasWarnings...)

			for _, conf := range selectedConfigs {
				p, err := reconciler.Compute(conf, liveSnapshots, liveVolumes, imageAliases, imageRemotes, hasRebuild)
				if err != nil {
					return planComputeError(err)
				}
				combinedPlan.Steps = append(combinedPlan.Steps, p.Steps...)
				combinedPlan.Warnings = append(combinedPlan.Warnings, p.Warnings...)
			}

			// Fleet-scoped network reconciliation (full loaded set, §7.2/§7.4).
			netReconciler, netOK := reconciler.(plan.NetworkReconciler)
			if !netOK {
				return &exitError{code: 1, err: fmt.Errorf("reconciler does not support network operations (network_policy unavailable)")}
			}
			netPlan, netWarnings, netErr := computeNetworkPlan(ctx, svc, loaded, netReconciler)
			if netErr != nil {
				return netErr
			}
			combinedPlan.NetworkSteps = append(combinedPlan.NetworkSteps, netPlan.Steps...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, netWarnings...)

			// Raw Open vSwitch reconciliation (OVS-SPEC §5, issue #26).
			_, ovsSteps, _, ovsErr := planOvs(ctx, loaded)
			if ovsErr != nil {
				return ovsErr
			}
			combinedPlan.OVSSteps = append(combinedPlan.OVSSteps, ovsSteps...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, ovs.CollectWarnings(ovsSteps)...)

			// Fleet-scoped host routes (ROUTES-SPEC §5, issue #46). Routes are
			// fleet-scoped state: a --target apply still plans every member.
			_, routeSteps, routeWarnings, _, routeScope, routeErr := planHostRoutes(ctx, svc, loaded)
			if routeErr != nil {
				return routeErr
			}
			combinedPlan.RouteSteps = append(combinedPlan.RouteSteps, routeSteps...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, routeWarnings...)

			if opts.prune && info.IsDir() && svc != nil {
				inv, err := fleet.GetInventory(ctx, svc)
				if err == nil && inv != nil {
					orphans := fleet.FindOrphans(inv.Instances, loaded, sel)
					for _, orphan := range orphans {
						orphanETag := ""
						if snap, ok := liveSnapshots[orphan.Name]; ok {
							orphanETag = snap.ETag
						}
						orphanStep := plan.Step{
							Container: orphan.Name,
							Action:    "delete",
							Changed:   true,
							ETag:      orphanETag,
							Diff: []plan.FieldDiff{
								{Field: "status", Old: "present", New: "absent"},
							},
						}
						combinedPlan.Steps = append(combinedPlan.Steps, orphanStep)
					}
				}
			}

			combinedPlan.Warnings = append(combinedPlan.Warnings, portWarnings...)
			combinedPlan.Warnings = append(combinedPlan.Warnings, socketWarnings...)
			if svc != nil {
				combinedPlan.Warnings = append(combinedPlan.Warnings, plan.DetectListenerHandoffs(loaded, liveSnapshots, combinedPlan.Steps)...)
			}

			// Static routing/topology checks from the declared intent
			// (ROUTING-SPEC §5.1). Advisory: they never change the plan or the
			// exit code; they exist to surface topology-shaped failures before
			// apply.
			appendStaticChecks(combinedPlan, loaded)
			// Member-homed segments (issue #45): warn when a live instance sits
			// on a different cluster member than the segment's home.
			combinedPlan.Warnings = append(combinedPlan.Warnings, memberSegmentPlacementWarnings(loaded, liveSnapshots)...)

			// `lxm plan --force` previews the forced re-run apply would do
			// (issue #48 R2). It must run before the summary is finalised so
			// summary_details.recipes_to_run counts the previewed runs.
			if opts.force {
				previewForceOnRecipes(combinedPlan)
			}

			lastPlanDetails = finalizePlanSummary(combinedPlan)
			lastComputedPlan = combinedPlan

			combinedPlan.Targeting = effectivePlanTargeting(opts, selectedConfigs)
			combinedPlan.Force = opts != nil && opts.force
			// Offline marking (issue #71): a daemon-less preview must be
			// unmistakable in both text and JSON.
			combinedPlan.Offline = preview.offline
			if combinedPlan.Offline {
				combinedPlan.Warnings = append(combinedPlan.Warnings, offlinePreviewWarning())
			}
			if err := finalizePlanDigest(combinedPlan); err != nil {
				return err
			}

			if opts.format == "text" {
				if combinedPlan.Offline {
					fmt.Fprintln(stdout, "Offline plan: live provider state was not read; existing instances are treated as absent")
				}
				fmt.Fprintln(stdout, formatPlanSummaryLine(combinedPlan.Summary, len(selectedConfigs)))
				printRecipeSection(stdout, combinedPlan.Steps)
				printTransitionsSection(stdout, combinedPlan.Steps)
				if len(combinedPlan.NetworkSteps) > 0 {
					fmt.Fprintf(stdout, "Network: %d step(s)\n", len(combinedPlan.NetworkSteps))
					for _, step := range combinedPlan.NetworkSteps {
						memberNote := ""
						if step.Member != "" {
							memberNote = fmt.Sprintf(" (segment homed on %s; network object stays cluster-wide)", step.Member)
						}
						fmt.Fprintf(stdout, "  %s %s%s\n", step.Kind, step.Name, memberNote)
						if len(step.StageMembers) > 0 {
							fmt.Fprintf(stdout, "      stage on %s (pending, member-specific config)\n", strings.Join(step.StageMembers, ", "))
						}
						if len(step.ClusterWide) > 0 {
							fmt.Fprintf(stdout, "      commit cluster-wide: %s\n", formatKeyValues(step.ClusterWide))
						}
					}
				}
				inlineWarnings := printOvsSteps(stdout, combinedPlan.OVSSteps, opts.quietWarnings)
				inlineWarnings = append(inlineWarnings, printHostRouteSteps(stdout, combinedPlan.RouteSteps, routeScope, opts.quietWarnings)...)
				printWarnings(stderr, filterWarnings(combinedPlan.Warnings, inlineWarnings), opts.quietWarnings)
				if len(combinedPlan.Checks) > 0 {
					fmt.Fprintf(stdout, "Checks: %d static\n", len(combinedPlan.Checks))
					printChecks(stdout, combinedPlan.Checks)
				}
				fmt.Fprintf(stdout, "Plan SHA-256: %s\n", combinedPlan.SHA256)
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&opts.nameFilter, "name", "", "Filter instance name")
	cmd.Flags().BoolVar(&opts.prune, "prune", false, "Garbage-collect orphaned managed instances (deletes instances with user.lxm.managed=true missing from target dir)")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().BoolVar(&opts.offline, "offline", false, "Compute a daemon-less preview from manifests only (marks the plan offline)")
	return cmd
}

func newDiffCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "diff <config-file> <instance>",
		Short: "Show Plan scoped to a single instance",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			configFile := args[0]
			instanceName := args[1]

			conf, err := config.LoadConfig(configFile)
			if err != nil {
				return &exitError{code: 3, err: fmt.Errorf("loading manifest %q: %w", configFile, err)}
			}
			if err := conf.Validate(filepath.Dir(configFile)); err != nil {
				return &exitError{code: 3, err: fmt.Errorf("config validation %q: %w", configFile, err)}
			}
			conf.Name = instanceName

			preview, err := preparePreviewLiveState(ctx, getSvc, []*config.Config{conf}, opts, remote.ResolveDriver, 4)
			if err != nil {
				return err
			}
			svc := preview.svc
			liveSnapshots := preview.liveSnapshots
			liveVolumes := preview.liveVolumes
			hasRebuild := preview.hasRebuild
			if liveSnapshots == nil {
				liveSnapshots = make(map[string]*plan.InstanceSnapshot)
			}
			if liveVolumes == nil {
				liveVolumes = make(map[string]map[string]*provider.StorageVolume)
			}

			// Mount sources are member-relative (issue #53): validate locally
			// only when placement is provably this machine, otherwise warn and
			// leave enforcement to the provider.
			var mountWarnings []string
			if fleetHasMountSources([]*config.Config{conf}) {
				var mountErr error
				mountWarnings, mountErr = validateFleetMountSources([]*config.Config{conf}, resolveMountPlacement(ctx, svc, opts, []*config.Config{conf}))
				if mountErr != nil {
					return mountErr
				}
			}

			provType := resolveProviderType(opts, svc, []*config.Config{conf})
			reconciler := plan.NewReconcilerWithProvider(provType)
			imageRemotes, err := config.EffectiveImageRemotesForProvider(provType, []*config.Config{conf})
			if err != nil {
				return &exitError{code: 3, err: err}
			}
			imageAliases, aliasWarnings := fetchPreviewImageAliases(ctx, svc)
			p, err := reconciler.Compute(conf, liveSnapshots, liveVolumes, imageAliases, imageRemotes, hasRebuild)
			if err != nil {
				return planComputeError(err)
			}
			p.Warnings = append(p.Warnings, mountWarnings...)
			p.Warnings = append(p.Warnings, aliasWarnings...)
			lastComputedPlan = p

			p.Targeting = effectivePlanTargeting(opts, []*config.Config{conf})
			p.Force = opts != nil && opts.force
			p.Offline = preview.offline
			if p.Offline {
				p.Warnings = append(p.Warnings, offlinePreviewWarning())
			}
			if err := finalizePlanDigest(p); err != nil {
				return err
			}

			if opts.format == "text" {
				if p.Offline {
					fmt.Fprintln(stdout, "Offline plan: live provider state was not read; existing instances are treated as absent")
				}
				if len(p.Steps) > 0 {
					step := p.Steps[0]
					fmt.Fprintf(stdout, "Diff for instance %s (action: %s, changed: %v):\n", instanceName, step.Action, step.Changed)
					for _, d := range step.Diff {
						fmt.Fprintf(stdout, "  - %s: old=%v -> new=%v\n", d.Field, d.Old, d.New)
					}
					// Recipe drift is invisible in Step.Action by design, so
					// `diff` prints the same recipe section as `plan` even when
					// the instance action is noop (issue #48 R1).
					printRecipeSection(stdout, p.Steps)
				}
				printTransitionsSection(stdout, p.Steps)
				printWarnings(stderr, p.Warnings, opts.quietWarnings)
				fmt.Fprintf(stdout, "Plan SHA-256: %s\n", p.SHA256)
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().BoolVar(&opts.offline, "offline", false, "Compute a daemon-less preview from manifests only (marks the plan offline)")
	return cmd
}

func newListCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List fleet inventory (managed instances and live state)",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.format != "text" && opts.format != "json" {
				return &exitError{code: 2, err: fmt.Errorf("invalid format %q, expected text|json", opts.format)}
			}
			svc, err := getSvc()
			if err != nil {
				return err
			}
			inv, err := fleet.GetInventory(ctx, svc)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("failed to list instances: %w", err)}
			}

			sel, err := fleet.NewSelector(fleet.SelectorOpts{
				Groups:        opts.groupFilters,
				ExcludeGroups: opts.excludeFilters,
				Name:          opts.nameFilter,
			})
			if err != nil {
				return &exitError{code: 2, err: err}
			}

			var filtered []fleet.InstanceStatus
			for _, inst := range inv.Instances {
				if sel.Matches(inst.Name, inst.Groups) {
					filtered = append(filtered, inst)
				}
			}

			if len(inv.Instances) > 0 && len(filtered) == 0 {
				return &exitError{code: 5, err: fmt.Errorf("no instances found matching filter criteria")}
			}

			lastCommandResults = nil
			for _, inst := range filtered {
				lastCommandResults = append(lastCommandResults, output.ResultItem{
					Container:        inst.Name,
					Type:             inst.Type,
					Action:           inst.Status,
					OK:               true,
					PublishedPorts:   inst.PublishedPorts,
					PublishedSockets: inst.PublishedSockets,
					Addresses:        inst.Addresses,
				})
			}

			if opts.format == "text" {
				w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "NAME\tTYPE\tSTATUS\tMANAGED\tGROUPS\tIMAGE\tIP\tPORTS\tSOCKETS")
				for _, inst := range filtered {
					managedStr := "false"
					if inst.Managed {
						managedStr = "true"
					}
					groupsStr := strings.Join(inst.Groups, ",")
					if groupsStr == "" {
						groupsStr = "-"
					}
					ipStr := strings.Join(inst.IPs, ",")
					if ipStr == "" {
						ipStr = "-"
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", inst.Name, inst.Type, inst.Status, managedStr, groupsStr, inst.Image, ipStr, formatPublishedPorts(inst.PublishedPorts, true), formatPublishedSockets(inst.PublishedSockets, true))
				}
				_ = w.Flush()
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&opts.nameFilter, "name", "", "Filter instance name by pattern")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

func newStatusCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status <name>",
		Short: "Show cloud-init, network, recipe, and snapshot status for an instance",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := getSvc()
			if err != nil {
				return err
			}
			name := args[0]
			inst, _, err := svc.GetInstance(ctx, name)
			if err != nil || inst == nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", name, err)}
			}

			devices := inst.ExpandedDevices
			if len(devices) == 0 {
				devices = inst.Devices
			}
			publishedPorts := ports.Published(devices)
			publishedSockets := sockets.Published(devices)
			addresses, addressErr := svc.GetInstanceAddresses(ctx, name)
			if addressErr != nil {
				// Addresses are an enrichment of the status output: a state
				// read failure must not hide the rest (recipes, snapshots,
				// ports). Report it as a warning, like other advisory status
				// detail.
				warning := fmt.Sprintf("could not read instance addresses on %q: %v", name, addressErr)
				lastCommandWarnings = []string{warning}
				if opts.format == "text" {
					printWarnings(stderr, []string{warning}, opts.quietWarnings)
				}
				addresses = nil
			}

			lastCommandResults = []output.ResultItem{
				{
					Container:        inst.Name,
					Type:             string(inst.Type),
					Action:           inst.Status,
					OK:               true,
					PublishedPorts:   publishedPorts,
					PublishedSockets: publishedSockets,
					Addresses:        addresses,
				},
			}

			ip := common.PrimaryIPv4(addresses)
			recipeHashes := make(map[string]string)
			for k, v := range inst.Config {
				if rName, ok := strings.CutPrefix(k, "user.lxm.recipe."); ok {
					if rName, ok = strings.CutSuffix(rName, ".hash"); ok {
						recipeHashes[rName] = v
					}
				}
			}

			if opts.format == "text" {
				w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintf(w, "Instance:\t%s\n", inst.Name)
				fmt.Fprintf(w, "Type:\t%s\n", inst.Type)
				fmt.Fprintf(w, "Status:\t%s (Code %d)\n", inst.Status, inst.StatusCode)
				fmt.Fprintf(w, "Architecture:\t%s\n", inst.Architecture)
				fmt.Fprintf(w, "IP Address:\t%s\n", ip)
				fmt.Fprintf(w, "Managed:\t%s\n", inst.Config["user.lxm.managed"])
				fmt.Fprintf(w, "Groups:\t%s\n", inst.Config["user.lxm.groups"])

				fmt.Fprintln(w, "\nPublished Ports:")
				if len(publishedPorts) == 0 {
					fmt.Fprintln(w, "  (none)")
				} else {
					for _, p := range publishedPorts {
						label := p.Name
						if label == "" {
							label = p.Device
						}
						ownership := "foreign"
						if p.Managed {
							ownership = "managed"
						}
						nat := ""
						if p.NAT {
							nat = " (nat)"
						}
						fmt.Fprintf(w, "  - %s: %s %s -> %s%s (%s)\n", label, p.Proto, p.Listen, p.Connect, nat, ownership)
					}
				}

				fmt.Fprintln(w, "\nUnix Sockets:")
				if len(publishedSockets) == 0 {
					fmt.Fprintln(w, "  (none)")
				} else {
					for _, p := range publishedSockets {
						label := p.Name
						if label == "" {
							label = p.Device
						}
						ownership := "foreign"
						if p.Managed {
							ownership = "managed"
						}
						details := []string{"bind=" + p.Bind}
						if p.UID != nil {
							details = append(details, fmt.Sprintf("uid=%d", *p.UID))
						}
						if p.GID != nil {
							details = append(details, fmt.Sprintf("gid=%d", *p.GID))
						}
						if p.Mode != "" {
							details = append(details, "mode="+p.Mode)
						}
						fmt.Fprintf(w, "  - %s: %s -> %s (%s, %s)\n", label, p.Listen, p.Connect, strings.Join(details, ", "), ownership)
					}
				}

				fmt.Fprintln(w, "\nRecipe Hash Trail:")
				if len(recipeHashes) == 0 {
					fmt.Fprintln(w, "  (none)")
				} else {
					for r, h := range recipeHashes {
						fmt.Fprintf(w, "  - %s: %s\n", r, h)
					}
				}
				_ = w.Flush()
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

func parseEnvVars(envSlice []string) (map[string]string, error) {
	if len(envSlice) == 0 {
		return nil, nil
	}
	m := make(map[string]string)
	for _, item := range envSlice {
		key, val, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("invalid environment variable format %q (expected KEY=VAL)", item)
		}
		m[key] = val
	}
	if err := recipe.ValidateEnvKeys(m); err != nil {
		return nil, err
	}
	return m, nil
}

// commandResultItem maps an exec-style command result into the additive
// lxm/result/v1 results[] entry (issue #68). Stdout/Stderr are surfaced even
// on failure so machine callers can diagnose the failure without falling back
// to text mode; CommandExitCode is omitted for a successful (0) exit so the
// JSON of downstream callers that never ran a script stays unchanged.
func commandResultItem(instance, action string, res provider.ExecResult, execErr error) output.ResultItem {
	ok := execErr == nil && res.ExitCode == 0
	item := output.ResultItem{
		Container:       instance,
		Action:          action,
		OK:              ok,
		Stdout:          res.Stdout,
		Stderr:          res.Stderr,
		CommandExitCode: res.ExitCode,
	}
	if !ok && item.Stderr == "" && execErr != nil {
		item.Stderr = execErr.Error()
	}
	return item
}

func newRunCmd(opts *cmdOptions, stdout io.Writer, getSvc serviceGetter, logger *slog.Logger, resolve resolveDriverFunc) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run <target> <script>",
		Short: "Run a script across targeted fleet instances",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			scriptPath := args[1]

			runAs := opts.runAs
			if runAs == "" {
				runAs = "root"
			}

			envMap, err := parseEnvVars(opts.envVars)
			if err != nil {
				return &exitError{code: 3, err: err}
			}

			if opts.dryRun {
				if opts.format == "text" {
					fmt.Fprintf(stdout, "[DRY-RUN] Would run script %q on target %q\n", scriptPath, target)
				}
				return nil
			}

			// Resolve local manifests before contacting the default provider.
			configFiles, err := discoverYAMLFiles(target, opts.includeHidden, logger)
			if errors.Is(err, os.ErrNotExist) {
				svc, err := getSvc()
				if err != nil {
					return err
				}
				inst, _, err := svc.GetInstance(cmd.Context(), target)
				if err != nil || inst == nil {
					return &exitError{code: 5, err: fmt.Errorf("target instance or directory %q not found", target)}
				}
				res, _, execErr := recipe.ExecuteRecipeScriptContext(cmd.Context(), svc, target, scriptPath, "", runAs, envMap, 0)
				lastCommandResults = append(lastCommandResults, commandResultItem(target, "run", res, execErr))
				if execErr != nil || res.ExitCode != 0 {
					errMsg := res.Stderr
					if errMsg == "" && execErr != nil {
						errMsg = execErr.Error()
					}
					return &exitError{code: 6, err: fmt.Errorf("executing script on %q: %s", target, errMsg)}
				}
				if opts.format == "text" && len(res.Stdout) > 0 {
					fmt.Fprint(stdout, res.Stdout)
				}
				return nil
			}

			if err != nil || len(configFiles) == 0 {
				return &exitError{code: 5, err: fmt.Errorf("target instance or directory %q not found", target)}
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

			sel, err := fleet.NewSelector(fleet.SelectorOpts{
				Groups:        opts.groupFilters,
				ExcludeGroups: opts.excludeFilters,
				Name:          opts.nameFilter,
			})
			if err != nil {
				return &exitError{code: 2, err: err}
			}

			selectedConfigs, err := sel.FilterConfigs(loaded)
			if err != nil {
				return &exitError{code: 5, err: err}
			}

			svc, err := resolveFleetService(getSvc, selectedConfigs, opts, resolve)
			if err != nil {
				if isFleetConflict(err) {
					return &exitError{code: 3, err: err}
				}
				return &exitError{code: 4, err: err}
			}

			var errs []string
			for _, conf := range selectedConfigs {
				// H5 Fix: Pass conf.ConfigBaseDir directly (not filepath.Dir)
				res, _, execErr := recipe.ExecuteRecipeScriptContext(cmd.Context(), svc, conf.Name, scriptPath, conf.ConfigBaseDir, runAs, envMap, 0)
				lastCommandResults = append(lastCommandResults, commandResultItem(conf.Name, "run", res, execErr))
				if execErr != nil || res.ExitCode != 0 {
					errs = append(errs, fmt.Sprintf("%s: exit %d", conf.Name, res.ExitCode))
				}
			}

			if len(errs) > 0 {
				return &exitError{code: 6, err: fmt.Errorf("run failed on instances: %s", strings.Join(errs, ", "))}
			}

			return nil
		},
	}
	cmd.Flags().StringVar(&opts.runAs, "run-as", "root", "User to run script as")
	cmd.Flags().StringArrayVar(&opts.envVars, "env", nil, "Environment variables (KEY=VAL; repeatable, values may contain commas)")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview execution without modifying instances")
	return cmd
}

func newScriptCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "script <name> <path> [user]",
		Short: "Run a single script on an instance",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := getSvc()
			if err != nil {
				return err
			}
			name := args[0]
			scriptPath := args[1]

			runAs := opts.runAs
			if len(args) == 3 {
				runAs = args[2]
			}
			if runAs == "" {
				runAs = "root"
			}

			envMap, err := parseEnvVars(opts.envVars)
			if err != nil {
				return &exitError{code: 3, err: err}
			}

			_, _, err = svc.GetInstance(cmd.Context(), name)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", name, err)}
			}

			if opts.dryRun {
				if opts.format == "text" {
					fmt.Fprintf(stdout, "[DRY-RUN] Would run script %q on instance %q\n", scriptPath, name)
				}
				return nil
			}

			res, _, err := recipe.ExecuteRecipeScriptContext(cmd.Context(), svc, name, scriptPath, "", runAs, envMap, 0)
			lastCommandResults = append(lastCommandResults, commandResultItem(name, "script", res, err))
			if err != nil || res.ExitCode != 0 {
				errMsg := res.Stderr
				if errMsg == "" && err != nil {
					errMsg = err.Error()
				}
				return &exitError{code: 6, err: fmt.Errorf("executing script %q on %q: %s", scriptPath, name, errMsg)}
			}

			if opts.format == "text" && len(res.Stdout) > 0 {
				fmt.Fprint(stdout, res.Stdout)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.runAs, "run-as", "root", "User to run script as")
	cmd.Flags().StringArrayVar(&opts.envVars, "env", nil, "Environment variables (KEY=VAL; repeatable, values may contain commas)")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview execution without modifying the instance")
	return cmd
}

func newSnapshotCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	var gcFlag bool
	var deleteSnapName string
	var olderThanStr string

	cmd := &cobra.Command{
		Use:   "snapshot [name] [snapshot_name]",
		Short: "Manage instance snapshots",
		Args:  cobra.MaximumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := getSvc()
			if err != nil {
				return err
			}

			if len(args) > 0 {
				switch args[0] {
				case "gc":
					gcFlag = true
					args = args[1:]
				case "list":
					args = args[1:]
				case "create":
					if len(args) < 3 {
						return &exitError{code: 2, err: fmt.Errorf("snapshot create requires instance name and snapshot name")}
					}
					args = args[1:]
				case "delete":
					if len(args) < 3 {
						return &exitError{code: 2, err: fmt.Errorf("snapshot delete requires instance name and snapshot name")}
					}
					deleteSnapName = args[2]
					args = []string{args[1]}
				}
			}

			if gcFlag {
				targetName := ""
				if len(args) > 0 {
					targetName = args[0]
				}
				prefix := opts.prefix
				if prefix == "" {
					prefix = "user.lxm.snap."
				}

				retentionDuration := 7 * 24 * time.Hour
				if olderThanStr != "" {
					if d, err := time.ParseDuration(olderThanStr); err == nil {
						retentionDuration = d
					} else if daysStr, ok := strings.CutSuffix(olderThanStr, "d"); ok {
						if days, err := strconv.Atoi(daysStr); err == nil {
							retentionDuration = time.Duration(days) * 24 * time.Hour
						}
					}
				}

				var instancesToGC []string
				if targetName != "" {
					instancesToGC = append(instancesToGC, targetName)
				} else {
					insts, err := svc.ListInstances(cmd.Context())
					if err != nil {
						return &exitError{code: 4, err: fmt.Errorf("listing instances for snapshot GC: %w", err)}
					}
					for _, full := range insts {
						instancesToGC = append(instancesToGC, full.Name)
					}
				}

				prunedCount := 0
				now := time.Now()
				for _, name := range instancesToGC {
					snaps, err := svc.GetInstanceSnapshots(cmd.Context(), name)
					if err != nil {
						continue
					}
					for _, s := range snaps {
						if strings.HasPrefix(s.Name, prefix) {
							if olderThanStr == "" || now.Sub(s.CreatedAt) >= retentionDuration {
								if opts.dryRun {
									prunedCount++
									continue
								}
								if err := svc.DeleteInstanceSnapshot(cmd.Context(), name, s.Name); err == nil {
									prunedCount++
								}
							}
						}
					}
				}

				if opts.format == "text" {
					if opts.dryRun {
						fmt.Fprintf(stdout, "[DRY-RUN] Would prune %d snapshot(s) matching prefix %q\n", prunedCount, prefix)
					} else {
						fmt.Fprintf(stdout, "Pruned %d snapshot(s) matching prefix %q\n", prunedCount, prefix)
					}
				}
				return nil
			}

			if len(args) == 0 {
				return &exitError{code: 2, err: fmt.Errorf("accepts at least 1 arg(s), received 0")}
			}

			name := args[0]
			_, _, err = svc.GetInstance(cmd.Context(), name)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", name, err)}
			}

			if deleteSnapName != "" {
				if opts.dryRun {
					if opts.format == "text" {
						fmt.Fprintf(stdout, "[DRY-RUN] Would delete snapshot %q for instance %q\n", deleteSnapName, name)
					}
					return nil
				}
				if err := svc.DeleteInstanceSnapshot(cmd.Context(), name, deleteSnapName); err != nil {
					return &exitError{code: 4, err: fmt.Errorf("deleting snapshot %q on %q: %w", deleteSnapName, name, err)}
				}
				if opts.format == "text" {
					fmt.Fprintf(stdout, "Deleted snapshot %q for instance %q\n", deleteSnapName, name)
				}
				return nil
			}

			if len(args) == 2 {
				snapName := args[1]
				if opts.dryRun {
					if opts.format == "text" {
						fmt.Fprintf(stdout, "[DRY-RUN] Would create snapshot %q for instance %q\n", snapName, name)
					}
					return nil
				}
				if err := svc.CreateInstanceSnapshot(cmd.Context(), name, snapName, false); err != nil {
					return &exitError{code: 4, err: fmt.Errorf("creating snapshot %q on %q: %w", snapName, name, err)}
				}
				if opts.format == "text" {
					fmt.Fprintf(stdout, "Created snapshot %q for instance %q\n", snapName, name)
				}
				return nil
			}

			snaps, err := svc.GetInstanceSnapshots(cmd.Context(), name)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("listing snapshots for %q: %w", name, err)}
			}

			if opts.format == "text" {
				w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "SNAPSHOT\tSTATEFUL\tCREATED")
				for _, s := range snaps {
					fmt.Fprintf(w, "%s\t%v\t%s\n", s.Name, s.Stateful, s.CreatedAt.Format(time.RFC3339))
				}
				_ = w.Flush()
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&gcFlag, "gc", false, "Prune aged/recipe snapshots")
	cmd.Flags().StringVar(&olderThanStr, "older-than", "", "Age threshold for snapshot GC (e.g. 7d, 24h)")
	cmd.Flags().StringVar(&deleteSnapName, "delete", "", "Delete specified snapshot name")
	cmd.Flags().StringVar(&opts.prefix, "prefix", "user.lxm.snap.", "Snapshot prefix for GC")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview snapshot operations without modifying LXD state")
	return cmd
}

func newRollbackCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rollback <name> <snapshot>",
		Short: "Restore an instance to a previous snapshot",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := getSvc()
			if err != nil {
				return err
			}
			name := args[0]
			snapName := args[1]

			_, _, err = svc.GetInstance(cmd.Context(), name)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", name, err)}
			}

			if opts.dryRun {
				if opts.format == "text" {
					fmt.Fprintf(stdout, "[DRY-RUN] Would restore instance %q to snapshot %q\n", name, snapName)
				}
				return nil
			}

			if err := svc.RestoreInstanceSnapshot(cmd.Context(), name, snapName); err != nil {
				return &exitError{code: 4, err: fmt.Errorf("restoring instance %q to snapshot %q: %w", name, snapName, err)}
			}

			if opts.format == "text" {
				fmt.Fprintf(stdout, "Successfully restored instance %q to snapshot %q\n", name, snapName)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Preview rollback operation")
	return cmd
}

func isHostKeyBypassArg(arg string) bool {
	clean := strings.ToLower(strings.TrimSpace(arg))
	// Normalize the config-file space form (KEY VALUE) to KEY=VALUE, matching
	// the '=' grammar OpenSSH also accepts ('-o "UserKnownHostsFile /dev/null"').
	// Without this, the dedup (which recognizes the space form) drops lxm's
	// default store while the bypass branch never fires, leaving strict
	// checking against an empty store.
	if !strings.Contains(clean, "=") {
		if sp := strings.IndexAny(clean, " \t"); sp > 0 {
			clean = clean[:sp] + "=" + strings.TrimSpace(clean[sp+1:])
		}
	}
	if val, ok := strings.CutPrefix(clean, "stricthostkeychecking="); ok {
		return val == "no" || val == "off" || val == "false" || val == "0"
	}
	if val, ok := strings.CutPrefix(clean, "userknownhostsfile="); ok {
		return val == "/dev/null" || val == "none"
	}
	return false
}

// sshUserOptions returns the ssh options the user supplied explicitly
// (via -o KEY=VALUE, -o KEY VALUE, -oKEY=VALUE, -p PORT, or -pPORT). Keys
// are normalized to lowercase because OpenSSH config keywords are
// case-insensitive. OpenSSH honors the FIRST occurrence of an option, so
// lxm must not emit its own defaults for an option the user already set:
// lxm's defaults are built from this map, skipping keys the user provided
// (UG5 B4). Without the skip, lxm's `-o Port=22` / `-o
// StrictHostKeyChecking=yes` placed before the user's `-p 2222` / `-o
// StrictHostKeyChecking=no` silently won (first occurrence wins in
// OpenSSH), defeating the documented overrides.
func sshUserOptions(args []string) map[string]bool {
	set := make(map[string]bool)
	mark := func(key string) {
		if key != "" {
			set[strings.ToLower(key)] = true
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-p" && i+1 < len(args):
			mark("Port")
			i++
		case strings.HasPrefix(a, "-p") && len(a) > 2:
			if _, err := strconv.Atoi(a[2:]); err == nil {
				mark("Port")
			}
		case strings.HasPrefix(a, "-o"):
			opt, _ := strings.CutPrefix(a, "-o")
			if opt == "" && i+1 < len(args) {
				opt = args[i+1]
				i++
			}
			opt = strings.TrimSpace(opt)
			// Accept both KEY=VALUE and the config-file space form KEY VALUE.
			var key string
			if k, _, ok := strings.Cut(opt, "="); ok && k != "" {
				key = k
			} else if k, _, ok := strings.Cut(opt, " "); ok && k != "" {
				key = k
			} else if k, _, ok := strings.Cut(opt, "\t"); ok && k != "" {
				key = k
			}
			mark(key)
		}
	}
	return set
}

func newSSHCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:                "ssh <name> [ssh_args...]",
		Short:              "Open an SSH session to an instance (hardened host-key verification)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return &exitError{code: 2, err: fmt.Errorf("accepts at least 1 arg(s), received 0")}
			}

			var extraSSHArgs []string
			isInsecure := false
			user := ""
			identity := ""
			isDryRun := opts.dryRun
			var name string

			i := 0
			for i < len(args) {
				arg := args[i]
				if arg == "--" {
					extraSSHArgs = append(extraSSHArgs, args[i+1:]...)
					break
				}
				if strings.EqualFold(arg, "--format=json") || (strings.EqualFold(arg, "--format") && i+1 < len(args) && strings.EqualFold(args[i+1], "json")) {
					return &exitError{code: 2, err: fmt.Errorf("interactive command ssh rejects --format json")}
				}
				if strings.HasPrefix(arg, "--format=") {
					if val, _ := strings.CutPrefix(arg, "--format="); strings.EqualFold(val, "json") {
						return &exitError{code: 2, err: fmt.Errorf("interactive command ssh rejects --format json")}
					}
					i++
					continue
				}
				if arg == "--format" && i+1 < len(args) {
					if strings.EqualFold(args[i+1], "json") {
						return &exitError{code: 2, err: fmt.Errorf("interactive command ssh rejects --format json")}
					}
					i += 2
					continue
				}
				if arg == "--insecure" {
					isInsecure = true
					i++
					continue
				}
				if arg == "--dry-run" {
					isDryRun = true
					i++
					continue
				}
				if strings.HasPrefix(arg, "--user=") {
					user, _ = strings.CutPrefix(arg, "--user=")
					i++
					continue
				}
				if (arg == "--user" || arg == "-u" || arg == "--run-as") && i+1 < len(args) {
					user = args[i+1]
					i += 2
					continue
				}
				if strings.HasPrefix(arg, "--run-as=") {
					user, _ = strings.CutPrefix(arg, "--run-as=")
					i++
					continue
				}
				if strings.HasPrefix(arg, "--remote=") {
					opts.remote, _ = strings.CutPrefix(arg, "--remote=")
					i++
					continue
				}
				if arg == "--remote" && i+1 < len(args) {
					opts.remote = args[i+1]
					i += 2
					continue
				}
				if strings.HasPrefix(arg, "--provider=") {
					opts.provider, _ = strings.CutPrefix(arg, "--provider=")
					i++
					continue
				}
				if arg == "--provider" && i+1 < len(args) {
					opts.provider = args[i+1]
					i += 2
					continue
				}
				if strings.HasPrefix(arg, "--project=") {
					opts.project, _ = strings.CutPrefix(arg, "--project=")
					i++
					continue
				}
				if arg == "--project" && i+1 < len(args) {
					opts.project = args[i+1]
					i += 2
					continue
				}
				if strings.HasPrefix(arg, "--target=") {
					opts.target, _ = strings.CutPrefix(arg, "--target=")
					i++
					continue
				}
				if arg == "--target" && i+1 < len(args) {
					opts.target = args[i+1]
					i += 2
					continue
				}
				if strings.HasPrefix(arg, "-i=") || strings.HasPrefix(arg, "--identity=") {
					_, identity, _ = strings.Cut(arg, "=")
					i++
					continue
				}
				if (arg == "-i" || arg == "--identity") && i+1 < len(args) {
					identity = args[i+1]
					i += 2
					continue
				}

				if strings.HasPrefix(arg, "-") {
					extraSSHArgs = append(extraSSHArgs, arg)
					if (arg == "-o" || arg == "-p" || arg == "-c" || arg == "-b" || arg == "-e" || arg == "-l" || arg == "-m" || arg == "-S") && i+1 < len(args) {
						extraSSHArgs = append(extraSSHArgs, args[i+1])
						i += 2
						continue
					}
					i++
					continue
				}

				if name == "" {
					name = arg
				} else {
					extraSSHArgs = append(extraSSHArgs, arg)
				}
				i++
			}

			if strings.EqualFold(opts.format, "json") {
				return &exitError{code: 2, err: fmt.Errorf("interactive command ssh rejects --format json")}
			}

			if name == "" {
				return &exitError{code: 2, err: fmt.Errorf("accepts at least 1 arg(s), received 0")}
			}

			svc, err := getSvc()
			if err != nil {
				return err
			}

			inst, _, err := svc.GetInstance(cmd.Context(), name)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", name, err)}
			}

			var ip string
			fullInstances, err := svc.ListInstances(cmd.Context())
			if err == nil {
				for _, full := range fullInstances {
					if full.Name == name {
						if full.State != nil && full.State.Network != nil {
							for _, net := range full.State.Network {
								for _, addr := range net.Addresses {
									if addr.Family == "inet" && addr.Address != "127.0.0.1" {
										ip = addr.Address
										break
									}
								}
								if ip != "" {
									break
								}
							}
						}
					}
				}
			}

			if ip == "" {
				if testIP, err := svc.GetIP(cmd.Context(), name); err == nil && testIP != "" {
					ip = testIP
				}
			}

			if ip == "" || inst.Status == "Stopped" || inst.StatusCode == 102 {
				if isDryRun {
					ip = "<no-ipv4>"
				} else {
					return &exitError{code: 6, err: fmt.Errorf("instance %q has no IPv4 address / is not running", name)}
				}
			}

			targetUser := user
			if targetUser == "" {
				if opts.runAs != "" {
					targetUser = opts.runAs
				} else if u, ok := inst.Config["user.lxm.user"]; ok && u != "" {
					targetUser = u
				} else {
					targetUser = "root"
				}
			}

			knownMgr := fleet.DefaultKnownHostsManager()

			hasHostKeyBypass := false
			for j, a := range extraSSHArgs {
				if a == "-o" && j+1 < len(extraSSHArgs) {
					if isHostKeyBypassArg(extraSSHArgs[j+1]) {
						hasHostKeyBypass = true
						break
					}
				} else if opt, ok := strings.CutPrefix(a, "-o"); ok {
					if isHostKeyBypassArg(opt) {
						hasHostKeyBypass = true
						break
					}
				}
			}

			// Options the user set explicitly must not be shadowed by lxm's
			// defaults: OpenSSH honors the first occurrence, and lxm's own
			// options precede the user's passthrough args in the argv.
			userOpts := sshUserOptions(extraSSHArgs)

			var execArgs []string
			if isInsecure {
				fmt.Fprintln(stderr, "WARNING: Host key verification disabled by --insecure flag")
				execArgs = []string{
					"-o", fmt.Sprintf("HostName=%s", ip),
					"-o", "Port=22",
					"-o", "UserKnownHostsFile=/dev/null",
					"-o", "StrictHostKeyChecking=no",
				}
			} else {
				// Shared defaults for both the strict and the user-bypass
				// paths; each is skipped when the user supplied that option
				// (keys are case-normalized in sshUserOptions).
				if !userOpts["hostname"] {
					execArgs = append(execArgs, "-o", fmt.Sprintf("HostName=%s", ip))
				}
				if !userOpts["port"] {
					execArgs = append(execArgs, "-o", "Port=22")
				}
				if !userOpts["userknownhostsfile"] {
					execArgs = append(execArgs, "-o", fmt.Sprintf("UserKnownHostsFile=%s", knownMgr.KnownHostsFile))
				}

				if hasHostKeyBypass {
					fmt.Fprintln(stderr, "WARNING: Host key verification disabled via -o flag")
					if !userOpts["stricthostkeychecking"] {
						// The user disabled verification via the known-hosts
						// file (UserKnownHostsFile=/dev/null) but left
						// StrictHostKeyChecking unset; strict checking against
						// an empty key store can never connect, so complete
						// the bypass they asked for — the warning above
						// already told them verification is disabled. Never
						// emit the strict default here: OpenSSH honors the
						// first occurrence.
						execArgs = append(execArgs, "-o", "StrictHostKeyChecking=no")
					}
				} else {
					if !userOpts["stricthostkeychecking"] {
						execArgs = append(execArgs, "-o", "StrictHostKeyChecking=yes")
					}
					if !isDryRun {
						if err := knownMgr.EnsureHostKeyRegisteredContext(ctx, name, ip, 22); err != nil {
							return &exitError{code: 6, err: fmt.Errorf("host key registration failed for %q (%s): %w", name, ip, err)}
						}
					}
					// UG5 B2: known_hosts entries are keyed by container name,
					// but OpenSSH only consults the typed name for the
					// known-hosts lookup when that name is DNS-resolvable;
					// otherwise it falls back to HostName (the IP) and the
					// registered key never matches. HostKeyAlias pins the
					// lookup to the container name so first-connect strict
					// verification works on hosts without per-container DNS.
					if !userOpts["hostkeyalias"] {
						execArgs = append(execArgs, "-o", fmt.Sprintf("HostKeyAlias=%s", name))
					}
				}
			}

			if identity != "" {
				execArgs = append(execArgs, "-o", "IdentitiesOnly=yes", "-i", identity)
			}

			execArgs = append(execArgs, fmt.Sprintf("%s@%s", targetUser, name))
			execArgs = append(execArgs, extraSSHArgs...)

			if isDryRun {
				fmt.Fprintf(stdout, "Dry-run: ssh %s\n", strings.Join(execArgs, " "))
				return nil
			}

			sshCmd := exec.CommandContext(ctx, "ssh", execArgs...)
			sshCmd.Stdin = os.Stdin
			sshCmd.Stdout = stdout
			sshCmd.Stderr = stderr

			if err := sshCmd.Run(); err != nil {
				return &exitError{code: 6, err: fmt.Errorf("ssh session failed: %w", err)}
			}
			return nil
		},
	}
	return cmd
}

func newShellCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "shell <name>",
		Short: "Open an interactive shell in an instance",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.format == "json" {
				return &exitError{code: 2, err: fmt.Errorf("interactive command shell rejects --format json")}
			}
			svc, err := getSvc()
			if err != nil {
				return err
			}
			name := args[0]
			_, _, err = svc.GetInstance(cmd.Context(), name)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", name, err)}
			}

			runAs := opts.runAs
			if runAs == "" {
				runAs = "root"
			}

			uid, err := svc.ResolveUID(cmd.Context(), name, runAs)
			if err != nil {
				return &exitError{code: 6, err: fmt.Errorf("resolving user %q in %q: %w", runAs, name, err)}
			}

			shellCmd := []string{"/bin/bash", "-l"}
			if err := svc.InteractiveExecInstance(cmd.Context(), name, shellCmd, uid, nil); err != nil {
				return &exitError{code: 6, err: fmt.Errorf("interactive shell failed: %w", err)}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.runAs, "run-as", "", "User to run shell as")
	return cmd
}

func newInitCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init [target_dir]",
		Short: "Scaffold a new fleet directory with base config and template manifests",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetDir := "."
			if len(args) > 0 {
				targetDir = args[0]
			}

			if err := os.MkdirAll(targetDir, 0755); err != nil {
				return &exitError{code: 2, err: fmt.Errorf("creating directory %q: %w", targetDir, err)}
			}

			basePath := filepath.Join(targetDir, "_base.yaml")
			configDir := filepath.Join(targetDir, "config")
			devPath := filepath.Join(configDir, "dev.yaml")

			var existing []string
			if _, err := os.Stat(basePath); err == nil {
				existing = append(existing, basePath)
			}
			if _, err := os.Stat(devPath); err == nil {
				existing = append(existing, devPath)
			}

			if len(existing) > 0 && !opts.force {
				return &exitError{
					code: 2,
					err:  fmt.Errorf("target files already exist: %s (use --force to overwrite)", strings.Join(existing, ", ")),
				}
			}

			if err := os.MkdirAll(configDir, 0755); err != nil {
				return &exitError{code: 2, err: fmt.Errorf("creating directory %q: %w", configDir, err)}
			}
			if err := os.MkdirAll(filepath.Join(targetDir, ".lxm"), 0755); err != nil {
				return &exitError{code: 2, err: fmt.Errorf("creating directory .lxm: %w", err)}
			}

			baseContent := `schema: lxm/config/v2
base: true
user: ubuntu
wait:
  cloud_init: 10m
  network: 60s
`
			devContent := `schema: lxm/config/v2
include:
  - ../_base.yaml
name: dev-station
status: present
image: ubuntu:22.04
groups: [dev]
`
			//nolint:gosec // G306: starter manifest files are intended to be standard readable config files (0644)
			if err := os.WriteFile(basePath, []byte(baseContent), 0644); err != nil {
				return &exitError{code: 2, err: fmt.Errorf("writing _base.yaml: %w", err)}
			}
			//nolint:gosec // G306: starter manifest files are intended to be standard readable config files (0644)
			if err := os.WriteFile(devPath, []byte(devContent), 0644); err != nil {
				return &exitError{code: 2, err: fmt.Errorf("writing config/dev.yaml: %w", err)}
			}

			if opts.format == "text" {
				fmt.Fprintf(stdout, "Initialized lxm fleet in %s:\n  - %s\n  - %s\n", targetDir, basePath, devPath)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

var addIncludeFunc = config.AddIncludeToYAMLFile

func newIncludeCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "include <config_dir> <include_file>",
		Short: "Add an include directive to all configs in a directory",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			configDir := args[0]
			includeFile := args[1]

			info, err := os.Stat(configDir)
			if err != nil {
				return &exitError{code: 5, err: fmt.Errorf("config directory %q not found: %w", configDir, err)}
			}
			if !info.IsDir() {
				return &exitError{code: 2, err: fmt.Errorf("%q is not a directory", configDir)}
			}

			files, err := discoverYAMLFiles(configDir, opts.includeHidden, logger)
			if err != nil {
				return &exitError{code: 3, err: fmt.Errorf("reading directory %q: %w", configDir, err)}
			}

			var manifestFiles []string
			for _, file := range files {
				cleanFile := filepath.Clean(file)
				cleanInc := filepath.Clean(includeFile)
				if cleanFile == cleanInc || filepath.Base(file) == filepath.Base(includeFile) {
					continue
				}
				probe, err := probeManifestFile(file)
				if err != nil {
					continue
				}
				// Skip unrelated YAML (e.g. mkdocs.yml, Taskfile.yml): only process lxm manifests
				if probe.Schema == "" && probe.Name == "" && probe.Image == "" && !probe.Base {
					continue
				}
				manifestFiles = append(manifestFiles, file)
			}

			type pendingOp struct {
				file    string
				changed bool
			}
			var ops []pendingOp
			for _, file := range manifestFiles {
				has, err := config.HasIncludeInYAMLFile(file, includeFile)
				if err != nil {
					return &exitError{code: 3, err: fmt.Errorf("validating %q: %w", file, err)}
				}
				ops = append(ops, pendingOp{file: file, changed: !has})
			}

			// Pre-validate write access and capture original contents for atomic rollback
			origContents := make(map[string][]byte)
			if !opts.dryRun {
				for _, op := range ops {
					if !op.changed {
						continue
					}
					info, err := os.Stat(op.file)
					if err != nil {
						return &exitError{code: 3, err: fmt.Errorf("stat %q: %w", op.file, err)}
					}
					if info.Mode().Perm()&0200 == 0 {
						return &exitError{code: 3, err: fmt.Errorf("file %q is read-only", op.file)}
					}
					f, err := os.OpenFile(op.file, os.O_WRONLY, 0)
					if err != nil {
						return &exitError{code: 3, err: fmt.Errorf("verifying write permission for %q: %w", op.file, err)}
					}
					_ = f.Close()

					data, err := os.ReadFile(op.file)
					if err != nil {
						return &exitError{code: 3, err: fmt.Errorf("reading original content of %q: %w", op.file, err)}
					}
					origContents[op.file] = data
				}
			}

			var modified []string
			var resItems []output.ResultItem

			for _, op := range ops {
				if !opts.dryRun && op.changed {
					_, err := addIncludeFunc(op.file, includeFile)
					if err != nil {
						// Roll back any files modified in this batch
						for _, m := range modified {
							if orig, ok := origContents[m]; ok {
								//nolint:gosec // G306: rollback restores original manifest bytes with standard readable config perms (0644)
								_ = os.WriteFile(m, orig, 0644)
							}
						}
						return &exitError{code: 3, err: fmt.Errorf("updating %q: %w", op.file, err)}
					}
				}
				if op.changed {
					modified = append(modified, op.file)
				}
				resItems = append(resItems, output.ResultItem{
					Container: filepath.Base(op.file),
					Action:    "include",
					Changed:   op.changed,
					OK:        true,
				})
			}

			if opts.format == "text" {
				prefix := "Added"
				if opts.dryRun {
					prefix = "[DRY RUN] Would add"
				}
				if len(modified) == 0 {
					fmt.Fprintf(stdout, "No files modified in %s (include already present or no configs found)\n", configDir)
				} else {
					fmt.Fprintf(stdout, "%s include %q to %d file(s) in %s:\n", prefix, includeFile, len(modified), configDir)
					for _, f := range modified {
						fmt.Fprintf(stdout, "  - %s\n", f)
					}
				}
			}

			lastCommandResults = resItems
			return nil
		},
	}
	return cmd
}

func newCompileCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "compile <target>",
		Short: "Emit resolved v2 manifests and migrate legacy v1 configs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			if _, statErr := os.Stat(target); statErr != nil {
				return &exitError{code: 5, err: fmt.Errorf("target %q not found: %w", target, statErr)}
			}

			configFiles, err := discoverYAMLFiles(target, opts.includeHidden, logger)
			if err != nil {
				return &exitError{code: 3, err: fmt.Errorf("discovering YAML files in target %q: %w", target, err)}
			}

			var compiled []string
			var totalWarnings []string

			for _, file := range configFiles {
				raw, err := os.ReadFile(filepath.Clean(file))
				if err != nil {
					return &exitError{code: 3, err: fmt.Errorf("reading manifest %q: %w", file, err)}
				}

				migratedBytes, warnings, err := config.MigrateManifest(raw)
				if err != nil {
					return &exitError{code: 3, err: fmt.Errorf("migrating manifest %q: %w", file, err)}
				}

				totalWarnings = append(totalWarnings, warnings...)

				// Enforce the same semantic validation plan/apply use (for
				// example the container-disk guards): compile must not emit a
				// manifest that the reconciler would reject. The migrated bytes
				// are validated from a hidden temporary file in the manifest's
				// own directory so relative includes/bases still resolve.
				validateErr := validateCompiledManifest(file, migratedBytes)
				if validateErr != nil {
					return &exitError{code: 3, err: fmt.Errorf("compiled manifest %q fails validation: %w", file, validateErr)}
				}

				savedPath, err := config.SaveMigratedFile(file, migratedBytes, opts.inPlace)
				if err != nil {
					return &exitError{code: 3, err: fmt.Errorf("saving compiled manifest %q: %w", file, err)}
				}
				compiled = append(compiled, savedPath)
			}

			if opts.format == "text" {
				printWarnings(stderr, totalWarnings, opts.quietWarnings)
				fmt.Fprintf(stdout, "Successfully compiled %d manifest(s):\n", len(compiled))
				for _, p := range compiled {
					fmt.Fprintf(stdout, "  - %s\n", p)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.inPlace, "in-place", false, "Overwrite source YAML files in place")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

func newDoctorCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "doctor [target_dir]",
		Short: "Run fleet and host diagnostic checks",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetDir := "."
			if len(args) > 0 {
				targetDir = args[0]
			}

			var checks []string
			var warnings []string

			// Provider-awareness facts for the issue #73 diagnostics. They are
			// populated only when a provider connection exists.
			doctorProv := provider.ProviderType("")
			doctorLocal := true
			var doctorServerFacts *provider.ServerInfo
			if !opts.skipRemote {
				svc, err := getSvc()
				if err != nil {
					return err
				}
				doctorProv = svc.ProviderType()
				doctorLocal = svc.IsLocalEndpoint()
				checks = append(checks, fmt.Sprintf("[OK] %s socket reachable", doctorProviderName(doctorProv)))
				if info, infoErr := svc.GetServerInfo(ctx); infoErr == nil {
					doctorServerFacts = info
				} else {
					checks = append(checks, "[INFO] Provider server environment unavailable for AppArmor diagnostics")
				}

				// Bridge network-ACL capability probe (§7.5): the network_acl
				// extension's 4.10 floor reflects its OVN origin; bridge ACL
				// support (the only path v1 uses) arrived later. The
				// authoritative check is creating and deleting a throwaway
				// bridge ACL.
				if svc.HasExtension("network_acl") {
					checks = append(checks, "[OK] provider network_acl extension")
					probeName := fmt.Sprintf("lxm-doctor-probe-%d", time.Now().UnixNano())
					probeErr := svc.CreateNetworkACL(ctx, provider.NetworkACLCreateRequest{
						Name:   probeName,
						Config: map[string]string{},
					})
					if probeErr != nil {
						warnings = append(warnings, fmt.Sprintf("bridge network ACL probe failed (bridge ACLs may be unsupported): %v", probeErr))
						checks = append(checks, "[WARN] bridge network ACL capability")
					} else {
						_ = svc.DeleteNetworkACL(ctx, probeName)
						checks = append(checks, "[OK] bridge network ACL capability (probe create/delete)")
					}
				} else {
					warnings = append(warnings, "provider server lacks the network_acl extension; network_policy (vswitches groups) is unavailable")
					checks = append(checks, "[WARN] provider network_acl extension")
				}

				if hasOVNSupport(svc) {
					// The extension only proves the daemon was built with OVN
					// compiled in — not that a chassis is configured or
					// running (issue #22).
					checks = append(checks, "[INFO] provider reports OVN support (compiled in; does not mean OVN is running)")

					// Functional throwaway OVN switch probe to verify OVS/OVN
					// database connectivity (Design §9.3). On a host with no
					// OVN chassis the probe can only fail with a misleading
					// uplink-route error, so gate it on positive chassis
					// evidence: a live network of type "ovn" (works for remote
					// daemons), or — for a local provider — an active
					// ovn-controller on this host.
					uplinkParent := ""
					hasOVNNetwork := false
					if nets, err := svc.GetNetworks(ctx); err == nil {
						for _, n := range nets {
							if n.Type == "ovn" {
								hasOVNNetwork = true
							}
							if uplinkParent == "" && n.Type == "bridge" && n.Config["ipv4.address"] != "" && n.Config["ipv4.address"] != "none" {
								uplinkParent = n.Name
							}
						}
					}
					localChassis := false
					if opts.remote == "" {
						localChassis = ovnChassisActive(ctx)
					}
					switch {
					case !hasOVNNetwork && !localChassis:
						checks = append(checks, "[SKIP] provider OVN chassis capability (OVN not installed or no chassis detected)")
					case uplinkParent == "":
						// No IPv4-bearing bridge to derive a throwaway switch
						// from; the probe is omitted (as before).
					default:
						probeOVN := fmt.Sprintf("lxm-probe-ovn-%d", os.Getpid())
						_ = svc.DeleteNetwork(ctx, probeOVN)
						err := svc.CreateNetwork(ctx, provider.NetworkCreateRequest{
							Name: probeOVN,
							Type: "ovn",
							Config: map[string]string{
								"network":      uplinkParent,
								"ipv4.address": "10.254.254.1/24",
								"ipv6.address": "none",
							},
						})
						if err == nil {
							n, _, getErr := svc.GetNetwork(ctx, probeOVN)
							if getErr != nil {
								err = fmt.Errorf("network remained in pending state: %w", getErr)
							} else if n == nil || n.Status == "Pending" {
								err = errors.New("network remained in pending state")
							}
						}
						delErr := svc.DeleteNetwork(ctx, probeOVN)
						switch {
						case err != nil && isOVNUplinkRouteError(err):
							// The daemon refuses the logical switch because the
							// uplink has no OVN route: compiled-in support but
							// no chassis is serving the cluster.
							warnings = append(warnings, fmt.Sprintf("OVN is compiled into the provider but no OVN chassis appears to be running on the cluster: %v", err))
							checks = append(checks, "[WARN] provider OVN chassis capability (no chassis detected)")
						case err != nil:
							warnings = append(warnings, fmt.Sprintf("OVN throwaway network probe create failed: %v", err))
							checks = append(checks, "[WARN] provider OVN chassis capability (probe failed)")
						case delErr != nil:
							warnings = append(warnings, fmt.Sprintf("OVN throwaway network probe delete failed: %v", delErr))
							checks = append(checks, "[WARN] provider OVN chassis capability (delete failed)")
						default:
							checks = append(checks, "[OK] provider OVN network capability (probe create/delete)")
						}
					}
				} else {
					checks = append(checks, "[INFO] provider network_ovn extension not present (OVN vswitches unavailable)")
				}

				// Raw Open vSwitch diagnostics (OVS-SPEC §10, issue #26): only
				// when the manifests under targetDir declare ovs: state.
				// Manifest read failures are ignored: doctor inspects, it does
				// not validate.
				if ovsCfg, ovsLoadErr := ovsConfigFromDir(targetDir, logger); ovsLoadErr == nil && ovsCfg != nil && len(ovsCfg.Bridges) > 0 {
					runOvsDoctor(ctx, svc, ovsCfg, &checks, &warnings)
				}
				// Incus 6.0.x + Linux 7.0+ AppArmor label-stacking advisory
				// (issue #73). No false positives for LXD, older kernels,
				// fixed Incus versions or disabled AppArmor.
				facts := doctorFacts{
					ProviderType: doctorProv,
					Local:        doctorLocal,
				}
				if doctorServerFacts != nil {
					facts.ServerVersion = doctorServerFacts.ServerVersion
					facts.KernelVersion = doctorServerFacts.KernelVersion
				}
				if doctorLocal {
					facts.AppArmorEnabled, facts.AppArmorKnown = doctorAppArmorEnabled()
				} else {
					facts.AppArmorKnown = false
				}
				if advCheck, advWarning := appArmorStackingAdvisory(facts); advCheck != "" {
					checks = append(checks, advCheck)
					if advWarning != "" {
						warnings = append(warnings, advWarning)
					}
				}
			} else {
				checks = append(checks, "[SKIP] Remote provider socket check skipped")
			}

			// Provider-aware host group membership (issue #73): lxd on LXD,
			// incus-admin on Incus. Host-local by nature, so a remote invocation
			// reports SKIP with the reason instead of a wrong warning.
			groupCheck, groupWarning := checkProviderGroup(doctorProv, doctorLocal)
			checks = append(checks, groupCheck)
			if groupWarning != "" {
				warnings = append(warnings, groupWarning)
			}

			// Check kernel idmapped mounts
			if _, err := os.Stat("/proc/self/uid_map"); err == nil {
				checks = append(checks, "[OK] Kernel idmapped mounts support")
			} else {
				warnings = append(warnings, "Kernel idmapped mounts support (/proc/self/uid_map) not detected")
				checks = append(checks, "[WARN] Kernel idmapped mounts support")
			}

			// Check /dev/kvm accessibility (issue #22): distinguish an absent
			// device (the kvm module is not loaded) from a present-but-
			// unreadable one (missing kvm group membership). Collapsing the
			// two made the old single warning impossible to act on.
			kvmCheck, kvmWarning := checkKVMAccess("/dev/kvm")
			checks = append(checks, kvmCheck)
			if kvmWarning != "" {
				warnings = append(warnings, kvmWarning)
			}

			// Check un-migrated configs and sensitive path mounts
			configFiles, err := discoverYAMLFiles(targetDir, true, logger)
			if err == nil && len(configFiles) > 0 {
				unmigratedCount := 0
				for _, cf := range configFiles {
					probe, perr := probeManifestFile(cf)
					if perr != nil {
						// Not YAML we can classify; not an lxm manifest concern.
						continue
					}
					// Skip unrelated YAML (mkdocs.yml, Taskfile.yml, ...): lxm
					// manifests declare a schema or carry name/image/base.
					if probe.Schema == "" && probe.Name == "" && probe.Image == "" && !probe.Base {
						continue
					}
					if probe.Schema == "lxm/config/v2" {
						// Base files are intentionally not standalone-loadable
						// (no name) — never report them as un-migrated.
						if probe.Base {
							continue
						}
						if _, err := config.LoadConfig(cf); err != nil {
							unmigratedCount++
							warnings = append(warnings, fmt.Sprintf("Config %s fails to load: %v", cf, err))
						}
						continue
					}
					// v1 schema or legacy no-schema manifest → un-migrated.
					unmigratedCount++
					warnings = append(warnings, fmt.Sprintf("Un-migrated config (missing schema: lxm/config/v2): %s", cf))
				}
				if unmigratedCount == 0 {
					checks = append(checks, "[OK] All discovered configs migrated to lxm/config/v2")
				}
			}

			// Machine interface (issue #73): checks[] + warnings[] are emitted
			// by main.go for --format json; text keeps the historical line
			// format byte-for-byte.
			lastDoctorChecks = parseDoctorChecks(checks)
			lastCommandWarnings = append(lastCommandWarnings, warnings...)

			if opts.format == "text" {
				fmt.Fprintln(stdout, "Running lxm doctor diagnostic checks...")
				for _, c := range checks {
					fmt.Fprintln(stdout, c)
				}
				printWarnings(stderr, warnings, opts.quietWarnings)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&opts.skipRemote, "skip-remote", false, "Skip remote checks")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

// ovnChassisActive reports whether this host runs an active OVN controller —
// the local half of the evidence doctor needs before it runs a functional OVN
// probe (issue #22). It is a package-level variable so tests can stub the
// host probe and keep doctor hermetic.
var ovnChassisActive = detectOVNChassis

// detectOVNChassis cheaply probes the local host for a running
// ovn-controller. Every failure mode — no systemd, no binary, inactive unit,
// timeout — is "no chassis detected": the probe is an optimisation gate, never
// an error source. A remote daemon's chassis shows up instead as a live OVN
// network, which doctor checks separately.
func detectOVNChassis(ctx context.Context) bool {
	systemctlCtx, cancelSystemctl := context.WithTimeout(ctx, 2*time.Second)
	out, err := exec.CommandContext(systemctlCtx, "systemctl", "is-active", "ovn-controller").Output()
	cancelSystemctl()
	if err == nil && strings.TrimSpace(string(out)) == "active" {
		return true
	}
	// Hosts without systemd (or with a differently named unit) can still have
	// the controller process running.
	pgrepCtx, cancelPgrep := context.WithTimeout(ctx, 2*time.Second)
	err = exec.CommandContext(pgrepCtx, "pgrep", "-x", "ovn-controller").Run()
	cancelPgrep()
	return err == nil
}

// isOVNUplinkRouteError matches the daemon's no-chassis failure: an OVN
// logical switch cannot be created until an OVN chassis advertises the
// throwaway network's route on the uplink.
func isOVNUplinkRouteError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Uplink network doesn't contain")
}

// kvmAccessStatus classifies the outcome of opening /dev/kvm into a doctor
// check line and an optional actionable warning (issue #22). A missing device
// means the KVM module is not loaded (or VT-x/AMD-V is off); a permission
// error means the device exists but the user is not in the kvm group.
func kvmAccessStatus(openErr error) (status, warning string) {
	switch {
	case openErr == nil:
		return "[OK] KVM hardware virtualization (/dev/kvm accessible)", ""
	case os.IsNotExist(openErr):
		return "[WARN] KVM hardware virtualization (/dev/kvm missing)",
			"KVM hardware virtualization: /dev/kvm is missing — check the kvm module (kvm_intel/kvm_amd) and VT-x/AMD-V in BIOS"
	case os.IsPermission(openErr):
		return "[WARN] KVM hardware virtualization (permission denied)",
			"/dev/kvm is present but not accessible — add your user to the kvm group: sudo usermod -aG kvm $USER (then log in again)"
	default:
		return "[WARN] KVM hardware virtualization",
			fmt.Sprintf("KVM hardware virtualization (/dev/kvm) not accessible: %v; VMs will run without hardware acceleration or fail to launch", openErr)
	}
}

// checkKVMAccess opens device read/write and classifies the result with
// kvmAccessStatus. The device path is a parameter so tests can point it at a
// path that does not exist.
func checkKVMAccess(device string) (status, warning string) {
	f, err := os.OpenFile(device, os.O_RDWR, 0)
	if err == nil {
		_ = f.Close()
	}
	return kvmAccessStatus(err)
}

// planComputeError maps a reconciler.Compute error to its exit code. A missing
// external storage volume is a state-level error (exit 4, PROVIDER_ERROR); every
// other plan error is a manifest/config-level error (exit 3, CONFIG_ERROR) —
// STORAGE-SPEC §7.6/§11.
func planComputeError(err error) error {
	if _, ok := errors.AsType[*plan.MissingVolumeError](err); ok {
		return &exitError{code: 4, err: err}
	}
	return &exitError{code: 3, err: err}
}

// checkDiskExtensions gates disk features on the LXD API extensions they need
// (STORAGE-SPEC §9). Block-mode disks require `custom_block_volumes`; a
// non-default `io.bus` (`nvme`/`virtio-blk`) additionally requires the
// `disk_io_bus` / `disk_io_bus_virtio_blk` markers. A gate failure is a
// plan-time error, exit 4.
func checkDiskExtensions(svc provider.Driver, configs []*config.Config) error {
	if svc == nil {
		return nil
	}
	hasBlock := false
	hasNonDefaultBus := false
	hasVirtioBlk := false
	for _, conf := range configs {
		for _, d := range conf.Disks {
			if d.Path == "" {
				hasBlock = true
				switch d.Bus {
				case "nvme":
					hasNonDefaultBus = true
				case "virtio-blk":
					hasNonDefaultBus = true
					hasVirtioBlk = true
				}
			}
		}
	}
	if hasBlock && !svc.HasExtension("custom_block_volumes") {
		return &exitError{code: 4, err: fmt.Errorf("provider server lacks the custom_block_volumes extension; block-mode disks require provider with custom block volume support")}
	}
	if hasNonDefaultBus && !svc.HasExtension("disk_io_bus") {
		return &exitError{code: 4, err: fmt.Errorf("provider server lacks the disk_io_bus extension; io.bus values other than virtio-scsi require a newer provider")}
	}
	if hasVirtioBlk && !svc.HasExtension("disk_io_bus_virtio_blk") {
		return &exitError{code: 4, err: fmt.Errorf("provider server lacks the disk_io_bus_virtio_blk extension; io.bus virtio-blk requires a newer provider")}
	}
	return nil
}

// fetchLiveSnapshots returns live instance snapshots and the custom-volume
// metadata (pool → name → volume) for the pools referenced by loaded
// manifests. Volumes are returned alongside the snapshots — not attached to
// them — so they survive an empty instance list (the create path probes
// external volumes on a fresh provider with zero live instances).
func fetchLiveSnapshots(ctx context.Context, svc provider.Driver, configs []*config.Config) (map[string]*plan.InstanceSnapshot, map[string]map[string]*provider.StorageVolume, error) {
	instances, err := svc.ListInstances(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Live custom-volume metadata for the pools referenced by loaded manifests,
	// so disk size diffs and the external-volume probe work offline (plan).
	volumes := make(map[string]map[string]*provider.StorageVolume)
	seenPool := make(map[string]bool)
	for _, conf := range configs {
		for _, d := range conf.Disks {
			if d.Pool == "" || seenPool[d.Pool] {
				continue
			}
			seenPool[d.Pool] = true
			poolVols := make(map[string]*provider.StorageVolume)
			vols, err := svc.GetStoragePoolVolumes(ctx, d.Pool)
			if err != nil {
				return nil, nil, fmt.Errorf("reading storage volumes in pool %q: %w", d.Pool, err)
			}
			for i := range vols {
				if vols[i].Type == "custom" {
					poolVols[vols[i].Name] = &vols[i]
				}
			}
			volumes[d.Pool] = poolVols
		}
	}

	result := make(map[string]*plan.InstanceSnapshot, len(instances))
	for _, full := range instances {
		instName := full.Name
		instType := string(full.Type)
		if instType == "" {
			instType = "container"
		}
		etag := full.ETag
		if etag == "" {
			_, liveETag, err := svc.GetInstance(ctx, instName)
			if err != nil {
				return nil, nil, fmt.Errorf("reading instance %q: %w", instName, err)
			}
			etag = liveETag
		}
		result[instName] = &plan.InstanceSnapshot{
			Name:            full.Name,
			Type:            instType,
			Status:          full.Status,
			StatusCode:      full.StatusCode,
			Architecture:    full.Architecture,
			Location:        full.Location,
			Config:          full.Config,
			ExpandedConfig:  full.ExpandedConfig,
			Devices:         full.Devices,
			ExpandedDevices: full.ExpandedDevices,
			Profiles:        full.Profiles,
			Ephemeral:       full.Ephemeral,
			ETag:            etag,
			HasSnapshots:    len(full.Snapshots) > 0,
		}
	}
	return result, volumes, nil
}

// fetchImageAliases returns the live local-alias inventory — the set of alias
// NAMES from the image store (IMAGE-SPEC §8) — that keys the remote:alias
// cache probe, plus any listing error. The plan/diff commands may run without
// a service (degraded offline mode) and tolerate the error (an empty
// inventory simply plans a fetch); the apply command treats a probe failure as
// fatal (exit 4, like fetchLiveSnapshots) so a broken probe cannot silently
// turn every cached remote image into a redundant simplestreams pull.
func fetchImageAliases(ctx context.Context, svc provider.Driver) (map[string]bool, error) {
	if svc == nil {
		return nil, nil
	}
	aliases, err := svc.GetImageAliases(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(aliases))
	for _, a := range aliases {
		out[a.Name] = true
	}
	return out, nil
}

// resolveDriverFunc connects to a provider driver from resolved targeting options.
type resolveDriverFunc func(opts remote.ResolveOptions) (provider.Driver, error)

func collectManifestRemotes(configs []*config.Config) map[string]remote.RemoteEntry {
	var remotes map[string]remote.RemoteEntry
	for _, c := range configs {
		if c == nil || len(c.Remotes) == 0 {
			continue
		}
		if remotes == nil {
			remotes = make(map[string]remote.RemoteEntry)
		}
		for name, r := range c.Remotes {
			remotes[name] = remote.RemoteEntry{
				Address:           r.Address,
				Provider:          provider.ProviderType(r.Provider),
				Project:           r.Project,
				Protocol:          r.Protocol,
				Insecure:          r.Insecure,
				ServerCertificate: r.ServerCertificate,
				ServerFingerprint: r.ServerFingerprint,
			}
		}
	}
	return remotes
}

func resolveFleetService(baseGetter serviceGetter, configs []*config.Config, opts *cmdOptions, resolve resolveDriverFunc) (provider.Driver, error) {
	manifestRemotes := collectManifestRemotes(configs)

	// 1. CLI flags take highest precedence
	if opts != nil && (opts.provider != "" || opts.remote != "" || opts.target != "" || opts.project != "") {
		resOpts := remote.ResolveOptions{
			Provider:        provider.ProviderType(opts.provider),
			RemoteName:      opts.remote,
			TargetNode:      opts.target,
			Project:         opts.project,
			ManifestRemotes: manifestRemotes,
		}
		d, err := resolve(resOpts)
		if err != nil {
			return nil, fmt.Errorf("resolving provider from CLI flags: %w", err)
		}
		return d, nil
	}

	// 2. Check if manifests declare targeting parameters
	var manifestRemote, manifestProvider, manifestProject, manifestTarget string
	for _, c := range configs {
		if c.Remote != "" {
			if manifestRemote != "" && manifestRemote != c.Remote {
				return nil, &fleetConflictError{
					What: "remote targets", Noun: "remote", Flag: "--remote",
					First: manifestRemote, Second: c.Remote,
				}
			}
			manifestRemote = c.Remote
		}
		if c.Provider != "" {
			if manifestProvider != "" && manifestProvider != c.Provider {
				return nil, &fleetConflictError{
					What: "provider targets", Noun: "provider", Flag: "--provider",
					First: manifestProvider, Second: c.Provider,
				}
			}
			manifestProvider = c.Provider
		}
		if c.Project != "" {
			if manifestProject != "" && manifestProject != c.Project {
				return nil, &fleetConflictError{
					What: "project targets", Noun: "project", Flag: "--project",
					First: manifestProject, Second: c.Project,
				}
			}
			manifestProject = c.Project
		}
		if c.Target != "" {
			if manifestTarget != "" && manifestTarget != c.Target {
				return nil, &fleetConflictError{
					What: "cluster target nodes", Noun: "target", Flag: "--target",
					First: manifestTarget, Second: c.Target,
				}
			}
			manifestTarget = c.Target
		}
	}

	// If any manifest targeting parameter was found across the fleet
	if manifestRemote != "" || manifestProvider != "" || manifestProject != "" || manifestTarget != "" {
		resOpts := remote.ResolveOptions{
			Provider:        provider.ProviderType(manifestProvider),
			RemoteName:      manifestRemote,
			TargetNode:      manifestTarget,
			Project:         manifestProject,
			ManifestRemotes: manifestRemotes,
		}
		d, err := resolve(resOpts)
		if err != nil {
			return nil, fmt.Errorf("resolving provider for fleet targets: %w", err)
		}
		return d, nil
	}

	// 3. Fallback to base getter (default local provider)
	return baseGetter()
}

func resolveProviderType(opts *cmdOptions, svc provider.Driver, configs []*config.Config) string {
	if opts != nil && opts.provider != "" {
		return opts.provider
	}
	for _, conf := range configs {
		if conf != nil && conf.Provider != "" {
			return conf.Provider
		}
	}
	if svc != nil {
		return string(svc.ProviderType())
	}
	return ""
}

// formatPublishedSockets renders published Unix-socket proxies for list/table
// output. When managedOnly is true, foreign proxy devices are omitted.
func formatPublishedSockets(published []sockets.PublishedSocket, managedOnly bool) string {
	parts := make([]string, 0, len(published))
	for _, p := range published {
		if managedOnly && !p.Managed {
			continue
		}
		entry := p.Listen + "->" + p.Connect
		if p.Bind != sockets.BindHost {
			entry += " (" + p.Bind + ")"
		}
		parts = append(parts, entry)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ",")
}

// checkSocketExtensions gates Unix-domain socket proxies on the daemon API
// extensions they need (SOCKETS-SPEC §11). `proxy_unix` covers unix<->unix
// proxy devices; `proxy_unix_dac_properties` covers the listening-socket
// uid/gid/mode ownership options. Both extensions predate lxm's supported
// daemon matrix, so the gate is defensive: it fails with a clear message instead
// of silently degrading on an unusual server. A gate failure is exit 4.
func checkSocketExtensions(svc provider.Driver, configs []*config.Config) error {
	if svc == nil {
		return nil
	}
	needsUnix := false
	needsDAC := false
	for _, conf := range configs {
		if conf == nil || conf.Base || conf.Status == "absent" {
			continue
		}
		for i := range conf.Sockets {
			needsUnix = true
			sock := &conf.Sockets[i]
			if sock.UID != nil || sock.GID != nil || sock.Mode != "" {
				needsDAC = true
			}
		}
	}
	if needsUnix && !svc.HasExtension("proxy_unix") {
		return &exitError{code: 4, err: fmt.Errorf("provider server lacks the proxy_unix extension; Unix-domain socket proxies cannot be created")}
	}
	if needsDAC && !svc.HasExtension("proxy_unix_dac_properties") {
		return &exitError{code: 4, err: fmt.Errorf("provider server lacks the proxy_unix_dac_properties extension; uid/gid/mode socket ownership options require a newer provider")}
	}
	return nil
}

// formatPublishedPorts renders published ports for list/table output. When
// managedOnly is true, foreign proxy devices are omitted (list shows only
// lxm-managed publishers; status shows all with an ownership marker).
func formatPublishedPorts(published []ports.PublishedPort, managedOnly bool) string {
	parts := make([]string, 0, len(published))
	for _, p := range published {
		if managedOnly && !p.Managed {
			continue
		}
		entry := p.Listen + "->" + p.Connect
		if p.Proto != "tcp" {
			entry = p.Proto + ":" + entry
		}
		if p.NAT {
			entry += " (nat)"
		}
		parts = append(parts, entry)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ",")
}
