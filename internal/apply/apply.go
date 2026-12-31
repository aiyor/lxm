package apply

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiyor/lxm/internal/fleet"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/common"
	"github.com/aiyor/lxm/internal/recipe"
)

// ApplyOpts configures execution behavior.
type ApplyOpts struct {
	Jobs         int  `json:"jobs"`
	DryRun       bool `json:"dry_run"`
	Force        bool `json:"force"`
	Prune        bool `json:"prune"`
	IsSingleFile bool `json:"is_single_file"`
	NoStart      bool `json:"no_start"`
	Wait         bool `json:"wait"`
}

// ContainerResult records the execution outcome for a single container.
type ContainerResult struct {
	Container  string `json:"container"`
	Action     string `json:"action"`
	Changed    bool   `json:"changed"`
	OK         bool   `json:"ok"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	// RecipesRun lists the recipes that actually executed during this step
	// (issue #48 R2). Additive JSON: omitted when no recipe ran.
	RecipesRun []string `json:"recipes_run,omitempty"`
	// RecipesSkipped counts declared recipes that did not execute (unchanged
	// digest, noop plan action, or deferred on a stopped instance).
	RecipesSkipped int `json:"recipes_skipped,omitempty"`
	// PowerTransition mirrors the plan step's power transition (start/stop/
	// restart) so machine callers can see that apply restarted the instance
	// for a restart-required config change (issue #69). Additive: omitted when
	// the step has no transition.
	PowerTransition string `json:"power_transition,omitempty"`
}

// NetworkResult records the execution outcome for a single network step
// (create/update ACL or vswitch). Rendered in the envelope's additive
// `network_results` field (§9).
type NetworkResult struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Changed    bool   `json:"changed"`
	OK         bool   `json:"ok"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

// RouteResult records the execution outcome for a single host-route step
// (ROUTES-SPEC §5). Rendered in the envelope's additive `route_results` field.
type RouteResult struct {
	Kind        string   `json:"kind"`
	Member      string   `json:"member"`
	Destination string   `json:"destination"`
	Changed     bool     `json:"changed"`
	OK          bool     `json:"ok"`
	DurationMS  int64    `json:"duration_ms"`
	Error       string   `json:"error,omitempty"`
	Commands    []string `json:"commands,omitempty"`
}

// RouteApplier executes planned host-route steps through the host transport.
// The apply executor runs it after the pre-instance network phase and before
// any instance mutation, because a route's next hop may live on a network
// created in that phase and instances must not start before routes exist
// (ROUTES-SPEC §5).
type RouteApplier interface {
	Apply(ctx context.Context, steps []plan.RouteStep) ([]RouteResult, error)
}

// ErrorInfo describes a structured error entry for result envelope serialization.
type ErrorInfo struct {
	Code      string `json:"code"`
	Container string `json:"container,omitempty"`
	Name      string `json:"name,omitempty"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// ApplyReport summarizes the overall outcome of applying a Plan.
type ApplyReport struct {
	Plan           *plan.Plan        `json:"plan"`
	Results        []ContainerResult `json:"results"`
	NetworkResults []NetworkResult   `json:"network_results,omitempty"`
	RouteResults   []RouteResult     `json:"route_results,omitempty"`
	RecipesRun     []string          `json:"recipes_run,omitempty"`
	RecipesSkipped int               `json:"recipes_skipped,omitempty"`
	ExitCode       int               `json:"exit_code"`
	Errors         []ErrorInfo       `json:"errors"`
	Warnings       []string          `json:"warnings"`
}

// Executor executes a reconciliation Plan against LXD/Incus.
type Executor interface {
	Apply(ctx context.Context, p *plan.Plan, opts ApplyOpts) (*ApplyReport, error)
}

// Services bundles the driver services used by the executor.
type Services = provider.Driver

type defaultExecutor struct {
	driver       provider.Driver
	routeApplier RouteApplier
}

// ExecutorOption configures the default executor without changing the
// NewExecutor(driver) call shape used across the tree.
type ExecutorOption func(*defaultExecutor)

// WithRouteApplier injects the host-route executor. Without it a plan that
// contains RouteSteps is refused instead of silently skipping the route phase.
func WithRouteApplier(applier RouteApplier) ExecutorOption {
	return func(e *defaultExecutor) { e.routeApplier = applier }
}

// NewExecutor creates a new default Executor using the provided provider Driver.
func NewExecutor(driver provider.Driver, opts ...ExecutorOption) Executor {
	e := &defaultExecutor{driver: driver}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

func (e *defaultExecutor) Apply(ctx context.Context, p *plan.Plan, opts ApplyOpts) (*ApplyReport, error) {
	if p == nil {
		return nil, fmt.Errorf("plan cannot be nil")
	}

	report := &ApplyReport{
		Plan:           p,
		Results:        []ContainerResult{},
		NetworkResults: []NetworkResult{},
		Errors:         []ErrorInfo{},
		Warnings:       []string{},
		ExitCode:       0,
	}

	// Single-file prune restriction (C2)
	if opts.IsSingleFile && opts.Prune {
		report.ExitCode = 2 // USAGE_ERROR
		report.Errors = append(report.Errors, ErrorInfo{
			Code:    "USAGE_ERROR",
			Message: "--prune is restricted to directory targets",
		})
		return report, fmt.Errorf("--prune is restricted to directory targets")
	}

	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = 5
	}

	sem := make(chan struct{}, jobs)
	var mu sync.Mutex
	var wg sync.WaitGroup

	worstExitCode := 0

	// Phase -1: remote-image fetch ops (image: remote:alias, IMAGE-SPEC §9).
	// Every fetch must land before any instance mutation, so it runs first —
	// before the volume and network phases. Ops are deduplicated by
	// (RemoteURL, Alias, Type) so a shared base image across a fleet is
	// fetched once. A fetch failure aborts the apply (phase-abort semantics)
	// with exit 4; "Alias already exists" is treated as success (§7.7).
	// Dry-run never touches the remote.
	if !opts.DryRun {
		imageFailed := false
		for _, op := range dedupImageOps(p.Steps) {
			if err := e.executeImageOp(ctx, op); err != nil {
				imageFailed = true
				_, retryable := common.ClassifyError(err, "update")
				// Spec §7.4: transient network errors are marked retryable.
				// A fetch that times out (waitOpContext deadline) is transient
				// but ClassifyError only marks ETag/412 conflicts, so flag
				// the deadline case explicitly.
				if errors.Is(err, context.DeadlineExceeded) {
					retryable = true
				}
				report.Errors = append(report.Errors, ErrorInfo{
					Code:      "PROVIDER_ERROR",
					Message:   fmt.Sprintf("fetching image %q from remote %q: %v", op.Alias, op.RemoteURL, err),
					Retryable: retryable,
				})
				worstExitCode = selectWorstExitCode(worstExitCode, 4)
				break
			}
		}
		if imageFailed {
			report.ExitCode = worstExitCode
			return report, nil
		}
	}

	// Phase 0: storage volume ops (STORAGE-SPEC §10). VolumeOps (create/grow)
	// must complete before any instance mutation and before the network phase.
	// Volume deletions are deferred to Phase 3 (after instance devices are detached).
	// A failure aborts the apply (phase-abort semantics) with exit 4. Dry-run never
	// touches storage volumes.
	if !opts.DryRun {
		storageFailed := false
		for _, step := range p.Steps {
			if step.Action != "delete" {
				e.backfillVolumeMarkers(ctx, step)
			}
			for _, op := range step.VolumeOps {
				if op.Op == "delete" {
					continue // Defer to Phase 3
				}
				if err := e.executeVolumeOp(ctx, op); err != nil {
					storageFailed = true
					report.Errors = append(report.Errors, ErrorInfo{
						Code:      "PROVIDER_ERROR",
						Container: step.Container,
						Message:   fmt.Sprintf("storage volume %q in pool %q: %v", op.Name, op.Pool, err),
					})
					worstExitCode = selectWorstExitCode(worstExitCode, 4)
					break
				}
			}
			if storageFailed {
				break
			}
		}
		if storageFailed {
			report.ExitCode = worstExitCode
			return report, nil
		}
	}

	// Phase 1: pre-instance network steps (ACLs, then vswitches).
	// A network-step error aborts the apply before any instance step runs.
	preNetSteps, postNetSteps := partitionNetworkSteps(p.NetworkSteps)
	networkFailed := false
	for _, nstep := range preNetSteps {
		startTs := time.Now()
		nres, errInfo, warnMsg := e.executeNetworkStep(ctx, nstep, opts)
		nres.DurationMS = time.Since(startTs).Milliseconds()

		report.NetworkResults = append(report.NetworkResults, nres)
		if warnMsg != "" {
			report.Warnings = append(report.Warnings, warnMsg)
		}
		if errInfo != nil {
			networkFailed = true
			report.Errors = append(report.Errors, *errInfo)
			worstExitCode = selectWorstExitCode(worstExitCode, errorCodeToExit(errInfo.Code))
			break
		}
	}
	if networkFailed {
		report.ExitCode = worstExitCode
		return report, nil
	}

	if !opts.DryRun {
		for _, nstep := range preNetSteps {
			if nstep.Kind == "create_vswitch" && nstep.Changed {
				// Allow daemon dnsmasq fork to initialize directory structures on newly created bridges
				time.Sleep(300 * time.Millisecond)
				break
			}
		}
	}

	// Phase 1.5: fleet host routes (ROUTES-SPEC §5). This runs after the
	// pre-instance network phase (a `via` may be an address on a network
	// created there) and before any instance mutation (an instance must not
	// start before the routes it needs exist). A failure aborts the apply
	// before the instance phase. A plan with route steps and no applier wired
	// is an internal error: never silently skip host routes.
	if len(p.RouteSteps) > 0 {
		if e.routeApplier == nil {
			report.Errors = append(report.Errors, ErrorInfo{
				Code:    "INTERNAL_ERROR",
				Message: fmt.Sprintf("plan contains %d host-route step(s) but no host-route applier is wired; refusing to skip them", len(p.RouteSteps)),
			})
			report.ExitCode = 1
			return report, nil
		}
		if !opts.DryRun {
			results, routeErr := e.routeApplier.Apply(ctx, p.RouteSteps)
			for _, r := range results {
				report.RouteResults = append(report.RouteResults, RouteResult{
					Kind:        r.Kind,
					Member:      r.Member,
					Destination: r.Destination,
					Changed:     r.Changed,
					OK:          r.OK,
					DurationMS:  r.DurationMS,
					Error:       r.Error,
					Commands:    r.Commands,
				})
			}
			if routeErr != nil {
				exitCode := routeFailureExitCode(routeErr)
				report.Errors = append(report.Errors, ErrorInfo{
					Code:    exitToErrorCode(exitCode),
					Message: fmt.Sprintf("applying host-route steps: %v", routeErr),
				})
				worstExitCode = selectWorstExitCode(worstExitCode, exitCode)
				report.ExitCode = worstExitCode
				return report, nil
			}
		}
	}

	// Phase 2: instance steps (creates, updates, rebuilds, device detachments).
	for _, step := range p.Steps {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()

			startTs := time.Now()
			res, errInfo, warnMsg := e.executeStep(ctx, step, opts)
			res.DurationMS = time.Since(startTs).Milliseconds()

			mu.Lock()
			defer mu.Unlock()

			report.Results = append(report.Results, res)
			report.RecipesRun = append(report.RecipesRun, res.RecipesRun...)
			report.RecipesSkipped += res.RecipesSkipped
			if len(warnMsg) > 0 {
				report.Warnings = append(report.Warnings, warnMsg...)
			}
			if errInfo != nil {
				report.Errors = append(report.Errors, *errInfo)
				code := errorCodeToExit(errInfo.Code)
				worstExitCode = selectWorstExitCode(worstExitCode, code)
			}
		})
	}

	wg.Wait()

	// Phase 3: post-instance storage volume deletions (detached in Phase 2).
	if !opts.DryRun {
		seenVols := make(map[string]bool)
		for _, step := range p.Steps {
			for _, op := range step.VolumeOps {
				if op.Op != "delete" {
					continue
				}
				key := op.Pool + "/" + op.Name
				if seenVols[key] {
					continue
				}
				seenVols[key] = true
				if err := e.executeVolumeOp(ctx, op); err != nil {
					report.Errors = append(report.Errors, ErrorInfo{
						Code:      "PROVIDER_ERROR",
						Container: step.Container,
						Message:   fmt.Sprintf("deleting storage volume %q in pool %q: %v", op.Name, op.Pool, err),
					})
					worstExitCode = selectWorstExitCode(worstExitCode, 4)
				}
			}
		}
	}

	// Phase 4: post-instance network bridge & ACL deletions.
	for _, nstep := range postNetSteps {
		startTs := time.Now()
		nres, errInfo, warnMsg := e.executeNetworkStep(ctx, nstep, opts)
		nres.DurationMS = time.Since(startTs).Milliseconds()

		report.NetworkResults = append(report.NetworkResults, nres)
		if warnMsg != "" {
			report.Warnings = append(report.Warnings, warnMsg)
		}
		if errInfo != nil {
			report.Errors = append(report.Errors, *errInfo)
			worstExitCode = selectWorstExitCode(worstExitCode, errorCodeToExit(errInfo.Code))
		}
	}

	report.ExitCode = worstExitCode
	return report, nil
}

// partitionNetworkSteps splits network steps into pre-instance (create/update
// ACLs and vswitches) and post-instance (delete_vswitch).
func partitionNetworkSteps(steps []plan.NetworkStep) (pre, post []plan.NetworkStep) {
	sorted := sortNetworkSteps(steps)
	for _, s := range sorted {
		if s.Kind == "delete_vswitch" {
			post = append(post, s)
		} else {
			pre = append(pre, s)
		}
	}
	return pre, post
}

// sortNetworkSteps orders network steps so ACL steps run before vswitch steps.
func sortNetworkSteps(steps []plan.NetworkStep) []plan.NetworkStep {
	out := make([]plan.NetworkStep, len(steps))
	copy(out, steps)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && plan.NetworkStepKindOrder(out[j-1].Kind) > plan.NetworkStepKindOrder(out[j].Kind); j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// executeVolumeOp applies one idempotent storage-volume mutation (Phase 0/3).
func (e *defaultExecutor) executeVolumeOp(ctx context.Context, op plan.VolumeOp) error {
	switch op.Op {
	case "create":
		vol, _, err := e.driver.GetStoragePoolVolume(ctx, op.Pool, "custom", op.Name)
		if err != nil {
			if code, _ := common.ClassifyError(err, "lookup"); code == 5 {
				return e.createVolume(ctx, op)
			}
			return err
		}
		if vol.ContentType != op.ContentType {
			return fmt.Errorf("volume exists with content type %q, disk requires %q", vol.ContentType, op.ContentType)
		}
		return e.growIfNeeded(ctx, op)
	case "grow":
		return e.growIfNeeded(ctx, op)
	case "delete":
		return e.deleteVolume(ctx, op)
	default:
		return fmt.Errorf("unknown volume op %q", op.Op)
	}
}

func (e *defaultExecutor) createVolume(ctx context.Context, op plan.VolumeOp) error {
	req := provider.StorageVolumeCreateRequest{
		Name:        op.Name,
		Type:        "custom",
		ContentType: op.ContentType,
		Config: map[string]string{
			"user.lxm.managed": "true",
		},
	}
	if op.Size != "" {
		req.Config["size"] = op.Size
	}
	return e.driver.CreateStoragePoolVolume(ctx, op.Pool, req)
}

func (e *defaultExecutor) deleteVolume(ctx context.Context, op plan.VolumeOp) error {
	err := e.driver.DeleteStoragePoolVolume(ctx, op.Pool, "custom", op.Name)
	if err != nil {
		if code, _ := common.ClassifyError(err, "lookup"); code == 5 {
			return nil // idempotent success if already absent
		}
		return err
	}
	return nil
}

// backfillVolumeMarkers ensures managed custom volumes attached to active instances
// carry user.lxm.managed: "true" and tracking metadata even in steady-state (no-diff).
func (e *defaultExecutor) backfillVolumeMarkers(ctx context.Context, step plan.Step) {
	for _, d := range step.ManagedDisks {
		vol, etag, err := e.driver.GetStoragePoolVolume(ctx, d.Pool, "custom", d.Source)
		if err != nil || vol == nil {
			continue
		}
		if vol.Config == nil || vol.Config["user.lxm.managed"] != "true" {
			put := provider.StorageVolumeUpdateRequest{
				Config:      vol.Config,
				Description: vol.Description,
			}
			if put.Config == nil {
				put.Config = make(map[string]string)
			}
			put.Config["user.lxm.managed"] = "true"
			put.Config["user.lxm.instance"] = step.Container
			put.Config["user.lxm.disk"] = d.Name
			_ = e.driver.UpdateStoragePoolVolume(ctx, d.Pool, "custom", d.Source, put, etag)
		}
	}
}

// dedupImageOps collects the distinct fetch ops across all steps,
// deduplicated by (RemoteURL, Alias, Type) so a shared base image is fetched
// once per apply (IMAGE-SPEC §9). Order follows plan step order.
func dedupImageOps(steps []plan.Step) []plan.ImageOp {
	seen := make(map[string]bool)
	var out []plan.ImageOp
	for _, step := range steps {
		for _, op := range step.ImageOps {
			key := op.RemoteURL + "\x00" + op.Alias + "\x00" + op.Type
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, op)
		}
	}
	return out
}

// executeImageOp applies one idempotent remote-image fetch (Phase -1,
// IMAGE-SPEC §9). "Alias already exists" is a success/no-op: it means
// another concurrent apply already fetched and tagged the image (§7.7).
func (e *defaultExecutor) executeImageOp(ctx context.Context, op plan.ImageOp) error {
	err := e.driver.CopyRemoteImage(ctx, op.RemoteURL, op.Alias, op.Type, op.LocalAlias)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "alias already exists") {
		return nil
	}
	return err
}

// refreshImageRecord re-records user.lxm.image on the live instance after a
// rebuild (the non-fallback recreate path).
func (e *defaultExecutor) refreshImageRecord(ctx context.Context, step plan.Step) error {
	if step.InstancesPost == nil {
		return nil
	}
	image := step.InstancesPost.Config["user.lxm.image"]
	if image == "" {
		return nil
	}
	inst, etag, err := e.driver.GetInstance(ctx, step.Container)
	if err != nil {
		return err
	}
	put := inst.Writable()
	if put.Config == nil {
		put.Config = make(map[string]string)
	}
	put.Config["user.lxm.image"] = image
	return e.driver.UpdateInstance(ctx, step.Container, put, etag)
}

// growIfNeeded grows the volume when the desired size exceeds the live size.
// No-ops when sizes are unparsable or already satisfied.
func (e *defaultExecutor) growIfNeeded(ctx context.Context, op plan.VolumeOp) error {
	vol, etag, err := e.driver.GetStoragePoolVolume(ctx, op.Pool, "custom", op.Name)
	if err != nil {
		return err
	}
	if op.Size == "" {
		return nil
	}
	liveSize := vol.Config["size"]
	if liveSize == "" {
		return nil
	}
	liveBytes, err := common.ParseByteSizeString(liveSize)
	if err != nil {
		return fmt.Errorf("parsing live size %q for volume %q: %w", liveSize, op.Name, err)
	}
	desiredBytes, err := common.ParseByteSizeString(op.Size)
	if err != nil {
		return fmt.Errorf("parsing desired size %q for volume %q: %w", op.Size, op.Name, err)
	}
	if desiredBytes <= liveBytes {
		return nil
	}
	put := provider.StorageVolumeUpdateRequest{Config: maps.Clone(vol.Config)}
	if put.Config == nil {
		put.Config = make(map[string]string)
	}
	put.Config["size"] = op.Size
	return e.driver.UpdateStoragePoolVolume(ctx, op.Pool, "custom", op.Name, put, etag)
}

// stopBeforeDelete stops the instance so a non-forced delete can proceed.
func (e *defaultExecutor) stopBeforeDelete(ctx context.Context, name string) error {
	inst, _, err := e.driver.GetInstance(ctx, name)
	if err != nil {
		if code, _ := common.ClassifyError(err, "lookup"); code == 5 {
			return nil // already gone: nothing to stop
		}
		return err
	}
	if inst.StatusCode == 102 || inst.Status == "Stopped" {
		return nil
	}
	return e.driver.UpdateInstanceState(ctx, name, "stop", true)
}

// isNotFound reports whether err is a not-found error, so delete and
// recreate steps stay idempotent when a container vanishes between plan and
// apply.
func (e *defaultExecutor) isNotFound(err error) bool {
	code, _ := common.ClassifyError(err, "lookup")
	return code == 5
}

func (e *defaultExecutor) executeStep(ctx context.Context, step plan.Step, opts ApplyOpts) (ContainerResult, *ErrorInfo, []string) {
	res := ContainerResult{
		Container:       step.Container,
		Action:          step.Action,
		Changed:         step.Changed,
		OK:              true,
		PowerTransition: step.PowerTransition,
	}

	select {
	case <-ctx.Done():
		return ContainerResult{
			Container: step.Container,
			Action:    step.Action,
			OK:        false,
			Error:     "operation cancelled by user interrupt",
		}, &ErrorInfo{
			Code:      "INTERNAL_ERROR",
			Container: step.Container,
			Message:   "operation cancelled by user interrupt",
		}, nil
	default:
	}

	if opts.DryRun {
		var warns []string
		res.RecipesRun, res.RecipesSkipped, warns = e.predictDryRunRecipes(ctx, step, opts)
		if len(res.RecipesRun) > 0 {
			res.Changed = true
		}
		return res, nil, warns
	}

	if step.Action == "noop" {
		var warns []string
		if len(step.Recipes) > 0 {
			// Decide whether any recipe needs to run BEFORE the readiness gate:
			// a converged `2 noop` apply must not probe the guest (issue #48
			// F6). The order key and stale-key cleanup are still reconciled
			// without executing anything.
			recExec, recipeErrInfo := e.planRecipeExecution(ctx, step, opts)
			if recipeErrInfo != nil {
				res.OK = false
				recipeErrInfo, warns = annotatePostMutationFailure(step, recipeErrInfo, warns)
				res.Error = recipeErrInfo.Message
				return res, recipeErrInfo, warns
			}
			if recExec.needsRun() && (step.WaitPolicy != nil || step.Wait) {
				waitErrInfo, waitWarns := e.checkWaitPolicy(ctx, step, opts)
				warns = append(warns, waitWarns...)
				if waitErrInfo != nil {
					res.OK = false
					waitErrInfo, warns = annotatePostMutationFailure(step, waitErrInfo, warns)
					res.Error = waitErrInfo.Message
					return res, waitErrInfo, warns
				}
			}
			recipeErrInfo, outcome := e.applyRecipeExecution(ctx, step, opts, recExec)
			warns = append(warns, outcome.warnings...)
			res.RecipesRun = outcome.ran
			res.RecipesSkipped = outcome.skipped
			if len(outcome.ran) > 0 {
				res.Changed = true
			}
			if recipeErrInfo != nil {
				res.OK = false
				recipeErrInfo, warns = annotatePostMutationFailure(step, recipeErrInfo, warns)
				res.Error = recipeErrInfo.Message
				return res, recipeErrInfo, warns
			}
		}
		return res, nil, warns
	}

	// Initial-step ETag Verification (F1)
	if step.Action != "create" && step.ETag != "" {
		inst, currentETag, err := e.driver.GetInstance(ctx, step.Container)
		if err == nil && inst != nil {
			if currentETag != "" && currentETag != step.ETag {
				res.OK = false
				res.Error = fmt.Sprintf("etag mismatch: %s modified externally", instanceLabel(inst))
				return res, &ErrorInfo{
					Code:      "PROVIDER_ERROR",
					Container: step.Container,
					Message:   fmt.Sprintf("etag mismatch: %s modified externally", instanceLabel(inst)),
					Retryable: true,
				}, nil
			}
		}
	}

	var opErr error
	switch step.Action {
	case "create":
		req := provider.InstanceCreateRequest{
			Name: step.Container,
		}
		if step.InstancesPost != nil {
			req = *step.InstancesPost
		}
		for attempt := 0; attempt < 10; attempt++ {
			opErr = e.driver.CreateInstance(ctx, req)
			if opErr == nil {
				break
			}
			if strings.Contains(opErr.Error(), "does not exist") || strings.Contains(opErr.Error(), "no such file or directory") {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			break
		}
		if opErr == nil && !opts.NoStart && (step.PowerTransition == "start" || step.PowerTransition == "") {
			for attempt := 0; attempt < 10; attempt++ {
				opErr = e.driver.UpdateInstanceState(ctx, step.Container, "start", false)
				if opErr == nil {
					break
				}
				if strings.Contains(opErr.Error(), "does not exist") || strings.Contains(opErr.Error(), "no such file or directory") {
					time.Sleep(500 * time.Millisecond)
					continue
				}
				break
			}
		}

	case "update":
		// Fresh ETag and instance re-fetch immediately before PUT
		inst, freshETag, err := e.driver.GetInstance(ctx, step.Container)
		if err != nil {
			opErr = err
		} else {
			put := provider.InstanceUpdateRequest{}
			if step.InstancePut != nil {
				put = *step.InstancePut
			}

			isLiveRunning := inst != nil && (inst.Status == "Running" || inst.StatusCode == 103)
			restartAfter := false
			if isLiveRunning && (step.PowerTransition == "restart" || step.PowerTransition == "stop") {
				if err := e.driver.UpdateInstanceState(ctx, step.Container, "stop", false); err != nil {
					opErr = err
				} else {
					if step.PowerTransition == "restart" {
						restartAfter = true
					}
					// Re-fetch ETag after stopping instance
					_, freshETag, err = e.driver.GetInstance(ctx, step.Container)
					if err != nil {
						opErr = err
					}
				}
			}

			if opErr == nil {
				opErr = e.driver.UpdateInstance(ctx, step.Container, put, freshETag)
				if opErr == nil {
					if restartAfter {
						opErr = e.driver.UpdateInstanceState(ctx, step.Container, "start", false)
					} else if step.PowerTransition != "" && step.PowerTransition != "restart" && step.PowerTransition != "stop" {
						opErr = e.driver.UpdateInstanceState(ctx, step.Container, step.PowerTransition, false)
					}
				}
			}
		}

	case "recreate":
		if step.PurgeSnapshots && !opts.Force {
			res.OK = false
			res.Error = "rebuild requires --force gate when instance snapshots exist"
			return res, &ErrorInfo{
				Code:      "CONFIG_ERROR",
				Container: step.Container,
				Message:   "rebuild: WARNING — all instance snapshots will be permanently destroyed (requires --force)",
			}, nil
		}

		if step.RebuildFallback {
			if !opts.Force {
				res.OK = false
				res.Error = "recreate fallback requires --force"
				return res, &ErrorInfo{
					Code:      "CONFIG_ERROR",
					Container: step.Container,
					Message:   "recreate (delete + create: WARNING — all instance snapshots will be permanently destroyed) requires --force",
				}, nil
			}
			if err := e.stopBeforeDelete(ctx, step.Container); err != nil {
				opErr = err
			} else if err := e.driver.DeleteInstance(ctx, step.Container); err != nil && !e.isNotFound(err) {
				opErr = err
			} else {
				createReq := provider.InstanceCreateRequest{Name: step.Container}
				if step.InstancesPost != nil {
					createReq = *step.InstancesPost
				}
				opErr = e.driver.CreateInstance(ctx, createReq)
				if opErr == nil && !opts.NoStart && step.PowerTransition == "start" {
					opErr = e.driver.UpdateInstanceState(ctx, step.Container, "start", false)
				}
			}
		} else {
			req := provider.InstanceRebuildRequest{}
			if step.RebuildPost != nil {
				req = *step.RebuildPost
			}
			// In-place rebuild requires a stopped instance on LXD/Incus
			// ("Instance must be stopped to be rebuilt"), and a container
			// rebuild does not boot the guest afterwards. Honor the plan's
			// power transition around the rebuild so a running instance ends
			// up running again (pre-existing gap found by the #72 live gate).
			if inst, _, gerr := e.driver.GetInstance(ctx, step.Container); gerr == nil && inst != nil &&
				(inst.Status == "Running" || inst.StatusCode == 103) {
				if stopErr := e.driver.UpdateInstanceState(ctx, step.Container, "stop", false); stopErr != nil {
					opErr = stopErr
				}
			}
			if opErr == nil {
				opErr = e.driver.RebuildInstance(ctx, step.Container, req)
			}
			if opErr == nil {
				opErr = e.refreshImageRecord(ctx, step)
			}
			if opErr == nil && !opts.NoStart && step.PowerTransition == "start" {
				opErr = e.driver.UpdateInstanceState(ctx, step.Container, "start", false)
			}
		}

	case "delete":
		if err := e.stopBeforeDelete(ctx, step.Container); err != nil {
			opErr = err
		} else if err := e.driver.DeleteInstance(ctx, step.Container); err != nil && !e.isNotFound(err) {
			opErr = err
		}

	case "start":
		if !opts.NoStart {
			opErr = e.driver.UpdateInstanceState(ctx, step.Container, "start", false)
		}

	case "stop":
		opErr = e.driver.UpdateInstanceState(ctx, step.Container, "stop", false)
	}

	if opErr == nil && (step.Action == "recreate" || step.Action == "delete") {
		_ = fleet.DefaultKnownHostsManager().PurgeContainerKeyContext(ctx, step.Container)
	}

	if opErr != nil {
		res.OK = false
		res.Error = opErr.Error()
		if errors.Is(opErr, context.Canceled) || errors.Is(opErr, context.DeadlineExceeded) || ctx.Err() != nil {
			return res, &ErrorInfo{
				Code:      "INTERNAL_ERROR",
				Container: step.Container,
				Message:   "operation cancelled by user interrupt",
			}, nil
		}
		code, retryable := common.ClassifyError(opErr, "update")
		errCodeStr := exitToErrorCode(code)
		message := opErr.Error()
		// Mount sources are resolved on the member that runs the instance, not
		// on the machine running lxm (issue #53). When an instance mutation
		// fails and the request carries host mounts, point at that contract so
		// a remote provider's raw "source not found" is actionable.
		if step.Action == "create" || step.Action == "update" || step.Action == "recreate" {
			if hint := mountSourceHint(step); hint != "" {
				message += "; " + hint
			}
		}
		return res, &ErrorInfo{
			Code:      errCodeStr,
			Container: step.Container,
			Message:   message,
			Retryable: retryable,
		}, nil
	}

	// Post-mutation safety policy: wait and recipes. A step that leaves the
	// guest stopped (stop action, state: stopped, or a delete) cannot run
	// recipes: predicted recipe work is reported with an explicit warning
	// instead of being dropped silently (issue #48 review P2-4). Every declared
	// recipe is counted as skipped, matching the noop/stopped-instance paths and
	// the dry-run prediction (round-2 N2).
	var warnMsg []string
	if step.Action != "delete" {
		if step.Action == "stop" || step.PowerTransition == "stop" {
			res.RecipesSkipped = declaredRecipeCount(step)
			if n := plannedRecipeRuns(step, opts); n > 0 {
				warnMsg = append(warnMsg, recipeSkippedByStopWarning(e.stepInstanceLabel(ctx, step), step.Container, n))
				// A recreate replaced the root filesystem before recipes were
				// skipped. Clearing the selected recipes' digests is the same
				// guarantee P1-2 gives for a failed recreate: the next plan must
				// not mistake the old (matching) digests for convergence.
				if step.Action == "recreate" {
					recExec, recipeErrInfo := e.planRecipeExecution(ctx, step, opts)
					if recipeErrInfo != nil {
						res.OK = false
						res.Error = recipeErrInfo.Message
						return res, recipeErrInfo, warnMsg
					}
					if recExec != nil && recExec.needsRun() {
						if stateErr := e.persistRecipeState(ctx, step, recExec, make([]bool, len(recExec.items))); stateErr != nil {
							res.OK = false
							res.Error = stateErr.Message
							return res, stateErr, warnMsg
						}
					}
				}
			}
		} else {
			waitErrInfo, wMsg := e.checkWaitPolicy(ctx, step, opts)
			warnMsg = append(warnMsg, wMsg...)
			if waitErrInfo != nil {
				res.OK = false
				waitErrInfo, warnMsg = annotatePostMutationFailure(step, waitErrInfo, warnMsg)
				res.Error = waitErrInfo.Message
				return res, waitErrInfo, warnMsg
			}

			recipeErrInfo, outcome := e.executeRecipes(ctx, step, opts)
			warnMsg = append(warnMsg, outcome.warnings...)
			res.RecipesRun = outcome.ran
			res.RecipesSkipped = outcome.skipped
			if len(outcome.ran) > 0 {
				res.Changed = true
			}
			if recipeErrInfo != nil {
				res.OK = false
				recipeErrInfo, warnMsg = annotatePostMutationFailure(step, recipeErrInfo, warnMsg)
				res.Error = recipeErrInfo.Message
				return res, recipeErrInfo, warnMsg
			}
		}
	}

	return res, nil, warnMsg
}

// stepInstanceLabel reports the type-aware noun for a step's instance. It uses
// the live instance when available and falls back to the create payload type
// (a create step has no live instance yet before apply, e.g. in dry-run), and
// finally to the neutral word "instance".
func (e *defaultExecutor) stepInstanceLabel(ctx context.Context, step plan.Step) string {
	if inst, _, err := e.driver.GetInstance(ctx, step.Container); err == nil && inst != nil {
		return instanceLabel(inst)
	}
	if step.InstancesPost != nil && step.InstancesPost.Type != "" {
		return instanceTypeLabel(step.InstancesPost.Type)
	}
	return "instance"
}

// predictDryRunRecipes predicts the recipe outcome for `apply --dry-run` using
// both the plan actions and the live instance state. A dry run on a stopped
// instance (or a step that stops it) must report the same skipped recipes and
// warning as the real apply, otherwise the predicted run list lies to CI
// consumers (issue #48 review P2-5).
func (e *defaultExecutor) predictDryRunRecipes(ctx context.Context, step plan.Step, opts ApplyOpts) ([]string, int, []string) {
	run, skipped := predictRecipeRun(step, opts)
	if len(run) == 0 {
		return run, skipped, nil
	}
	if e.dryRunGuestRunning(ctx, step, opts) {
		return run, skipped, nil
	}
	label := e.stepInstanceLabel(ctx, step)
	var warn string
	if step.Action == "stop" || step.PowerTransition == "stop" {
		warn = recipeSkippedByStopWarning(label, step.Container, len(run))
	} else {
		warn = recipeSkippedWarning(label, step.Container, len(run))
	}
	return nil, skipped + len(run), []string{warn}
}

// dryRunGuestRunning predicts whether the guest will be running when the
// post-mutation recipe phase would execute for this step. It mirrors apply's
// post-mutation power handling: a stop transition leaves the guest stopped, a
// start transition starts it unless --no-start is given, and steps without a
// transition keep the live power state.
//
// A recreate needs special care (round-2 N1): an in-place rebuild never starts
// the guest (apply does not call UpdateInstanceState for it), so the live power
// state is what the real recipe phase sees — a running guest keeps running even
// with --no-start, and a stopped guest stays stopped even when the manifest
// wants it running. Only the delete+create fallback creates a new guest, which
// is started only when apply starts it (PowerTransition start and no
// --no-start).
func (e *defaultExecutor) dryRunGuestRunning(ctx context.Context, step plan.Step, opts ApplyOpts) bool {
	if step.Action == "stop" || step.PowerTransition == "stop" {
		return false
	}
	switch step.Action {
	case "create", "start":
		return !opts.NoStart
	case "recreate":
		// Both the delete+create fallback and the in-place rebuild leave the
		// guest stopped: an in-place rebuild requires a stopped instance on
		// LXD/Incus. The guest is running again only when the plan's start
		// transition executes (i.e. not --no-start).
		return !opts.NoStart && step.PowerTransition == "start"
	case "update":
		if step.PowerTransition == "start" || step.PowerTransition == "restart" {
			return true
		}
	}
	inst, _, err := e.driver.GetInstance(ctx, step.Container)
	if err != nil || inst == nil {
		return false
	}
	return instanceRunning(inst)
}

var transientAgentErrors = []string{
	"LXD VM agent is not currently running",
	"Incus VM agent is not currently running",
	"VM agent isn't currently running",
	"VM agent is not currently running",
	"agent isn't currently running",
	"agent is not currently running",
	"agent not running",
	"Failed connecting to lxd-agent",
	"Failed connecting to incus-agent",
	"The LXD agent is not running on this instance",
	"The Incus agent is not running on this instance",
	"The agent is not running on this instance",
	"LXD agent not running",
	"Incus agent not running",
	"Failed to connect to lxd-agent",
	"Failed to connect to incus-agent",
	"Failed to connect to instance socket",
	"websocket: close 1006 (abnormal closure)",
}

// IsTransientAgentError reports whether an execution error indicates a transient agent offline state.
func IsTransientAgentError(errMsg string) bool {
	for _, pattern := range transientAgentErrors {
		if strings.Contains(errMsg, pattern) {
			return true
		}
	}
	return false
}

// checkWaitPolicy runs the readiness gates for one step. It returns a
// structured error for a hard failure plus any warnings accumulated along the
// way (soft waits and tool-absent fallbacks). All diagnostics use the live
// instance type (instanceLabel) or the neutral word "instance" when no live
// instance is available (issue #48 F5).
func (e *defaultExecutor) checkWaitPolicy(ctx context.Context, step plan.Step, opts ApplyOpts) (*ErrorInfo, []string) {
	var warnings []string
	if step.WaitPolicy == nil && !step.Wait {
		return nil, nil
	}

	required := true
	if step.WaitPolicy != nil {
		required = step.WaitPolicy.Required
	}
	if envReq := os.Getenv("LXM_WAIT_REQUIRED"); envReq != "" {
		required = (envReq == "true" || envReq == "1")
	}
	if opts.Wait {
		required = true
	}

	select {
	case <-ctx.Done():
		return &ErrorInfo{
			Code:      "INTERNAL_ERROR",
			Container: step.Container,
			Message:   "wait policy cancelled by user interrupt",
		}, warnings
	default:
	}

	if step.WaitPolicy != nil && (strings.HasPrefix(step.WaitPolicy.CloudInit, "timeout") || strings.HasPrefix(step.WaitPolicy.Network, "timeout") || strings.HasPrefix(step.WaitPolicy.Agent, "timeout") || strings.HasPrefix(step.WaitPolicy.Exec, "timeout")) {
		if required {
			return &ErrorInfo{
				Code:      "WAIT_TIMEOUT",
				Container: step.Container,
				Message:   "wait policy timed out",
			}, warnings
		}
		return nil, []string{fmt.Sprintf("wait policy timed out on instance %q (soft wait)", step.Container)}
	}

	inst, _, instErr := e.driver.GetInstance(ctx, step.Container)
	running := instErr == nil && instanceRunning(inst)
	label := instanceLabel(inst) // "instance" when there is no live instance

	pollInterval := func() time.Duration {
		interval := 2 * time.Second
		if step.WaitPolicy != nil && step.WaitPolicy.Poll != "" {
			if d, err := time.ParseDuration(step.WaitPolicy.Poll); err == nil && d > 0 {
				interval = d
			}
		}
		return interval
	}

	// 0. VM Agent/Boot Handshake Gate (VM instances only). This gates boot
	// completion, not mere agent reachability (issue #48 F3).
	if running && isVirtualMachine(inst) {
		agentTimeout := 120 * time.Second
		if step.WaitPolicy != nil && step.WaitPolicy.Agent != "" {
			if d, err := time.ParseDuration(step.WaitPolicy.Agent); err == nil {
				agentTimeout = d
			}
		}

		agentCtx, cancelAgent := context.WithTimeout(ctx, agentTimeout)
		defer cancelAgent()

		agentReady := func() bool {
			execCtx, cancelExec := context.WithTimeout(agentCtx, 3*time.Second)
			res, execErr := e.driver.ExecInstance(execCtx, step.Container, []string{"systemctl", "is-system-running"}, 0, nil)
			cancelExec()
			if execErr != nil {
				if IsTransientAgentError(execErr.Error()) {
					return false
				}
				// The agent answered but the probe failed for a non-transient
				// reason (typically the image has no systemctl): boot
				// completion cannot be observed, so accept agent reachability
				// rather than turning an unsupported probe into a timeout.
				return true
			}
			out := strings.ToLower(res.Stdout)
			if res.ExitCode == 0 || strings.Contains(out, "running") || strings.Contains(out, "degraded") {
				// degraded is accepted deliberately: failed units are common on
				// fresh images and are not necessarily fatal for provisioning.
				return true
			}
			if res.ExitCode == 127 || strings.Contains(out, "not found") || strings.Contains(strings.ToLower(res.Stderr), "not found") {
				return true
			}
			return false
		}

		ready := agentReady()
		if !ready {
			ticker := time.NewTicker(pollInterval())
			defer ticker.Stop()
		agentLoop:
			for {
				select {
				case <-agentCtx.Done():
					break agentLoop
				case <-ticker.C:
					if ready = agentReady(); ready {
						break agentLoop
					}
				}
			}
		}

		if !ready {
			if ctx.Err() != nil {
				return &ErrorInfo{
					Code:      "INTERNAL_ERROR",
					Container: step.Container,
					Message:   "wait policy cancelled by user interrupt",
				}, warnings
			}
			if required {
				return &ErrorInfo{
					Code:      "WAIT_TIMEOUT",
					Container: step.Container,
					Message:   fmt.Sprintf("agent wait timed out after %s on %s %q", agentTimeout, label, step.Container),
				}, warnings
			}
			warnings = append(warnings, fmt.Sprintf("agent wait timed out after %s on %s %q (soft wait)", agentTimeout, label, step.Container))
		}
	}

	cloudInitMissing := false

	// 1. cloud-init gate. A missing binary does NOT return early: it warns and
	// falls through to the exec/network readiness gates (issue #48 F1).
	if step.WaitPolicy != nil && step.WaitPolicy.CloudInit != "" && running {
		timeout := 600 * time.Second
		if d, err := time.ParseDuration(step.WaitPolicy.CloudInit); err == nil {
			timeout = d
		}
		waitCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		type execOutcome struct {
			res provider.ExecResult
			err error
		}
		doneChan := make(chan execOutcome, 1)
		go func() {
			res, execErr := e.driver.ExecInstance(waitCtx, step.Container, []string{"cloud-init", "status", "--wait"}, 0, nil)
			doneChan <- execOutcome{res: res, err: execErr}
		}()

		select {
		case out := <-doneChan:
			// A cancel can race the exec result: if the caller's context is
			// already done, report the interrupt instead of a stale probe
			// outcome (deterministic cancellation behaviour).
			if ctx.Err() != nil {
				return &ErrorInfo{
					Code:      "INTERNAL_ERROR",
					Container: step.Container,
					Message:   "wait policy cancelled by user interrupt",
				}, warnings
			}
			switch {
			case out.err != nil:
				// The daemon reports a missing binary as an exec error rather
				// than exit code 127 ("Command not found"). An image without
				// cloud-init can never satisfy the wait, so treat it exactly
				// like the 127 branch: warn and fall through to the exec
				// readiness gates instead of failing a create that already
				// succeeded (issue #34 + issue #48 F1).
				if isExecutableNotFoundError(out.err) {
					cloudInitMissing = true
					warnings = append(warnings, fmt.Sprintf("cloud-init not installed on %s %q; falling back to exec readiness", label, step.Container))
				} else {
					return &ErrorInfo{
						Code:      "PROVIDER_ERROR",
						Container: step.Container,
						Message:   fmt.Sprintf("cloud-init wait exec error on %s %q: %v", label, step.Container, out.err),
						Retryable: true,
					}, warnings
				}
			case out.res.ExitCode != 0:
				switch {
				case out.res.ExitCode == 127 || strings.Contains(out.res.Stderr, "executable file not found"):
					cloudInitMissing = true
					warnings = append(warnings, fmt.Sprintf("cloud-init not installed on %s %q; falling back to exec readiness", label, step.Container))
				case required:
					return &ErrorInfo{
						Code:      "WAIT_TIMEOUT",
						Container: step.Container,
						Message:   fmt.Sprintf("cloud-init wait status exited %d on %s %q", out.res.ExitCode, label, step.Container),
					}, warnings
				default:
					warnings = append(warnings, fmt.Sprintf("cloud-init wait status exited %d on %s %q (soft wait)", out.res.ExitCode, label, step.Container))
				}
			}
		case <-waitCtx.Done():
			if ctx.Err() != nil || errors.Is(waitCtx.Err(), context.Canceled) {
				return &ErrorInfo{
					Code:      "INTERNAL_ERROR",
					Container: step.Container,
					Message:   "wait policy cancelled by user interrupt",
				}, warnings
			}
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				if required {
					return &ErrorInfo{
						Code:      "WAIT_TIMEOUT",
						Container: step.Container,
						Message:   fmt.Sprintf("cloud-init wait timed out after %s on %s %q", timeout, label, step.Container),
					}, warnings
				}
				warnings = append(warnings, fmt.Sprintf("cloud-init wait timed out after %s on %s %q (soft wait)", timeout, label, step.Container))
			}
		}
	}

	// 2. Explicit exec-reachability gate (wait.exec, issue #48 F2). This is the
	// opt-in fail-loud fallback for images without cloud-init: with
	// required: true a timeout fails the apply (exit 7), otherwise it warns.
	if step.WaitPolicy != nil && step.WaitPolicy.Exec != "" && !strings.HasPrefix(step.WaitPolicy.Exec, "timeout") && running {
		execTimeout := 60 * time.Second
		if d, err := time.ParseDuration(step.WaitPolicy.Exec); err == nil {
			execTimeout = d
		}
		if cloudInitMissing {
			warnings = append(warnings, fmt.Sprintf("waiting for exec on %q (no cloud-init)", step.Container))
		}
		execCtx, cancelExec := context.WithTimeout(ctx, execTimeout)
		defer cancelExec()

		ready := false
	execLoop:
		for {
			res, execErr := e.driver.ExecInstance(execCtx, step.Container, []string{"/bin/sh", "-c", "exit 0"}, 0, nil)
			if execErr == nil && res.ExitCode == 0 {
				ready = true
				break execLoop
			}
			select {
			case <-execCtx.Done():
				break execLoop
			case <-time.After(pollInterval()):
			}
		}

		if !ready {
			if ctx.Err() != nil {
				return &ErrorInfo{
					Code:      "INTERNAL_ERROR",
					Container: step.Container,
					Message:   "wait policy cancelled by user interrupt",
				}, warnings
			}
			suffix := ""
			if cloudInitMissing {
				suffix = " (no cloud-init)"
			}
			if required {
				return &ErrorInfo{
					Code:      "WAIT_TIMEOUT",
					Container: step.Container,
					Message:   fmt.Sprintf("exec readiness probe timed out after %s on %s %q%s", execTimeout, label, step.Container, suffix),
				}, warnings
			}
			warnings = append(warnings, fmt.Sprintf("exec readiness probe timed out after %s on %s %q (soft wait)", execTimeout, label, step.Container))
		}
	}

	// 3. Network gate: poll for an assigned IP address (exec readiness). This
	// is also the fall-through gate after a missing cloud-init, but only when
	// it was explicitly declared or when wait.exec is set: the default
	// `network: 60s` must not turn an image without cloud-init into a hard
	// failure (issue #34 contract, review P2-1). When neither fallback gate
	// exists the create still succeeds, with an explicit warning that nothing
	// was waited on.
	networkDeclared := step.WaitPolicy != nil && step.WaitPolicy.Presence["network"]
	execDeclared := step.WaitPolicy != nil && step.WaitPolicy.Exec != "" && !strings.HasPrefix(step.WaitPolicy.Exec, "timeout")
	networkFallbackUsable := !cloudInitMissing || networkDeclared || execDeclared
	if step.WaitPolicy != nil && step.WaitPolicy.Network != "" && !strings.HasPrefix(step.WaitPolicy.Network, "timeout") && networkFallbackUsable {
		if running {
			netTimeout := 60 * time.Second
			if d, err := time.ParseDuration(step.WaitPolicy.Network); err == nil {
				netTimeout = d
			}
			netCtx, cancelNet := context.WithTimeout(ctx, netTimeout)
			defer cancelNet()

			netReady := false
			ticker := time.NewTicker(200 * time.Millisecond)
			defer ticker.Stop()

		netLoop:
			for {
				select {
				case <-netCtx.Done():
					break netLoop
				case <-ticker.C:
					res, execErr := e.driver.ExecInstance(netCtx, step.Container, []string{"hostname", "-I"}, 0, nil)
					if execErr == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
						netReady = true
						break netLoop
					}
					// The daemon reports a missing binary as an exec error
					// rather than exit 127 (same shape as cloud-init, issue
					// #34). Warn and skip the gate instead of polling to the
					// timeout (review P2-2).
					if isExecutableNotFoundError(execErr) {
						warnings = append(warnings, fmt.Sprintf("hostname not installed on %s %q (skipping network wait)", label, step.Container))
						return nil, warnings
					}
					if execErr == nil && (res.ExitCode == 127 || strings.Contains(res.Stderr, "executable file not found")) {
						warnings = append(warnings, fmt.Sprintf("hostname not installed on %s %q (skipping network wait)", label, step.Container))
						return nil, warnings
					}
				}
			}

			if !netReady {
				if ctx.Err() != nil {
					return &ErrorInfo{
						Code:      "INTERNAL_ERROR",
						Container: step.Container,
						Message:   "network wait policy cancelled by user interrupt",
					}, warnings
				}
				if required {
					return &ErrorInfo{
						Code:      "WAIT_TIMEOUT",
						Container: step.Container,
						Message:   fmt.Sprintf("network wait timed out after %s on %s %q", netTimeout, label, step.Container),
					}, warnings
				}
				warnings = append(warnings, fmt.Sprintf("network wait timed out after %s on %s %q (soft wait)", netTimeout, label, step.Container))
			}
		}
	}
	if cloudInitMissing && !networkDeclared && !execDeclared {
		warnings = append(warnings, fmt.Sprintf(
			"no readiness gate available on %s %q (no cloud-init; declare wait.exec to fail closed)", label, step.Container))
	}

	return nil, warnings
}

// recipeItem is one resolved, declared recipe together with the digest
// decision taken for this apply.
type recipeItem struct {
	stepIdx     int
	meta        *recipe.RecipeMetadata
	runAs       string
	key         string
	displayName string
	desiredHash string
	// stored is the live digest before this apply ("" = absent). A recipe
	// selected to run but not completed has this key cleared so the next plan
	// cannot mistake an old matching digest for a converged recipe (review
	// P1-2).
	stored string
	run    bool
	// upgradeOnly marks a recipe whose stored pre-v2 digest still matches the
	// legacy computation: it must NOT run, only its digest is upgraded.
	upgradeOnly bool
}

// recipeExecution is the per-step recipe state computed before executing
// anything: the authoritative (digest-based) counterpart of the plan.
type recipeExecution struct {
	inst         *provider.Instance
	items        []recipeItem
	staleKeys    []string
	desiredOrder string
	storedOrder  string
	declared     int
}

// needsRun reports whether at least one declared recipe executes.
func (r *recipeExecution) needsRun() bool {
	for i := range r.items {
		if r.items[i].run {
			return true
		}
	}
	return false
}

// orderSettled reports whether the declared order may be persisted. The order
// key is the only evidence that a reorder still has to be applied, so it is
// written only when every declared recipe is either already up to date
// (digest match under the new order) or completed successfully — never after a
// stop-skip or a failure, which must retry the reorder on the next apply
// (issue #48 review P1-3). A nil completed slice means no execution was
// attempted for this step.
func (r *recipeExecution) orderSettled(completed []bool) bool {
	if r.declared == 0 {
		return true
	}
	if completed == nil {
		return !r.needsRun()
	}
	for i := range r.items {
		if r.items[i].run && !completed[i] {
			return false
		}
	}
	return true
}

// stateDirty reports whether the order key, a stale key, or a legacy digest
// needs a config write even when no recipe executes.
func (r *recipeExecution) stateDirty(completed []bool) bool {
	if len(r.staleKeys) > 0 {
		return true
	}
	if r.declared > 0 {
		// A pending (unsettled) reorder must not be written; keeping the old
		// order is what makes the next apply retry it.
		return r.orderSettled(completed) && r.storedOrder != r.desiredOrder
	}
	return r.storedOrder != ""
}

// planRecipeExecution recomputes the recipe digests from the manifest files and
// the live config and decides, per recipe, whether it must run. Apply is
// hash-authoritative: the plan's predicted actions are only a shortcut and are
// never trusted blindly.
func (e *defaultExecutor) planRecipeExecution(ctx context.Context, step plan.Step, opts ApplyOpts) (*recipeExecution, *ErrorInfo) {
	inst, _, err := e.driver.GetInstance(ctx, step.Container)
	if err != nil || inst == nil {
		return nil, &ErrorInfo{
			Code:      "TARGET_NOT_FOUND",
			Container: step.Container,
			Message:   fmt.Sprintf("instance %q not found for recipe execution", step.Container),
		}
	}

	exec := &recipeExecution{inst: inst}
	declaredKeys := make(map[string]bool, len(step.Recipes))
	var orderParts []string

	for i, rStep := range step.Recipes {
		if rStep.Action == plan.RecipeActionForget {
			continue
		}
		rMeta, loadErr := recipe.LoadRecipe(rStep.Path, step.ConfigBaseDir)
		if loadErr != nil {
			return nil, &ErrorInfo{
				Code:      "CONFIG_ERROR",
				Container: step.Container,
				Message:   loadErr.Error(),
			}
		}
		key := rStep.Key
		if key == "" {
			key = recipe.PathQualifiedHashKey(rStep.Path, rMeta.Name)
		}
		runAs := recipe.EffectiveRunAs(rMeta, rStep.RunAs)
		desired, hashErr := recipe.ComputeRecipeHashV2(rMeta, step.ConfigBaseDir, runAs)
		if hashErr != nil {
			return nil, &ErrorInfo{
				Code:      "CONFIG_ERROR",
				Container: step.Container,
				Message:   hashErr.Error(),
			}
		}
		stored := inst.Config[key]
		item := recipeItem{
			stepIdx:     i,
			meta:        rMeta,
			runAs:       runAs,
			key:         key,
			displayName: rStep.DisplayName(),
			desiredHash: desired,
			stored:      stored,
		}
		item.run = recipeMustRun(step, rStep, opts, stored, desired, &item, rMeta)
		exec.items = append(exec.items, item)
		declaredKeys[key] = true
		orderParts = append(orderParts, key)
	}

	exec.declared = len(exec.items)
	exec.desiredOrder = plan.RecipeOrderValue(orderParts)
	exec.storedOrder = inst.Config[recipe.OrderStateKey]

	// Order is state: a reorder cannot be expressed with per-recipe content
	// digests, so the documented policy is to re-run every declared recipe in
	// the new order (issue #48 B3). The relative-order comparison is shared
	// with plan so a mere addition/removal never re-runs the survivors (review
	// P1-1).
	if plan.RecipeOrderChanged(exec.storedOrder, exec.desiredOrder) {
		for i := range exec.items {
			exec.items[i].run = true
			exec.items[i].upgradeOnly = false
		}
	}

	// Stale keys: anything in the lxm-owned recipe hash namespace that is no
	// longer declared. apply deletes these keys (no exec, no snapshot).
	for key := range inst.Config {
		if declaredKeys[key] {
			continue
		}
		if _, ok := recipe.HashKeyID(key); ok {
			exec.staleKeys = append(exec.staleKeys, key)
		}
	}
	slices.Sort(exec.staleKeys)

	return exec, nil
}

// recipeMustRun decides one recipe's execution and records the
// legacy-digest-upgrade-only case.
func recipeMustRun(step plan.Step, rStep plan.RecipeStep, opts ApplyOpts, stored, desired string, item *recipeItem, rMeta *recipe.RecipeMetadata) bool {
	if opts.Force || step.Action == "create" || step.Action == "recreate" ||
		rStep.Action == plan.RecipeActionRun || rStep.Action == plan.RecipeActionReorder || rStep.RerunAlways {
		return true
	}
	switch {
	case stored == "":
		return true
	case stored == desired:
		return false
	case recipe.IsLegacyDigest(stored):
		legacyHash, err := recipe.ComputeRecipeHash(rMeta, step.ConfigBaseDir)
		if err == nil && legacyHash == stored {
			item.upgradeOnly = true
			return false
		}
		// A legacy computation failure cannot happen here (the v2 digest read
		// the same files); running the recipe surfaces any real error.
		return true
	default:
		return true
	}
}

// predictRecipeRun predicts recipe executions for a dry run from the plan
// actions, without touching the guest or the manifest files.
func predictRecipeRun(step plan.Step, opts ApplyOpts) ([]string, int) {
	var run []string
	skipped := 0
	for _, r := range step.Recipes {
		if r.Action == plan.RecipeActionForget {
			continue
		}
		if opts.Force || r.Action == plan.RecipeActionRun || r.Action == plan.RecipeActionReorder || r.RerunAlways || r.Action == "" {
			run = append(run, r.DisplayName())
			continue
		}
		skipped++
	}
	return run, skipped
}

// recipeOutcome carries the executed/skipped recipes and warnings of one step.
type recipeOutcome struct {
	ran      []string
	skipped  int
	warnings []string
}

// executeRecipes is the non-noop entry point: plan, then apply.
func (e *defaultExecutor) executeRecipes(ctx context.Context, step plan.Step, opts ApplyOpts) (*ErrorInfo, recipeOutcome) {
	if len(step.Recipes) == 0 {
		return nil, recipeOutcome{}
	}
	exec, errInfo := e.planRecipeExecution(ctx, step, opts)
	if errInfo != nil {
		return errInfo, recipeOutcome{}
	}
	return e.applyRecipeExecution(ctx, step, opts, exec)
}

// applyRecipeExecution executes the recipes planned for run, takes at most one
// pre-recipe snapshot, and reconciles the state keys.
func (e *defaultExecutor) applyRecipeExecution(ctx context.Context, step plan.Step, opts ApplyOpts, exec *recipeExecution) (*ErrorInfo, recipeOutcome) {
	var out recipeOutcome

	var runIdx []int
	for i := range exec.items {
		if exec.items[i].run {
			runIdx = append(runIdx, i)
		}
	}

	// Never exec on a stopped guest (issue #48 B10). State bookkeeping (stale
	// keys) still happens, but no digest or order key is written: the order key
	// must stay as-is so a reorder is retried after start (review P1-3), and
	// the unexecuted digests are untouched so the next apply runs them.
	if len(runIdx) > 0 && !instanceRunning(exec.inst) {
		out.skipped = exec.declared
		out.warnings = append(out.warnings, recipeSkippedWarning(instanceLabel(exec.inst), step.Container, len(runIdx)))
		var completed []bool
		if step.Action == "recreate" {
			// The rebuild already replaced the root filesystem; keeping the old
			// matching digests would make the next plan report convergence and
			// never run the recipes on the new rootfs (review P1-2 rationale).
			completed = make([]bool, len(exec.items))
		}
		if errInfo := e.persistRecipeState(ctx, step, exec, completed); errInfo != nil {
			return errInfo, out
		}
		return nil, out
	}

	if len(runIdx) == 0 {
		out.skipped = exec.declared
		if errInfo := e.persistRecipeState(ctx, step, exec, nil); errInfo != nil {
			return errInfo, out
		}
		return nil, out
	}

	// At most one pre-recipe snapshot per step, taken before the first actual
	// run and only when at least one recipe that will run asks for one.
	// `rerun: always` follows exactly the same rule.
	for _, i := range runIdx {
		if exec.items[i].meta.IsSnapshotEnabled() {
			snapName := fmt.Sprintf("user.lxm.snap.%s-%d", step.Container, time.Now().UnixNano())
			if snapErr := e.driver.CreateInstanceSnapshot(ctx, step.Container, snapName, false); snapErr != nil {
				return &ErrorInfo{
					Code:      "PROVIDER_ERROR",
					Container: step.Container,
					Message:   fmt.Sprintf("creating snapshot %q on %q: %v", snapName, step.Container, snapErr),
				}, out
			}
			break
		}
	}

	completed := make([]bool, len(exec.items))
	for _, i := range runIdx {
		item := &exec.items[i]
		select {
		case <-ctx.Done():
			e.persistRecipeStateInterrupted(ctx, step, exec, completed)
			return &ErrorInfo{
				Code:      "INTERNAL_ERROR",
				Container: step.Container,
				Message:   "recipe execution cancelled by user interrupt",
			}, out
		default:
		}

		var sudoerCleanup string
		if item.meta.Sudo && item.runAs != "root" && item.runAs != "" {
			if !isValidUsername(item.runAs) {
				_ = e.persistRecipeState(ctx, step, exec, completed)
				return &ErrorInfo{
					Code:      "CONFIG_ERROR",
					Container: step.Container,
					Message:   fmt.Sprintf("invalid recipe run_as username %q", item.runAs),
				}, out
			}

			sudoerRule := fmt.Sprintf("%s ALL=(ALL) NOPASSWD:ALL\n", item.runAs)
			sudoerPath := fmt.Sprintf("/etc/sudoers.d/99-lxm-recipe-%s", sanitizeSafeFilename(item.meta.Name))
			if err := e.driver.CreateInstanceFile(ctx, step.Container, sudoerPath, strings.NewReader(sudoerRule), 0440, 0, 0); err != nil {
				return &ErrorInfo{
					Code:      "PROVIDER_ERROR",
					Container: step.Container,
					Message:   fmt.Sprintf("injecting recipe sudoers drop-in %s: %v", sudoerPath, err),
				}, out
			}
			sudoerCleanup = sudoerPath

			// Run visudo -c -f <path> to validate syntax inside the instance if
			// visudo is present.
			visudoRes, visudoErr := e.driver.ExecInstance(ctx, step.Container, []string{"visudo", "-c", "-f", sudoerPath}, 0, nil)
			if visudoErr == nil && visudoRes.ExitCode != 0 && visudoRes.ExitCode != 127 && !strings.Contains(visudoRes.Stderr, "not found") {
				_ = e.driver.DeleteInstanceFile(ctx, step.Container, sudoerPath)
				return &ErrorInfo{
					Code:      "CONFIG_ERROR",
					Container: step.Container,
					Message:   fmt.Sprintf("visudo validation failed for recipe %q: %s", item.meta.Name, strings.TrimSpace(visudoRes.Stderr)),
				}, out
			}
		}

		scripts := item.meta.Scripts
		if len(scripts) == 0 {
			scripts = []string{step.Recipes[item.stepIdx].Path}
		}

		var recipeErr *ErrorInfo
		for _, scriptFile := range scripts {
			execRes, _, execErr := recipe.ExecuteRecipeScriptContext(ctx, e.driver, step.Container, scriptFile, step.ConfigBaseDir, item.runAs, item.meta.Env, item.meta.Retries)
			if execErr != nil || execRes.ExitCode != 0 {
				if errors.Is(execErr, context.Canceled) || errors.Is(execErr, context.DeadlineExceeded) || ctx.Err() != nil {
					recipeErr = &ErrorInfo{
						Code:      "INTERNAL_ERROR",
						Container: step.Container,
						Message:   "recipe execution cancelled by user interrupt",
					}
					break
				}
				errMsg := execRes.Stderr
				if errMsg == "" {
					if execErr != nil {
						errMsg = execErr.Error()
					} else {
						errMsg = fmt.Sprintf("recipe script %q failed with exit code %d", scriptFile, execRes.ExitCode)
					}
				}
				recipeErr = &ErrorInfo{
					Code:      "EXEC_FAILED",
					Container: step.Container,
					Message:   errMsg,
				}
				break
			}
		}

		if sudoerCleanup != "" {
			_ = e.driver.DeleteInstanceFile(ctx, step.Container, sudoerCleanup)
		}
		if recipeErr != nil {
			// Persist only the recipes that completed (their work is done and
			// must not be repeated); the failed recipes lose their digest so the
			// next apply retries them (review P1-2). A cancellation may already
			// have killed the apply context, so the state write uses a detached
			// context in that case.
			if recipeErr.Code == "INTERNAL_ERROR" || ctx.Err() != nil {
				e.persistRecipeStateInterrupted(ctx, step, exec, completed)
			} else {
				_ = e.persistRecipeState(ctx, step, exec, completed)
			}
			return recipeErr, out
		}

		completed[i] = true
		if item.displayName != "" {
			out.ran = append(out.ran, item.displayName)
		}
	}

	out.skipped = exec.declared - len(out.ran)
	if errInfo := e.persistRecipeState(ctx, step, exec, completed); errInfo != nil {
		return errInfo, out
	}
	return nil, out
}

// persistRecipeState writes the recipe state keys (v2 digests for recipes that
// ran or upgraded, the order key, and stale-key deletions) in one config PUT.
// It is a no-op when the live config already matches.
func (e *defaultExecutor) persistRecipeState(ctx context.Context, step plan.Step, exec *recipeExecution, completed []bool) *ErrorInfo {
	if !exec.needsStateWrite(completed) {
		return nil
	}

	live, freshETag, err := e.driver.GetInstance(ctx, step.Container)
	if err != nil || live == nil {
		return &ErrorInfo{
			Code:      "PROVIDER_ERROR",
			Container: step.Container,
			Message:   fmt.Sprintf("fetching instance %q to update recipe metadata: %v", step.Container, err),
		}
	}
	put := live.Writable()
	if put.Config == nil {
		put.Config = make(map[string]string)
	}

	changed := false
	for i := range exec.items {
		item := &exec.items[i]
		if !item.upgradeOnly && (!item.run || completed == nil || !completed[i]) {
			continue
		}
		if put.Config[item.key] != item.desiredHash {
			put.Config[item.key] = item.desiredHash
			changed = true
		}
	}
	// A recipe selected to run but not completed (failure, interrupt, deferred
	// stop) must not keep an old digest that happens to equal the desired one:
	// the rebuild/reorder preserved it, so a later plan would report noop_recipe
	// and silently claim convergence (issue #48 review P1-2). Clearing the key
	// guarantees the next plan sees stored=="" and retries the recipe.
	if completed != nil {
		for i := range exec.items {
			item := &exec.items[i]
			if !item.run || completed[i] || item.stored == "" {
				continue
			}
			if _, ok := put.Config[item.key]; ok {
				delete(put.Config, item.key)
				changed = true
			}
		}
	}
	for _, key := range exec.staleKeys {
		if _, ok := put.Config[key]; ok {
			delete(put.Config, key)
			changed = true
		}
	}
	// The order key is persisted only once the reorder is settled. On a
	// stop-skip or a failure the old value is kept so the reorder is retried on
	// the next apply (issue #48 review P1-3). When recipes are removed entirely
	// the key is deleted, which is also a settled state.
	if exec.declared > 0 {
		if exec.orderSettled(completed) && put.Config[recipe.OrderStateKey] != exec.desiredOrder {
			put.Config[recipe.OrderStateKey] = exec.desiredOrder
			changed = true
		}
	} else if _, ok := put.Config[recipe.OrderStateKey]; ok {
		delete(put.Config, recipe.OrderStateKey)
		changed = true
	}
	if !changed {
		return nil
	}
	if putErr := e.driver.UpdateInstance(ctx, step.Container, put, freshETag); putErr != nil {
		return &ErrorInfo{
			Code:      "PROVIDER_ERROR",
			Container: step.Container,
			Message:   fmt.Sprintf("updating recipe metadata on %q: %v", step.Container, putErr),
		}
	}
	return nil
}

// persistRecipeStateInterrupted flushes recipe state after an interruption
// using a context detached from the apply context: a cancelled context would
// make the provider write fail, leaving a recipe that did not complete with a
// matching digest and silently claiming convergence on the next plan (review
// P1-2). Best effort by design — the interrupt must not be delayed by more than
// a short state write.
func (e *defaultExecutor) persistRecipeStateInterrupted(ctx context.Context, step plan.Step, exec *recipeExecution, completed []bool) {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = e.persistRecipeState(persistCtx, step, exec, completed)
}

// needsStateWrite reports whether persistRecipeState could change anything.
func (r *recipeExecution) needsStateWrite(completed []bool) bool {
	if r.stateDirty(completed) {
		return true
	}
	for i := range r.items {
		item := &r.items[i]
		if item.upgradeOnly {
			return true
		}
		if !item.run {
			continue
		}
		if completed == nil {
			continue
		}
		if completed[i] {
			return true
		}
		// A selected-but-uncompleted recipe with a stored digest is cleared.
		if item.stored != "" {
			return true
		}
	}
	return false
}

// mountSourceHint returns an actionable hint for a failed instance mutation
// when the request carries host mounts (issue #53). Mount device names use the
// plan's "mount<N>" convention; managed-volume disks use other names and are
// not host paths, so they are ignored.
func mountSourceHint(step plan.Step) string {
	var devices map[string]map[string]string
	if step.InstancesPost != nil && len(step.InstancesPost.Devices) > 0 {
		devices = step.InstancesPost.Devices
	} else if step.InstancePut != nil && len(step.InstancePut.Devices) > 0 {
		devices = step.InstancePut.Devices
	}
	if len(devices) == 0 {
		return ""
	}
	var sources []string
	for name, props := range devices {
		if !strings.HasPrefix(name, "mount") || props["type"] != "disk" {
			continue
		}
		if source := props["source"]; strings.HasPrefix(source, "/") {
			sources = append(sources, source)
		}
	}
	if len(sources) == 0 {
		return ""
	}
	slices.Sort(sources)
	return fmt.Sprintf("mount source(s) %s are resolved on the member that runs the instance, not on the machine running lxm; verify they exist there",
		strings.Join(sources, ", "))
}

func instanceRunning(inst *provider.Instance) bool {
	return inst != nil && (inst.Status == "Running" || inst.StatusCode == 103)
}

func isVirtualMachine(inst *provider.Instance) bool {
	if inst == nil {
		return false
	}
	return inst.Type == provider.InstanceTypeVM || inst.Type == provider.InstanceTypeVirtualMachine || string(inst.Type) == "virtual-machine"
}

// Exit-code Precedence: 1 (internal) > 4 (provider) > 5 (target) > 6 (execution) > 7 (wait)
func selectWorstExitCode(current, newCode int) int {
	return output.SelectWorstExitCode(current, newCode)
}

func errorCodeToExit(code string) int {
	return output.ErrorCodeToExitCode(code)
}

func exitToErrorCode(code int) string {
	return output.ExitCodeToErrorCode(code)
}

// routeFailureExitCode maps a host-route applier error to the CLI exit-code
// contract. Route errors expose ExitCode(): configuration/foreign-route
// conflicts are 3 (CONFIG_ERROR), transport failures are 4 (PROVIDER_ERROR).
// Unknown errors fall back to 4 because the route provider only fails while
// executing host commands.
func routeFailureExitCode(err error) int {
	var coder interface{ ExitCode() int }
	if errors.As(err, &coder) {
		if code := coder.ExitCode(); code != 0 {
			return code
		}
	}
	return 4
}

func isValidUsername(user string) bool {
	if len(user) == 0 || len(user) > 32 {
		return false
	}
	for i, r := range user {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' {
			continue
		}
		if (r >= '0' && r <= '9') || r == '-' {
			if i == 0 {
				return false
			}
			continue
		}
		if r == '$' && i == len(user)-1 {
			continue
		}
		return false
	}
	return true
}

func sanitizeSafeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	res := b.String()
	if res == "" {
		return "unnamed"
	}
	return res
}

// instanceLabel renders a type-aware noun for messages about one live
// instance. Callers with no live instance (or an unknown type) should use the
// neutral word "instance" instead.
func instanceLabel(inst *provider.Instance) string {
	if inst == nil {
		return "instance"
	}
	return instanceTypeLabel(inst.Type)
}

// instanceTypeLabel renders the type-aware noun for an instance type. Only a
// definite VM type yields "virtual machine"; every other value (including the
// empty/dead-reckoned type) is described as a container, matching how the
// provider treats a missing type.
func instanceTypeLabel(t provider.InstanceType) string {
	if t == provider.InstanceTypeVM || t == provider.InstanceTypeVirtualMachine || string(t) == "virtual-machine" {
		return "virtual machine"
	}
	return "container"
}

// recipeSkippedWarning is the single warning shape for recipes that were
// predicted to run but cannot execute because the guest is stopped. It is used
// by the execution path and by dry-run prediction so both report the same
// reason (issue #48 review P2-4/P2-5).
func recipeSkippedWarning(label, instance string, count int) string {
	return fmt.Sprintf("%s %q is not running; skipping %d recipe(s)", label, instance, count)
}

// recipeSkippedByStopWarning is the warning shape for a step that is skipped
// because the plan itself stops (or keeps stopped) the guest, so the recipe
// phase never runs. The suffix states the reason instead of implying the guest
// was already stopped before the step.
func recipeSkippedByStopWarning(label, instance string, count int) string {
	return fmt.Sprintf("%s %q is not running after the planned stop; skipping %d recipe(s)", label, instance, count)
}

// plannedRecipeRuns counts the recipes the plan predicts will execute for a
// step under the current options. It mirrors predictRecipeRun's decision and is
// used where the recipe phase is skipped entirely (a stop/power-off step) so
// predicted work is not dropped silently.
func plannedRecipeRuns(step plan.Step, opts ApplyOpts) int {
	run, _ := predictRecipeRun(step, opts)
	return len(run)
}

// declaredRecipeCount counts the declared recipe entries of a step (stale
// forget_recipe entries are not declarations and never execute). It is the
// skipped count reported when a step skips its whole recipe phase.
func declaredRecipeCount(step plan.Step) int {
	n := 0
	for _, r := range step.Recipes {
		if r.Action == plan.RecipeActionForget {
			continue
		}
		n++
	}
	return n
}

// isExecutableNotFoundError reports whether an instance exec failed because the
// binary does not exist inside the instance (LXD/Incus surface this as an exec
// error, not as exit code 127). Used to soft-skip readiness waits on images
// without the tooling (issue #34).
func isExecutableNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"command not found",
		"executable file not found",
		"no such file or directory",
		"not found in $path",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// annotatePostMutationFailure frames a failed post-mutation step (readiness
// wait, recipe) in terms of the object state. A failed apply conventionally
// means nothing happened; after a create/recreate/update that is wrong, and the
// operator's next action differs (issue #34). The object is never rolled back —
// the message says so and states that re-running apply is safe.
func annotatePostMutationFailure(step plan.Step, errInfo *ErrorInfo, warnings []string) (*ErrorInfo, []string) {
	if errInfo == nil {
		return nil, warnings
	}
	var state string
	switch step.Action {
	case "create":
		state = fmt.Sprintf("instance %q was created and is now managed by lxm", step.Container)
	case "recreate":
		state = fmt.Sprintf("instance %q was recreated and is now managed by lxm", step.Container)
	case "update":
		state = fmt.Sprintf("instance %q was updated before the step failed", step.Container)
	case "noop":
		state = fmt.Sprintf("instance %q already existed and was not changed", step.Container)
	default:
		return errInfo, warnings
	}
	original := errInfo.Message
	errInfo.Message = fmt.Sprintf("%s; the post-create step then failed: %s. Nothing was rolled back; re-running apply is safe (the object is idempotent)", state, original)
	annotation := fmt.Sprintf("%s; post-create step failed: %s", state, original)
	return errInfo, append(warnings, annotation)
}
