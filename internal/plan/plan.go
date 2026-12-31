package plan

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/common"
	"github.com/aiyor/lxm/internal/proxydevice"
	"github.com/aiyor/lxm/internal/recipe"
)

// InstanceSnapshot represents a read-only snapshot of a live instance.
type InstanceSnapshot struct {
	Name            string                       `json:"name"`
	Type            string                       `json:"type"` // "container" | "virtual-machine"
	Status          string                       `json:"status"`
	StatusCode      int                          `json:"status_code"`
	Architecture    string                       `json:"architecture"`
	Config          map[string]string            `json:"config,omitempty"`
	ExpandedConfig  map[string]string            `json:"expanded_config,omitempty"`
	Devices         map[string]map[string]string `json:"devices,omitempty"`
	ExpandedDevices map[string]map[string]string `json:"expanded_devices,omitempty"`
	Profiles        []string                     `json:"profiles,omitempty"`
	Ephemeral       bool                         `json:"ephemeral"`
	ETag            string                       `json:"etag"`
	HasSnapshots    bool                         `json:"has_snapshots"`
	// Location is the cluster member hosting the instance ("" on a
	// standalone provider). Used by the member-homed segment placement check
	// (issue #45).
	Location string `json:"location,omitempty"`
}

// VolumeOp is a storage-volume mutation that must complete before the owning
// instance step runs (Phase 0, STORAGE-SPEC §10). Ops are idempotent.
type VolumeOp struct {
	Op          string `json:"op"` // "create" | "grow"
	Pool        string `json:"pool"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"` // "filesystem" | "block"
	Size        string `json:"size,omitempty"`
}

// ImageOp is a remote-image mutation that must complete before the owning
// instance step runs (Phase -1, IMAGE-SPEC §5.4). Ops are idempotent: a fetch
// either lands the canonical local alias or is a no-op when it already exists.
type ImageOp struct {
	Op         string `json:"op"`          // "fetch"
	Remote     string `json:"remote"`      // remote name (diagnostics)
	RemoteURL  string `json:"remote_url"`  // resolved simplestreams URL
	Alias      string `json:"alias"`       // alias on the remote
	LocalAlias string `json:"local_alias"` // canonical TYPE-QUALIFIED local alias (§4.2)
	Type       string `json:"type"`        // "container" | "virtual-machine"
}

// Plan represents a complete, serializable reconciliation plan.
type Plan struct {
	Schema   string `json:"schema"` // "lxm/plan/v1"
	Manifest string `json:"manifest,omitempty"`
	// SHA256 is the deterministic plan digest (issue #71), set by the command
	// layer after the whole plan (all planes) has been assembled. It is the
	// value `lxm apply --expect-plan-sha256` compares against.
	SHA256 string `json:"sha256,omitempty"`
	// Offline marks a preview computed without reading live provider state
	// (issue #71): every existing instance was treated as absent.
	Offline bool `json:"offline,omitempty"`
	// Force records that the plan was computed with --force (issue #71 review):
	// force changes apply's recipe behaviour, so it must participate in the
	// digest binding. `plan --force` and `apply --force` must agree.
	Force bool `json:"force,omitempty"`
	// Targeting records the provider plane this plan was computed against
	// (issue #71). It participates in the digest so a digest reviewed against
	// one remote/project cannot authorize an apply against another.
	Targeting    *Targeting    `json:"targeting,omitempty"`
	NetworkSteps []NetworkStep `json:"network_steps,omitempty"`
	OVSSteps     []OVSStep     `json:"ovs_steps,omitempty"`
	RouteSteps   []RouteStep   `json:"route_steps,omitempty"`
	Checks       []CheckResult `json:"checks,omitempty"`
	Steps        []Step        `json:"steps"`
	Warnings     []string      `json:"warnings,omitempty"`
	Summary      PlanSummary   `json:"summary"`
}

// Step represents a reconciliation step for a single container.
type Step struct {
	Container       string                           `json:"container"`
	Action          string                           `json:"action"` // create | update | recreate | delete | start | stop | noop
	Changed         bool                             `json:"changed"`
	Diff            []FieldDiff                      `json:"diff,omitempty"`
	Wait            bool                             `json:"wait,omitzero"`
	WaitPolicy      *config.WaitConfig               `json:"wait_policy,omitempty"`
	ConfigBaseDir   string                           `json:"config_base_dir,omitempty"`
	Recipes         []RecipeStep                     `json:"recipes,omitempty"`
	Snapshot        string                           `json:"snapshot,omitempty"`
	ETag            string                           `json:"etag,omitempty"`
	RebuildFallback bool                             `json:"rebuild_fallback,omitzero"`
	PurgeSnapshots  bool                             `json:"purge_snapshots,omitzero"`
	PowerTransition string                           `json:"power_transition,omitempty"` // "start" | "stop" | "restart"
	VolumeOps       []VolumeOp                       `json:"volume_ops,omitempty"`
	ImageOps        []ImageOp                        `json:"image_ops,omitempty"`
	ManagedDisks    []config.DiskConfig              `json:"managed_disks,omitempty"`
	InstancesPost   *provider.InstanceCreateRequest  `json:"instances_post,omitempty"`
	InstancePut     *provider.InstanceUpdateRequest  `json:"instance_put,omitempty"`
	RebuildPost     *provider.InstanceRebuildRequest `json:"rebuild_post,omitempty"`
}

// MissingVolumeError reports an external (source-referenced) custom storage
// volume that does not exist at plan time. Surfaced as exit 4 (PROVIDER_ERROR).
type MissingVolumeError struct {
	Instance string
	Disk     string
	Pool     string
	Volume   string
}

func (e *MissingVolumeError) Error() string {
	return fmt.Sprintf(`external volume "%s/%s" referenced by disk "%s" of instance "%s" does not exist`, e.Pool, e.Volume, e.Disk, e.Instance)
}

// FieldDiff records an exact field-level delta between desired and live state.
type FieldDiff struct {
	Field            string `json:"field"`
	Old              any    `json:"old,omitempty"`
	New              any    `json:"new,omitempty"`
	RequiresRecreate bool   `json:"requires_recreate"`
}

// PlanSummary tallies planned actions across all containers.
type PlanSummary struct {
	Create   int `json:"create"`
	Update   int `json:"update"`
	Recreate int `json:"recreate"`
	Delete   int `json:"delete"`
	Start    int `json:"start"`
	Stop     int `json:"stop"`
	Noop     int `json:"noop"`
}

// Recipe step actions (issue #48, R1). A recipe's execution is part of the
// declarative plan even though it is not an instance-config mutation: it is
// attached to the owning instance Step and never changes Step.Action.
const (
	RecipeActionRun     = "run_recipe"
	RecipeActionNoop    = "noop_recipe"
	RecipeActionReorder = "reorder_recipes"
	RecipeActionForget  = "forget_recipe"
)

// Recipe step reasons. RecipeReasonNew means "no stored digest": the recipe is
// either genuinely new or its stored digest was cleared because a previous
// selected run did not complete (failed/interrupted/deferred recreate or run).
// Both cases intentionally retry with the same reason; the plan cannot tell
// them apart and must not claim "changed" without a baseline digest.
const (
	RecipeReasonNew         = "new"
	RecipeReasonChanged     = "changed"
	RecipeReasonOrder       = "order"
	RecipeReasonRunAs       = "run_as"
	RecipeReasonRerunAlways = "rerun_always"
	RecipeReasonForce       = "force"
	RecipeReasonCreate      = "create"
	RecipeReasonRecreate    = "recreate"
	RecipeReasonRemoved     = "removed"
)

// RecipeStep describes one recipe declared for an instance (or one stale hash
// key to forget). It is both the plan's prediction and the state needed by
// apply to execute the recipe; apply remains hash-authoritative and recomputes
// the digest before running anything.
type RecipeStep struct {
	Name       string `json:"name,omitempty"`
	Path       string `json:"path"`
	RunAs      string `json:"run_as"`
	Key        string `json:"key"`
	Action     string `json:"action,omitempty"`      // run_recipe | noop_recipe | reorder_recipes | forget_recipe
	Reason     string `json:"reason,omitempty"`      // new | changed | order | run_as | rerun_always | force | create | recreate | removed
	Hash       string `json:"hash,omitempty"`        // desired resolved digest (v2:<hex>)
	StoredHash string `json:"stored_hash,omitempty"` // live digest ("" = absent)
	Changed    bool   `json:"changed,omitempty"`
	// RerunAlways mirrors the group's `rerun: always` policy so apply can run
	// the recipe even when the plan action is not consulted.
	RerunAlways bool `json:"rerun_always,omitempty"`
}

// DisplayName returns the human-facing recipe identity: metadata name, then
// script base name, then the stored hash-key identity for stale entries.
func (r RecipeStep) DisplayName() string {
	if r.Name != "" {
		return r.Name
	}
	if r.Path != "" {
		base := filepath.Base(r.Path)
		return strings.TrimSuffix(base, filepath.Ext(base))
	}
	if id, ok := recipe.HashKeyID(r.Key); ok {
		return id
	}
	return r.Key
}

// Runs reports whether the plan predicts that this recipe executes (a reorder
// re-runs every declared recipe in the new order).
func (r RecipeStep) Runs() bool {
	return r.Action == RecipeActionRun || r.Action == RecipeActionReorder
}

// RecipeOrderKeys splits the persisted `user.lxm.recipe.order` value into its
// recipe hash-key sequence. The empty value yields nil: a missing order key
// means "unknown baseline" for instances provisioned before order tracking.
func RecipeOrderKeys(order string) []string {
	if order == "" {
		return nil
	}
	parts := strings.Split(order, ",")
	keys := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			keys = append(keys, p)
		}
	}
	return keys
}

// RecipeOrderValue joins declared recipe hash keys into the persisted order
// value. The order key always holds the full declared key list (even when only
// a relative reorder is being reconciled).
func RecipeOrderValue(keys []string) string {
	return strings.Join(keys, ",")
}

// RecipeOrderChanged reports whether the relative order of the recipe hash keys
// present in both the stored and the declared order differs. It is the single
// source of truth for the plan and apply reorder decision (issue #48 review
// P1-1), so the two can never drift.
//
// Membership changes alone are not reorder drift: adding a recipe must only run
// the new recipe (reason new) and removing one must only produce forget_recipe;
// survivors stay noop unless their own digest changed. Only a relative-order
// change of the common keys re-runs every declared recipe in the new order.
// An empty storedOrder is the legacy "unknown baseline" and never reports
// drift, so upgrading does not mass re-run recipes.
func RecipeOrderChanged(storedOrder, declaredOrder string) bool {
	if storedOrder == "" {
		return false
	}
	stored := RecipeOrderKeys(storedOrder)
	declared := RecipeOrderKeys(declaredOrder)
	if len(stored) == 0 || len(declared) == 0 {
		return false
	}
	declaredSet := make(map[string]bool, len(declared))
	for _, k := range declared {
		declaredSet[k] = true
	}
	storedSet := make(map[string]bool, len(stored))
	for _, k := range stored {
		storedSet[k] = true
	}
	commonStored := make([]string, 0, len(stored))
	for _, k := range stored {
		if declaredSet[k] {
			commonStored = append(commonStored, k)
		}
	}
	commonDeclared := make([]string, 0, len(declared))
	for _, k := range declared {
		if storedSet[k] {
			commonDeclared = append(commonDeclared, k)
		}
	}
	return !slices.Equal(commonStored, commonDeclared)
}

// Reconciler computes an immutable reconciliation Plan from desired manifest and live state.
type Reconciler interface {
	// Compute reconciles one manifest. imageAliases is the live local-alias
	// inventory (a set of alias NAMES from ImageService.GetImageAliases) and
	// imageRemotes the effective remote registry (builtins ∪ declared union,
	// config.EffectiveImageRemotes); both are passed in so Compute stays a
	// pure, offline function. Either may be nil/empty for tests and for
	// non-image flows.
	Compute(manifest *config.Config, live map[string]*InstanceSnapshot, volumes map[string]map[string]*provider.StorageVolume, imageAliases map[string]bool, imageRemotes map[string]string, hasRebuildExt bool) (*Plan, error)
}

type defaultReconciler struct {
	provider string
}

// NewReconciler returns a new default Reconciler.
func NewReconciler() Reconciler {
	return &defaultReconciler{}
}

// NewReconcilerWithProvider returns a new default Reconciler configured with a provider.
func NewReconcilerWithProvider(provider string) Reconciler {
	return &defaultReconciler{provider: provider}
}

func (r *defaultReconciler) Compute(manifest *config.Config, live map[string]*InstanceSnapshot, volumes map[string]map[string]*provider.StorageVolume, imageAliases map[string]bool, imageRemotes map[string]string, hasRebuildExt bool) (*Plan, error) {
	if manifest == nil {
		return nil, fmt.Errorf("manifest cannot be nil")
	}

	plan := &Plan{
		Schema: "lxm/plan/v1",
		Steps:  []Step{},
	}

	targetName := manifest.Name
	liveInst := live[targetName]

	step := Step{
		Container:     targetName,
		WaitPolicy:    &manifest.WaitPolicy,
		ConfigBaseDir: manifest.ConfigBaseDir,
	}
	if manifest.Status != "absent" {
		for _, d := range manifest.Disks {
			if d.Status != "absent" && isManagedDisk(d) {
				step.ManagedDisks = append(step.ManagedDisks, d)
			}
		}
	}

	// 1. Reconcile absent status
	if manifest.Status == "absent" {
		if liveInst == nil {
			step.Action = "noop"
			step.Changed = false
		} else {
			step.Action = "delete"
			step.Changed = true
			step.ETag = liveInst.ETag
			step.Diff = append(step.Diff, FieldDiff{
				Field: "status",
				Old:   "present",
				New:   "absent",
			})
		}
		plan.Steps = append(plan.Steps, step)
		plan.Summary = computeSummary(plan.Steps)
		return plan, nil
	}

	// 2. Reconcile present status (create)
	if liveInst == nil {
		step.Action = "create"
		step.Changed = true
		step.Wait = manifest.WaitPolicy.Required
		step.Diff = []FieldDiff{
			{Field: "status", Old: "absent", New: "present"},
			{Field: "image", Old: nil, New: manifest.Image},
		}

		desiredState := "running"
		if manifest.State != "" {
			desiredState = manifest.State
		}
		if desiredState == "running" {
			step.PowerTransition = "start"
		} else {
			step.PowerTransition = "stop"
		}

		postPayload, err := buildInstancesPost(manifest, r.provider)
		if err != nil {
			return nil, fmt.Errorf("building create payload: %w", err)
		}
		step.InstancesPost = postPayload

		// Remote-image fetch decision (§5.3): an uncached remote:alias
		// reference plans a Phase -1 fetch before this create runs. Unknown
		// remotes and fetch-disabled misses are plan-time config errors.
		imageOps, err := r.buildImageOps(manifest, imageAliases, imageRemotes)
		if err != nil {
			return nil, err
		}
		step.ImageOps = imageOps

		// Storage volume pre-provisioning (managed disks) and external-volume
		// existence probe (STORAGE-SPEC §5.3/§7.6). Volumes arrive as a
		// dedicated parameter so the probe works even when no live instances
		// exist to carry them.
		step.VolumeOps = buildCreateVolumeOps(manifest)
		if err := checkExternalVolumes(manifest, volumes); err != nil {
			return nil, err
		}

		// Attach recipe steps for the new instance
		recipes, err := buildRecipeSteps(manifest, nil, recipeModeCreate)
		if err != nil {
			return nil, err
		}
		step.Recipes = recipes

		appendManifestWarnings(plan, manifest, nil)

		plan.Steps = append(plan.Steps, step)
		plan.Summary = computeSummary(plan.Steps)
		return plan, nil
	}

	// 3. Instance exists — compare live state against desired state
	step.ETag = liveInst.ETag
	diffs, requiresRecreate, volumeOps, err := computeDiffs(manifest, liveInst, volumes, r.provider)
	if err != nil {
		return nil, err
	}
	step.VolumeOps = volumeOps

	// Check image change (RequiresRecreate)
	if requiresRecreate {
		step.Action = "recreate"
		step.Changed = true
		step.Diff = diffs
		step.Wait = manifest.WaitPolicy.Required
		step.PurgeSnapshots = liveInst.HasSnapshots
		if isTypeChange(diffs) || !hasRebuildExt {
			step.RebuildFallback = true
		}

		desiredState := "running"
		if manifest.State != "" {
			desiredState = manifest.State
		}
		if desiredState == "running" {
			step.PowerTransition = "start"
		} else {
			step.PowerTransition = "stop"
		}

		step.RebuildPost = &provider.InstanceRebuildRequest{
			Source: resolvedInstanceSource(manifest.Image, manifest.Type),
		}
		postPayload, err := buildInstancesPost(manifest, r.provider)
		if err != nil {
			return nil, fmt.Errorf("building recreate payload: %w", err)
		}
		step.InstancesPost = postPayload

		// Remote-image fetch decision (§5.3): a recreate rebuilds from the
		// canonical local alias, so an uncached remote:alias reference for
		// THIS instance type plans a Phase -1 fetch first.
		imageOps, err := r.buildImageOps(manifest, imageAliases, imageRemotes)
		if err != nil {
			return nil, err
		}
		step.ImageOps = imageOps

		// Managed volumes persist across an instance recreate (never deleted);
		// idempotent create keeps them provisioned. External volumes are probed
		// so a recreate does not fail late at apply.
		step.VolumeOps = buildCreateVolumeOps(manifest)
		if err := checkExternalVolumes(manifest, volumes); err != nil {
			return nil, err
		}

		// Recipes must be re-run on recreate
		recipes, err := buildRecipeSteps(manifest, liveInst, recipeModeRecreate)
		if err != nil {
			return nil, err
		}
		step.Recipes = recipes

		appendManifestWarnings(plan, manifest, liveInst)

		plan.Steps = append(plan.Steps, step)
		plan.Summary = computeSummary(plan.Steps)
		return plan, nil
	}

	// 4. Power State Reconciliation (F2 & P1-4)
	desiredState := "running"
	if manifest.State != "" {
		desiredState = manifest.State
	}

	liveState := "stopped"
	if liveInst.Status == "Running" || liveInst.StatusCode == 103 {
		liveState = "running"
	}

	powerStateChanged := liveState != desiredState

	// 5. InPlace Configuration Update
	switch {
	case len(diffs) > 0:
		step.Action = "update"
		step.Changed = true
		step.Diff = diffs
		step.Wait = manifest.WaitPolicy.Required
		putPayload, err := buildInstancePut(manifest, liveInst, r.provider)
		if err != nil {
			return nil, fmt.Errorf("building update payload: %w", err)
		}
		step.InstancePut = putPayload

		switch {
		case powerStateChanged:
			if desiredState == "running" {
				step.PowerTransition = "start"
			} else {
				step.PowerTransition = "stop"
			}
			step.Diff = append(step.Diff, FieldDiff{
				Field: "state", Old: liveState, New: desiredState,
			})
		case liveState == "running" && (hasVMConfigDiff(diffs) || hasDiskRestartDiff(diffs)):
			step.PowerTransition = "restart"
		case liveState == "running" && isContainerManifest(manifest) && hasContainerConfigRestartDiff(diffs):
			// Restart-required container config: the daemon accepts the update
			// but only applies these keys at the next start (issue #69). Make
			// the restart part of the plan so a following `0 noop` plan really
			// means the declared runtime configuration is in effect.
			step.PowerTransition = "restart"
			plan.Warnings = append(plan.Warnings, restartRequiredConfigWarning(manifest.Name, RestartRequiredContainerConfigKeys(diffs)))
		case liveState == "running" && isContainerManifest(manifest):
			if riskKeys := unclassifiedRestartRiskConfigKeys(diffs); len(riskKeys) > 0 {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf(
					"instance %q: config %s is not classified as hot-applied or restart-required by lxm; "+
						"if the provider applies it only at container start, restart the instance for it to take effect",
					manifest.Name, strings.Join(riskKeys, ", ")))
			}
		}
	case powerStateChanged:
		step.Changed = true
		if desiredState == "running" {
			step.Action = "start"
		} else {
			step.Action = "stop"
		}
		step.Diff = []FieldDiff{
			{Field: "state", Old: liveState, New: desiredState},
		}
	default:
		step.Action = "noop"
		step.Changed = false
	}

	// A provider-recorded idmap change means the running container still has
	// the old namespace even when the config already matches the manifest
	// (issue #69): warn instead of claiming a silent `0 noop` convergence.
	if liveState == "running" && isContainerManifest(manifest) && step.PowerTransition != "restart" && IdmapRestartPending(liveInst) {
		plan.Warnings = append(plan.Warnings, pendingIdmapWarning(manifest.Name))
	}

	// Recipe updates for an existing instance
	recipes, err := buildRecipeSteps(manifest, liveInst, recipeModeExisting)
	if err != nil {
		return nil, err
	}
	step.Recipes = recipes

	appendManifestWarnings(plan, manifest, liveInst)

	// Warn if a managed disk marked status: absent references a live volume that lacks the managed marker
	for _, d := range manifest.Disks {
		if d.Status != "absent" {
			continue
		}
		vol := lookupVolume(volumes, d.Pool, d.Source)
		if vol == nil {
			continue
		}
		if vol.Config == nil || vol.Config["user.lxm.managed"] != "true" {
			// An external (unmarked) volume is never lxm's to delete; only warn
			// when the manifest still describes it as a managed disk, which
			// signals the operator expected lxm to own it.
			if isManagedDisk(d) {
				plan.Warnings = append(plan.Warnings, fmt.Sprintf("disk %q of instance %q: storage volume %s/%s lacks user.lxm.managed marker; detaching from instance without deleting storage volume", d.Name, manifest.Name, d.Pool, d.Source))
			}
			continue
		}
		// Managed volume: it is detached but deliberately kept (STORAGE-SPEC
		// §7.5). Surface the orphan so the operator can reclaim it explicitly.
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("disk %q of instance %q: managed storage volume %s/%s is detached but not deleted (lxm never deletes storage volumes); run 'lxm disk gc' to reclaim it", d.Name, manifest.Name, d.Pool, d.Source))
	}

	plan.Steps = append(plan.Steps, step)
	plan.Summary = computeSummary(plan.Steps)
	return plan, nil
}

func defaultBridgeForProvider(manifest *config.Config, prov string) string {
	if manifest != nil && manifest.Provider == "incus" {
		return "incusbr0"
	}
	if manifest != nil && manifest.Provider == "lxd" {
		return "lxdbr0"
	}
	if prov == "incus" {
		return "incusbr0"
	}
	return "lxdbr0"
}

func normalizeNetworks(nets []config.NetworkConfig, manifest *config.Config, prov string) []config.NetworkConfig {
	if len(nets) == 0 {
		return nil
	}
	res := make([]config.NetworkConfig, len(nets))
	for i, n := range nets {
		res[i] = n
		if res[i].Name == "" {
			res[i].Name = "eth0"
		}
		if res[i].Parent == "" {
			res[i].Parent = defaultBridgeForProvider(manifest, prov)
		}
	}
	slices.SortFunc(res, func(a, b config.NetworkConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return res
}

func buildInstancesPost(manifest *config.Config, prov ...string) (*provider.InstanceCreateRequest, error) {
	p := ""
	if len(prov) > 0 {
		p = prov[0]
	}
	instType := provider.InstanceTypeContainer
	if manifest.Type == "virtual-machine" {
		instType = provider.InstanceTypeVM
	}

	post := &provider.InstanceCreateRequest{
		Name:    manifest.Name,
		Type:    instType,
		Source:  resolvedInstanceSource(manifest.Image, manifest.Type),
		Config:  make(map[string]string),
		Devices: make(map[string]map[string]string),
	}

	// 1. Hardware Limits
	if manifest.Limits != nil {
		if manifest.Limits.CPU != "" {
			post.Config["limits.cpu"] = string(manifest.Limits.CPU)
		}
		if manifest.Limits.Memory != "" {
			post.Config["limits.memory"] = manifest.Limits.Memory
		}
		if manifest.Limits.Disk != "" {
			post.Devices["root"] = map[string]string{
				"type": "disk",
				"path": "/",
				"pool": "default",
				"size": manifest.Limits.Disk,
			}
		}
	}

	// 2. VM Configs
	if manifest.Type == "virtual-machine" && manifest.VM != nil {
		if manifest.VM.BootMode != "" {
			post.Config["boot.mode"] = manifest.VM.BootMode
		}
		if manifest.VM.Hugepages {
			post.Config["limits.memory.hugepages"] = "true"
		}
		if manifest.VM.RawQEMU != "" {
			post.Config["raw.qemu"] = manifest.VM.RawQEMU
		}
	}

	// 2b. Explicit provider config passthrough (issue #59 enabler): applied
	// before lxm-managed keys, which take strict precedence.
	applyProviderConfigToCreate(post, manifest)

	// 3. User, Groups & Cloud-Init
	post.Config["user.lxm.user"] = manifest.User
	post.Config["user.lxm.managed"] = "true"
	// The exact manifest reference is recorded so live-instance image matching
	// works for every remote (custom remotes included) without deriving the OS
	// from the reference string (§4.5).
	post.Config["user.lxm.image"] = manifest.Image
	if len(manifest.Groups) > 0 {
		grps := slices.Clone(manifest.Groups)
		slices.Sort(grps)
		post.Config["user.lxm.groups"] = strings.Join(grps, ",")
	}
	cloudInit, err := manifest.ResolveCloudInit(manifest.ConfigBaseDir)
	if err != nil {
		return nil, fmt.Errorf("resolving cloud-init: %w", err)
	}
	if cloudInit != "" {
		post.Config["user.user-data"] = cloudInit
	}
	if manifest.NetworkConfig != "" {
		post.Config["user.network-config"] = manifest.NetworkConfig
	}

	// 4. Mounts with Shift
	for i, m := range manifest.Mounts {
		devName := fmt.Sprintf("mount%d", i)
		props := map[string]string{
			"type":   "disk",
			"source": m.Source,
			"path":   m.Path,
		}
		if m.Shift == nil || *m.Shift {
			props["shift"] = "true"
		} else {
			props["shift"] = "false"
		}
		if m.Readonly {
			props["readonly"] = "true"
		}
		if m.Recursive {
			props["recursive"] = "true"
		}
		post.Devices[devName] = props
	}

	// 5. Networks
	for _, n := range manifest.Networks {
		devName := n.Name
		if devName == "" {
			devName = "eth0"
		}
		parent := n.Parent
		if parent == "" {
			parent = defaultBridgeForProvider(manifest, p)
		}
		props := map[string]string{
			"type":    "nic",
			"name":    devName,
			"network": parent,
		}
		if n.IPv4 != "" {
			props["ipv4.address"] = n.IPv4
		}
		post.Devices[devName] = props
	}

	// 5b. Provider device passthrough (issue #59). Keys live in the reserved
	// device- namespace so the update payload can rebuild them safely.
	for _, d := range manifest.Devices {
		post.Devices[config.DeviceKey(d.Name)] = buildDeviceProps(d)
	}

	// 6. Disks (data disks carry source, never size — STORAGE-SPEC §3)
	for _, d := range manifest.Disks {
		if d.Status == "absent" {
			continue
		}
		if d.Attach != nil && !*d.Attach {
			continue
		}
		post.Devices["disk-"+d.Name] = buildDiskDevice(d)
	}

	// 7. Published ports (issue #11): native proxy devices.
	portDevices, err := buildPortDevices(manifest)
	if err != nil {
		return nil, fmt.Errorf("building port devices: %w", err)
	}
	for name, props := range portDevices {
		post.Devices[name] = props
	}

	// 8. Unix-domain socket proxies (issue #17): native proxy devices in the
	// sockets namespace.
	socketDevices, err := buildSocketDevices(manifest)
	if err != nil {
		return nil, fmt.Errorf("building socket devices: %w", err)
	}
	for name, props := range socketDevices {
		post.Devices[name] = props
	}

	return post, nil
}

// resolvedInstanceSource maps a manifest image reference to the local
// image identity used in create/rebuild payloads (IMAGE-SPEC §5.1). A hex
// fingerprint goes to Source.Fingerprint (resolves verbatim); a bare
// alias and a remote:alias go to Source.Alias, the latter as the canonical
// TYPE-QUALIFIED local alias (config.ImageLocalRef).
func resolvedInstanceSource(image, instanceType string) provider.InstanceSource {
	src := provider.InstanceSource{Type: "image"}
	// Provider-local references (issue #21) name a fingerprint or alias that
	// already exists in the provider's store. The "local:" prefix is not part
	// of the identity, so it is stripped before building the source.
	if inner, ok := config.SplitProviderLocalImage(image); ok {
		if isHexFingerprint(inner) {
			src.Fingerprint = inner
		} else {
			src.Alias = inner
		}
		return src
	}
	if isHexFingerprint(image) {
		src.Fingerprint = image
	} else {
		src.Alias = config.ImageLocalRef(image, instanceType)
	}
	return src
}

// buildImageOps returns the remote-image fetch ops required before an instance
// step runs (create/recreate only). Local references never fetch; a cached
// canonical local alias never fetches; an uncached remote:alias plans one
// Phase -1 fetch carrying the already-resolved URL (§5.3). Unknown remotes and
// fetch-disabled misses are config errors (exit 3).
func (r *defaultReconciler) buildImageOps(manifest *config.Config, imageAliases map[string]bool, imageRemotes map[string]string) ([]ImageOp, error) {
	if manifest == nil || manifest.Status == "absent" {
		return nil, nil
	}
	// Provider-local references are never resolved through image_remotes and
	// never fetched: the operator guarantees the image is already present
	// (IMAGE-SPEC §2.1, issue #21).
	if config.IsProviderLocalImage(manifest.Image) {
		return nil, nil
	}
	remote, alias, isRemote := config.SplitImageRef(manifest.Image)
	if !isRemote {
		return nil, nil // fingerprint / bare alias: local only, never fetched
	}
	url, ok := imageRemotes[remote]
	if !ok {
		//nolint:staticcheck // ST1005: the trailing colon is part of the locked spec message (§4.1).
		return nil, fmt.Errorf(`unknown image remote %q (referenced by image %q of instance %q); declare it under image_remotes:`, remote, manifest.Image, manifest.Name)
	}
	localAlias := config.ImageLocalRef(manifest.Image, manifest.Type)
	if imageAliases[localAlias] {
		return nil, nil // cached: no fetch
	}
	if !imageFetchEnabled() {
		return nil, fmt.Errorf(`image fetch is disabled (LXM_IMAGE_FETCH=0) but image %q of instance %q is not cached locally`, manifest.Image, manifest.Name)
	}
	return []ImageOp{{
		Op:         "fetch",
		Remote:     remote,
		RemoteURL:  url,
		Alias:      alias,
		LocalAlias: localAlias,
		Type:       manifest.Type,
	}}, nil
}

// imageFetchEnabled reports whether remote image fetch is enabled. The
// LXM_IMAGE_FETCH environment variable (default "1") disables it when set to
// "0" or "false" (§7.5).
func imageFetchEnabled() bool {
	v := os.Getenv("LXM_IMAGE_FETCH")
	if v == "" {
		return true
	}
	return v != "0" && !strings.EqualFold(v, "false")
}

func buildInstancePut(manifest *config.Config, live *InstanceSnapshot, prov ...string) (*provider.InstanceUpdateRequest, error) {
	p := ""
	if len(prov) > 0 {
		p = prov[0]
	}
	instType := provider.InstanceType(manifest.Type)
	if instType == "" {
		instType = provider.InstanceTypeContainer
	}
	put := &provider.InstanceUpdateRequest{
		Type:     instType,
		Devices:  make(map[string]map[string]string),
		Profiles: live.Profiles,
	}

	// 1. Copy live configuration base
	put.Config = maps.Clone(live.Config)
	if put.Config == nil {
		put.Config = make(map[string]string)
	}
	// 2b. Explicit provider config passthrough (issue #59 enabler): reconcile
	// owned keys before lxm-managed keys take precedence.
	applyProviderConfigToPut(put, live, manifest)

	put.Config["user.lxm.managed"] = "true"
	// The manifest reference is re-recorded on every update so the imageMatches
	// fast path (§4.5) stays authoritative and legacy instances created before
	// user.lxm.image existed are backfilled on their next update.
	put.Config["user.lxm.image"] = manifest.Image

	// 2. Recompute user, groups, cloud-init
	// user: is presence-aware: absent in the manifest means "keep the live
	// value" (issue #33), so it is only written when explicitly declared.
	if !manifest.UserAbsent && manifest.User != "" {
		put.Config["user.lxm.user"] = manifest.User
	}
	if len(manifest.Groups) > 0 {
		grps := slices.Clone(manifest.Groups)
		slices.Sort(grps)
		put.Config["user.lxm.groups"] = strings.Join(grps, ",")
	} else {
		delete(put.Config, "user.lxm.groups")
	}
	cloudInit, err := manifest.ResolveCloudInit(manifest.ConfigBaseDir)
	if err != nil {
		return nil, fmt.Errorf("resolving cloud-init: %w", err)
	}
	if cloudInit != "" {
		put.Config["user.user-data"] = cloudInit
	}
	if manifest.NetworkConfig != "" {
		put.Config["user.network-config"] = manifest.NetworkConfig
	} else {
		delete(put.Config, "user.network-config")
	}

	// 3. Apply / Clear Hardware Limits
	if manifest.Limits != nil {
		if manifest.Limits.CPU != "" {
			put.Config["limits.cpu"] = string(manifest.Limits.CPU)
		} else {
			delete(put.Config, "limits.cpu")
		}
		if manifest.Limits.Memory != "" {
			put.Config["limits.memory"] = manifest.Limits.Memory
		} else {
			delete(put.Config, "limits.memory")
		}
		if manifest.Limits.Disk != "" {
			rootDev := map[string]string{"type": "disk", "path": "/", "pool": "default"}
			if live.ExpandedDevices != nil && live.ExpandedDevices["root"] != nil {
				for k, v := range live.ExpandedDevices["root"] {
					rootDev[k] = v
				}
			}
			rootDev["size"] = manifest.Limits.Disk
			put.Devices["root"] = rootDev
		}
	} else {
		delete(put.Config, "limits.cpu")
		delete(put.Config, "limits.memory")
	}

	// 4. Apply / Clear VM Configs
	if manifest.Type == "virtual-machine" && manifest.VM != nil {
		if manifest.VM.BootMode != "" {
			put.Config["boot.mode"] = manifest.VM.BootMode
		}
		if manifest.VM.Hugepages {
			put.Config["limits.memory.hugepages"] = "true"
		} else {
			delete(put.Config, "limits.memory.hugepages")
		}
		if manifest.VM.RawQEMU != "" {
			put.Config["raw.qemu"] = manifest.VM.RawQEMU
		} else {
			delete(put.Config, "raw.qemu")
		}
	}

	// 5. Copy live non-managed devices (preserving root and custom non-lxm
	// devices). NIC devices are rebuilt from the manifest (step 7). Disk
	// devices are partitioned by key prefix (STORAGE-SPEC §5.1): mount*
	// (rebuilt as mounts), disk-* (rebuilt as data disks), and foreign
	// hand-added disk devices (preserved verbatim).
	for dev, props := range live.Devices {
		if dev == "root" {
			if manifest.Limits == nil || manifest.Limits.Disk == "" {
				put.Devices[dev] = maps.Clone(props)
			}
			continue
		}
		// lxm-managed device passthrough (issue #59) is rebuilt from the
		// manifest below; omission deletes a retired device.
		if strings.HasPrefix(dev, config.DeviceDevicePrefix) {
			continue
		}
		// Managed proxy devices (ports and sockets) are rebuilt from the
		// manifest below; omitting them here is what deletes retired devices.
		if proxydevice.IsManaged(props) {
			continue
		}
		if props["type"] != "disk" && props["type"] != "nic" {
			put.Devices[dev] = maps.Clone(props)
			continue
		}
		// Disk devices: preserve only foreign ones (no mount* / disk-* prefix).
		if props["type"] == "disk" && !strings.HasPrefix(dev, "mount") && !strings.HasPrefix(dev, "disk-") {
			put.Devices[dev] = maps.Clone(props)
		}
	}

	// 6. Rebuild Mounts with Shift
	for i, m := range manifest.Mounts {
		devName := fmt.Sprintf("mount%d", i)
		props := map[string]string{
			"type":   "disk",
			"source": m.Source,
			"path":   m.Path,
		}
		if m.Shift == nil || *m.Shift {
			props["shift"] = "true"
		} else {
			props["shift"] = "false"
		}
		if m.Readonly {
			props["readonly"] = "true"
		}
		if m.Recursive {
			props["recursive"] = "true"
		}
		put.Devices[devName] = props
	}

	// 7. Rebuild Networks
	for _, n := range manifest.Networks {
		devName := n.Name
		if devName == "" {
			devName = "eth0"
		}
		parent := n.Parent
		if parent == "" {
			parent = defaultBridgeForProvider(manifest, p)
		}
		props := map[string]string{
			"type":    "nic",
			"name":    devName,
			"network": parent,
		}
		if n.IPv4 != "" {
			props["ipv4.address"] = n.IPv4
		}
		put.Devices[devName] = props
	}

	// 7b. Rebuild provider device passthrough (issue #59)
	for _, d := range manifest.Devices {
		put.Devices[config.DeviceKey(d.Name)] = buildDeviceProps(d)
	}

	// 8. Rebuild Disks (data disks carry source, never size)
	for _, d := range manifest.Disks {
		if d.Status == "absent" {
			continue
		}
		if d.Attach != nil && !*d.Attach {
			continue
		}
		put.Devices["disk-"+d.Name] = buildDiskDevice(d)
	}

	// 9. Rebuild published port proxies (issue #11)
	portDevices, err := buildPortDevices(manifest)
	if err != nil {
		return nil, fmt.Errorf("building port devices: %w", err)
	}
	for name, props := range portDevices {
		put.Devices[name] = props
	}

	// 10. Rebuild Unix-domain socket proxies (issue #17)
	socketDevices, err := buildSocketDevices(manifest)
	if err != nil {
		return nil, fmt.Errorf("building socket devices: %w", err)
	}
	for name, props := range socketDevices {
		put.Devices[name] = props
	}

	return put, nil
}

// buildDiskDevice renders a DiskConfig as a LXD device map. It always carries
// `source` and never `size` (LXD forbids `size` on non-root device maps);
// filesystem mode adds `path`, block mode adds `io.bus` (STORAGE-SPEC §3).
func buildDiskDevice(d config.DiskConfig) map[string]string {
	props := map[string]string{
		"type":   "disk",
		"pool":   d.Pool,
		"source": d.Source,
	}
	if d.Path != "" {
		props["path"] = d.Path
	} else if d.Bus != "" && d.Bus != "virtio-scsi" {
		// Only non-default io.bus values are emitted. virtio-scsi is LXD's own
		// block-disk default, so omitting it keeps the device valid on servers
		// without the disk_io_bus extension — the default needs no gate
		// (STORAGE-SPEC §3).
		props["io.bus"] = d.Bus
	}
	if d.Readonly {
		props["readonly"] = "true"
	}
	return props
}

func isTypeChange(diffs []FieldDiff) bool {
	return slices.ContainsFunc(diffs, func(d FieldDiff) bool {
		return d.Field == "type"
	})
}

func hasVMConfigDiff(diffs []FieldDiff) bool {
	return slices.ContainsFunc(diffs, func(d FieldDiff) bool {
		return d.Field == "boot.mode" || d.Field == "limits.memory.hugepages" || d.Field == "raw.qemu"
	})
}

func isDiskShrink(oldSizeStr, newSizeStr string) bool {
	if oldSizeStr == "" || newSizeStr == "" {
		return false
	}
	oldBytes, err1 := common.ParseByteSizeString(oldSizeStr)
	newBytes, err2 := common.ParseByteSizeString(newSizeStr)
	if err1 != nil || err2 != nil {
		return true
	}
	return newBytes < oldBytes
}

func sortMounts(mounts []config.Mount) {
	slices.SortFunc(mounts, func(a, b config.Mount) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.Source, b.Source)
	})
}

func areMountsEqual(manifestMounts, liveMounts []config.Mount) bool {
	if len(manifestMounts) != len(liveMounts) {
		return false
	}
	m1 := make([]config.Mount, len(manifestMounts))
	copy(m1, manifestMounts)
	sortMounts(m1)

	m2 := make([]config.Mount, len(liveMounts))
	copy(m2, liveMounts)
	sortMounts(m2)

	for i := range m1 {
		s1 := (m1[i].Shift == nil || *m1[i].Shift)
		s2 := (m2[i].Shift == nil || *m2[i].Shift)
		if m1[i].Source != m2[i].Source || m1[i].Path != m2[i].Path || m1[i].Readonly != m2[i].Readonly || m1[i].Recursive != m2[i].Recursive || s1 != s2 {
			return false
		}
	}
	return true
}

func computeDiffs(manifest *config.Config, live *InstanceSnapshot, volumes map[string]map[string]*provider.StorageVolume, prov ...string) ([]FieldDiff, bool, []VolumeOp, error) {
	p := ""
	if len(prov) > 0 {
		p = prov[0]
	}
	var diffs []FieldDiff
	requiresRecreate := false
	var volumeOps []VolumeOp

	// 1. Instance Type Invariant
	if live.Type != "" && manifest.Type != "" && live.Type != manifest.Type {
		diffs = append(diffs, FieldDiff{
			Field:            "type",
			Old:              live.Type,
			New:              manifest.Type,
			RequiresRecreate: true,
		})
		requiresRecreate = true
	}

	liveImage := getLiveImage(live)
	if manifest.Image != "" && liveImage != "" && !imageMatches(manifest.Image, liveImage, live.Config) {
		diffs = append(diffs, FieldDiff{
			Field:            "image",
			Old:              liveImage,
			New:              manifest.Image,
			RequiresRecreate: true,
		})
		requiresRecreate = true
	}

	liveUser := live.Config["user.lxm.user"]
	// Adoption semantics (issue #33): an omitted user: means "leave the live
	// value alone", so a manifest without user: never produces a phantom user
	// diff against an adopted instance (whose user.lxm.user is unset).
	if !manifest.UserAbsent && manifest.User != "" && manifest.User != liveUser {
		diffs = append(diffs, FieldDiff{
			Field: "user",
			Old:   liveUser,
			New:   manifest.User,
		})
	}

	liveGroups := live.Config["user.lxm.groups"]
	desiredGroups := ""
	if len(manifest.Groups) > 0 {
		slices.Sort(manifest.Groups)
		desiredGroups = strings.Join(manifest.Groups, ",")
	}
	if desiredGroups != liveGroups {
		diffs = append(diffs, FieldDiff{
			Field: "groups",
			Old:   liveGroups,
			New:   desiredGroups,
		})
	}

	liveNetworkConfig := live.Config["user.network-config"]
	if manifest.NetworkConfig != "" && manifest.NetworkConfig != liveNetworkConfig {
		diffs = append(diffs, FieldDiff{
			Field: "network-config",
			Old:   liveNetworkConfig,
			New:   manifest.NetworkConfig,
		})
	}

	// 2. Hardware Limits Diffs (diffed against local Config to stay idempotent with profile limits)
	desiredCPU := ""
	desiredMem := ""
	if manifest.Limits != nil {
		desiredCPU = string(manifest.Limits.CPU)
		desiredMem = manifest.Limits.Memory
	}

	liveCPU := live.Config["limits.cpu"]
	if desiredCPU != liveCPU {
		diffs = append(diffs, FieldDiff{Field: "limits.cpu", Old: liveCPU, New: desiredCPU})
	}

	liveMem := live.Config["limits.memory"]
	if desiredMem != liveMem {
		diffs = append(diffs, FieldDiff{Field: "limits.memory", Old: liveMem, New: desiredMem})
	}

	// Disk limit is only diffed when explicitly managed in manifest
	if manifest.Limits != nil && manifest.Limits.Disk != "" {
		liveDisk := ""
		if live.ExpandedDevices != nil && live.ExpandedDevices["root"] != nil {
			liveDisk = live.ExpandedDevices["root"]["size"]
		}
		if manifest.Limits.Disk != liveDisk {
			if isDiskShrink(liveDisk, manifest.Limits.Disk) {
				diffs = append(diffs, FieldDiff{Field: "limits.disk", Old: liveDisk, New: manifest.Limits.Disk, RequiresRecreate: true})
				requiresRecreate = true
			} else {
				diffs = append(diffs, FieldDiff{Field: "limits.disk", Old: liveDisk, New: manifest.Limits.Disk})
			}
		}
	}

	// 3. VM Config Diffs (boot.mode, hugepages, raw_qemu)
	if manifest.Type == "virtual-machine" {
		desiredBoot := "uefi-secureboot"
		if manifest.VM != nil && manifest.VM.BootMode != "" {
			desiredBoot = manifest.VM.BootMode
		}
		liveBoot := live.Config["boot.mode"]
		if liveBoot == "" {
			liveBoot = "uefi-secureboot"
		}
		if desiredBoot != liveBoot {
			diffs = append(diffs, FieldDiff{Field: "boot.mode", Old: liveBoot, New: desiredBoot})
		}

		desiredHugepages := ""
		if manifest.VM != nil && manifest.VM.Hugepages {
			desiredHugepages = "true"
		}
		liveHugepages := live.Config["limits.memory.hugepages"]
		if desiredHugepages != liveHugepages {
			diffs = append(diffs, FieldDiff{Field: "limits.memory.hugepages", Old: liveHugepages, New: desiredHugepages})
		}

		desiredRawQEMU := ""
		if manifest.VM != nil {
			desiredRawQEMU = manifest.VM.RawQEMU
		}
		liveRawQEMU := live.Config["raw.qemu"]
		if desiredRawQEMU != liveRawQEMU {
			diffs = append(diffs, FieldDiff{Field: "raw.qemu", Old: liveRawQEMU, New: desiredRawQEMU})
		}
	}

	// 3b. Explicit provider config passthrough (issue #59 enabler)
	diffs = append(diffs, diffProviderConfig(manifest, live)...)

	// 4. Mounts & Shift Normalization (order-insensitive)
	liveMounts := getLiveMounts(live)
	if !areMountsEqual(manifest.Mounts, liveMounts) {
		diffs = append(diffs, FieldDiff{
			Field: "mounts",
			Old:   liveMounts,
			New:   manifest.Mounts,
		})
	}

	liveNetworks := getLiveNetworks(live)
	normManifestNets := normalizeNetworks(manifest.Networks, manifest, p)
	if !reflect.DeepEqual(normManifestNets, liveNetworks) {
		diffs = append(diffs, FieldDiff{
			Field: "networks",
			Old:   liveNetworks,
			New:   manifest.Networks,
		})
	}

	// 5. Disks (data disks, STORAGE-SPEC §5.2)
	diskDiffs, diskOps, err := diffDisks(manifest, live, volumes)
	if err != nil {
		return nil, false, nil, err
	}
	diffs = append(diffs, diskDiffs...)
	volumeOps = append(volumeOps, diskOps...)

	// 6. Published ports (issue #11)
	portDiffs, err := diffPorts(manifest, live)
	if err != nil {
		return nil, false, nil, err
	}
	diffs = append(diffs, portDiffs...)

	// 7. Unix-domain socket proxies (issue #17)
	socketDiffs, err := diffSockets(manifest, live)
	if err != nil {
		return nil, false, nil, err
	}
	diffs = append(diffs, socketDiffs...)

	// 8. Provider device passthrough (issue #59)
	diffs = append(diffs, diffDevices(manifest, live)...)

	return diffs, requiresRecreate, volumeOps, nil
}

// diffDisks compares resolved manifest disks against live data-disk devices
// order-insensitively and returns the field diffs plus any storage-volume
// operations required (create/grow). Errors are config-level (shrink, mode
// switch) or state-level (missing external volume).
func diffDisks(manifest *config.Config, live *InstanceSnapshot, volumes map[string]map[string]*provider.StorageVolume) ([]FieldDiff, []VolumeOp, error) {
	var diffs []FieldDiff
	var ops []VolumeOp

	// External volumes referenced by the manifest must exist regardless of
	// whether the disk is being added or updated (STORAGE-SPEC §7.6).
	if err := checkExternalVolumes(manifest, volumes); err != nil {
		return nil, nil, err
	}

	liveByName := make(map[string]config.DiskConfig)
	for _, ld := range getLiveDisks(live, volumes) {
		liveByName[ld.Name] = ld
	}

	for _, md := range manifest.Disks {
		ld, exists := liveByName[md.Name]

		if md.Status == "absent" {
			if exists {
				diffs = append(diffs, FieldDiff{Field: "disks[" + md.Name + "]", Old: ld, New: nil})
			}
			// STORAGE-SPEC §7.5 (locked): removing a disk detaches the device
			// only. lxm never deletes storage volumes in a reconcile path — the
			// volume may hold persistent data (the whole point of container
			// filesystem disks). Orphan cleanup is `lxm disk gc`.
			continue
		}

		if md.Attach != nil && !*md.Attach {
			if exists {
				diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].attach", md.Name), Old: true, New: false})
			} else if isManagedDisk(md) {
				if vol := lookupVolume(volumes, md.Pool, md.Source); vol == nil {
					ops = append(ops, managedDiskCreateOps(manifest, md)...)
				}
			}
			continue
		}

		if !exists {
			// Disk added: hotplug (update) or part of create. Managed disks
			// need their volume provisioned first (Phase 0).
			diffs = append(diffs, FieldDiff{Field: "disks[" + md.Name + "]", Old: nil, New: md})
			ops = append(ops, managedDiskCreateOps(manifest, md)...)
			continue
		}

		if md.Pool != ld.Pool {
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].pool", md.Name), Old: ld.Pool, New: md.Pool})
			// Managed: provision a fresh volume in the new pool (old volume
			// orphaned, never deleted). External: device re-points only.
			ops = append(ops, managedDiskCreateOps(manifest, md)...)
		}

		if md.Path != ld.Path {
			if md.Path == "" || ld.Path == "" {
				// filesystem ⇄ block switch: volume name + content type are
				// fixed per pool — re-provisioning needs manual disposal.
				return nil, nil, fmt.Errorf(`disk %q of instance %q mode switch (filesystem ⇄ block) cannot be reconciled automatically; remove the disk, re-provision the volume manually, and re-add it with the new mode`, md.Name, manifest.Name)
			}
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].path", md.Name), Old: ld.Path, New: md.Path})
		}

		if md.Source != ld.Source {
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].source", md.Name), Old: ld.Source, New: md.Source})
		}

		if md.Readonly != ld.Readonly {
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].readonly", md.Name), Old: ld.Readonly, New: md.Readonly})
		}

		if md.Bus != ld.Bus {
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].bus", md.Name), Old: ld.Bus, New: md.Bus})
		}

		// size is compared only for managed disks (external size is unmanaged).
		// Compare parsed bytes so a reworded-but-equal size (10GiB vs
		// 10737418240) does not produce a perpetual diff (LXD preserves the
		// size string verbatim).
		if isManagedDisk(md) && diskSizeDiffers(ld.Size, md.Size) {
			if isDiskShrink(ld.Size, md.Size) {
				return nil, nil, fmt.Errorf(`disk %q of instance %q cannot be shrunk (%s → %s); storage volumes cannot be shrunk in place — delete and recreate the volume to provision a smaller disk`, md.Name, manifest.Name, ld.Size, md.Size)
			}
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("disks[%s].size", md.Name), Old: ld.Size, New: md.Size})
			ops = append(ops, VolumeOp{Op: "grow", Pool: md.Pool, Name: md.Source, ContentType: diskContentType(md), Size: md.Size})
		}
	}

	// Disks removed from the manifest: detach only (never delete the volume).
	manifestByName := make(map[string]config.DiskConfig)
	for _, md := range manifest.Disks {
		manifestByName[md.Name] = md
	}
	for _, ld := range getLiveDisks(live, volumes) {
		if _, exists := manifestByName[ld.Name]; !exists {
			diffs = append(diffs, FieldDiff{Field: "disks[" + ld.Name + "]", Old: ld, New: nil})
		}
	}

	return diffs, ops, nil
}

// isManagedDisk reports whether a disk is managed by lxm (provisions its own
// volume) rather than being an external reference. Managed disks have an
// explicit size specification or the managed flag set during normalization.
func isManagedDisk(d config.DiskConfig) bool {
	return d.Size != "" || d.Managed
}

// buildCreateVolumeOps returns the idempotent create ops for all managed disks
// in a create/recreate plan (external disks need no provisioning).
func buildCreateVolumeOps(manifest *config.Config) []VolumeOp {
	var ops []VolumeOp
	for _, d := range manifest.Disks {
		if d.Status == "absent" {
			continue
		}
		ops = append(ops, managedDiskCreateOps(manifest, d)...)
	}
	return ops
}

// managedDiskCreateOps returns a create op for a managed disk (size set), or
// none for an external disk. A create op is idempotent: create if absent, grow
// if smaller.
func managedDiskCreateOps(manifest *config.Config, d config.DiskConfig) []VolumeOp {
	if !isManagedDisk(d) {
		return nil // external: volume is not provisioned by lxm
	}
	return []VolumeOp{{
		Op:          "create",
		Pool:        d.Pool,
		Name:        d.Source,
		ContentType: diskContentType(d),
		Size:        d.Size,
	}}
}

// diskContentType returns the LXD volume content type for a disk's mode.
func diskContentType(d config.DiskConfig) string {
	if d.Path != "" {
		return "filesystem"
	}
	return "block"
}

// checkExternalVolumes verifies every external (source-referenced) disk has a
// live custom volume. A missing volume is a plan-time error surfaced as exit 4
// (STORAGE-SPEC §7.6).
func checkExternalVolumes(manifest *config.Config, volumes map[string]map[string]*provider.StorageVolume) error {
	if manifest == nil {
		return nil
	}
	for _, d := range manifest.Disks {
		if d.Status == "absent" {
			continue
		}
		if isManagedDisk(d) {
			continue // managed: volume is provisioned by lxm
		}
		var found bool
		if volumes != nil {
			if poolVols, ok := volumes[d.Pool]; ok {
				if _, ok := poolVols[d.Source]; ok {
					found = true
				}
			}
		}
		if !found {
			return &MissingVolumeError{Instance: manifest.Name, Disk: d.Name, Pool: d.Pool, Volume: d.Source}
		}
	}
	return nil
}

// hasDiskRestartDiff reports whether a disk field change requires a running VM
// restart: path (filesystem remount), source (external volume re-point), bus
// (block re-plug), or pool (device re-point to a volume in another pool).
// Adding or re-attaching a disk is hotplugged live without restart.
func hasDiskRestartDiff(diffs []FieldDiff) bool {
	for _, d := range diffs {
		if !strings.HasPrefix(d.Field, "disks[") {
			continue
		}
		if strings.HasSuffix(d.Field, ".path") || strings.HasSuffix(d.Field, ".source") || strings.HasSuffix(d.Field, ".bus") || strings.HasSuffix(d.Field, ".pool") {
			return true
		}
	}
	return false
}

// diskSizeDiffers reports whether two byte-size strings denote different sizes,
// comparing parsed bytes so reworded-equal sizes (10GiB vs 10737418240) compare
// equal. Falls back to raw-string inequality when either value is empty or
// unparsable.
func diskSizeDiffers(a, b string) bool {
	if a == "" || b == "" {
		return a != b
	}
	aBytes, errA := common.ParseByteSizeString(a)
	bBytes, errB := common.ParseByteSizeString(b)
	if errA != nil || errB != nil {
		return a != b
	}
	return aBytes != bBytes
}

func getLiveImage(live *InstanceSnapshot) string {
	if live.Config == nil {
		return ""
	}
	if img, ok := live.Config["image.os"]; ok && img != "" {
		if rel, ok2 := live.Config["image.release"]; ok2 && rel != "" {
			return img + ":" + rel
		}
		return img
	}
	return live.Config["image.description"]
}

// imageMatches reports whether the desired manifest image reference matches the
// image identity of a live instance. It first consults the exact manifest
// reference lxm recorded on the instance at create/recreate (user.lxm.image,
// §4.5): that fast path is authoritative and works for every remote — custom
// remotes included, where the OS cannot be derived from the reference string.
// The fingerprint + os:release heuristics remain as a fallback for legacy
// instances created before user.lxm.image existed.
func imageMatches(desired, live string, liveConfig map[string]string) bool {
	if desired == live {
		return true
	}
	if recorded := strings.ToLower(strings.TrimSpace(liveConfig["user.lxm.image"])); recorded != "" &&
		recorded == strings.ToLower(strings.TrimSpace(desired)) {
		return true
	}
	if live == "" {
		return false
	}
	// Provider-local reference (issue #21): the inner reference is the local
	// identity. An explicit fingerprint matches volatile.base_image; a bare
	// local alias falls through to the text heuristic using the inner name.
	if inner, ok := config.SplitProviderLocalImage(desired); ok {
		innerLower := strings.ToLower(strings.TrimSpace(inner))
		if fp := strings.ToLower(liveConfig["volatile.base_image"]); fp != "" &&
			(strings.HasPrefix(fp, innerLower) || strings.HasPrefix(innerLower, fp)) {
			return true
		}
		if isHexFingerprint(innerLower) {
			return false
		}
		desired = inner
	}
	cleanDesired := strings.ToLower(strings.TrimSpace(desired))
	cleanLive := strings.ToLower(live)

	// Fingerprint references: a live instance created from that image records
	// the resolved fingerprint in volatile.base_image.
	if isHexFingerprint(cleanDesired) {
		fp := strings.ToLower(liveConfig["volatile.base_image"])
		return fp != "" && (strings.HasPrefix(fp, cleanDesired) || strings.HasPrefix(cleanDesired, fp))
	}

	// Alias text heuristic (legacy behavior).
	if strings.Contains(cleanLive, strings.ReplaceAll(cleanDesired, ":", " ")) {
		return true
	}

	// os:release drift — manifest version (ubuntu:22.04) vs live codename
	// (ubuntu:jammy). Compare the desired version component against the image
	// properties LXD recorded on the instance.
	osPart, verPart, hasColon := strings.Cut(cleanDesired, ":")
	if hasColon && verPart != "" {
		if liveOS := strings.ToLower(liveConfig["image.os"]); liveOS != "" && osPart != "" && osPart != liveOS {
			return false
		}
		for _, field := range []string{"image.version", "image.release", "image.description"} {
			if v := strings.ToLower(liveConfig[field]); v != "" && strings.Contains(v, verPart) {
				return true
			}
		}
	}
	return false
}

// isHexFingerprint reports whether s looks like a LXD image fingerprint or a
// fingerprint prefix (hex, 12-64 chars, per the #Fingerprint schema).
func isHexFingerprint(s string) bool {
	if len(s) < 12 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func getLiveMounts(live *InstanceSnapshot) config.Mounts {
	var mounts config.Mounts
	for devName, devProps := range live.Devices {
		// Partition by device-key prefix (STORAGE-SPEC §5.1): only mount*
		// devices (mount%d and legacy mount-<path>) are host mounts. Non-root
		// disk devices with other keys (disk-* data disks, foreign
		// hand-added disks) are not mounts and are ignored here.
		if devProps["type"] == "disk" && devName != "root" && strings.HasPrefix(devName, "mount") {
			rec := devProps["recursive"] == "true"
			ro := devProps["readonly"] == "true"
			shiftVal := (devProps["shift"] == "true" || devProps["shift"] == "")
			mounts = append(mounts, config.Mount{
				Source:    devProps["source"],
				Path:      devProps["path"],
				Recursive: rec,
				Readonly:  ro,
				Shift:     &shiftVal,
			})
		}
	}
	sortMounts(mounts)
	return mounts
}

// getLiveDisks reconstructs DiskConfig values from live devices whose key
// starts with "disk-" (data disks, STORAGE-SPEC §5.1). `size` is read from the
// storage-volume metadata, never from the device map (LXD forbids `size` on
// non-root device maps).
func getLiveDisks(live *InstanceSnapshot, volumes map[string]map[string]*provider.StorageVolume) []config.DiskConfig {
	var disks []config.DiskConfig
	for devName, devProps := range live.Devices {
		if devProps["type"] != "disk" || !strings.HasPrefix(devName, "disk-") {
			continue
		}
		name, _ := strings.CutPrefix(devName, "disk-")
		d := config.DiskConfig{
			Name:     name,
			Pool:     devProps["pool"],
			Path:     devProps["path"],
			Source:   devProps["source"],
			Readonly: devProps["readonly"] == "true",
			Bus:      devProps["io.bus"],
		}
		if d.Path == "" && d.Bus == "" {
			// Block-mode disks default to virtio-scsi (LXD's bus default); lxm
			// omits the key on the device map, so reconstruct it here.
			d.Bus = "virtio-scsi"
		}
		if vol := lookupVolume(volumes, d.Pool, d.Source); vol != nil {
			d.Size = vol.Config["size"]
		}
		disks = append(disks, d)
	}
	slices.SortFunc(disks, func(a, b config.DiskConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return disks
}

// lookupVolume returns the live custom volume for pool/name, or nil.
func lookupVolume(volumes map[string]map[string]*provider.StorageVolume, pool, name string) *provider.StorageVolume {
	if volumes == nil {
		return nil
	}
	if poolVols, ok := volumes[pool]; ok {
		return poolVols[name]
	}
	return nil
}

func getLiveNetworks(live *InstanceSnapshot) []config.NetworkConfig {
	var nets []config.NetworkConfig
	for devName, devProps := range live.Devices {
		if devProps["type"] == "nic" {
			ip := devProps["ipv4.address"]
			parent := devProps["network"]
			if parent == "" {
				parent = devProps["parent"]
			}
			nets = append(nets, config.NetworkConfig{
				Name:   devName,
				IPv4:   ip,
				Parent: parent,
			})
		}
	}
	slices.SortFunc(nets, func(a, b config.NetworkConfig) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return nets
}

func computeSummary(steps []Step) PlanSummary {
	return countsFromSteps(steps).PlanSummary()
}

// ToJSON serializes the Plan to JSON format.
func (p *Plan) ToJSON() (string, error) {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// Recipe reconciliation modes. They decide the predicted action of every
// declared recipe and are the only reason buildRecipeSteps needs a mode: an
// existing step compares digests, a create runs everything, and a recreate
// must run everything even when the stored digests still match (the rebuild
// preserves user.* config but replaces the root filesystem — issue #48 B2).
const (
	recipeModeExisting = ""
	recipeModeCreate   = "create"
	recipeModeRecreate = "recreate"
)

// recipeDeclaration is one declared recipe plus the metadata needed for the
// legacy-digest migration check.
type recipeDeclaration struct {
	step RecipeStep
	meta *recipe.RecipeMetadata
}

// buildRecipeSteps materialises the recipe plan for one instance and compares
// the desired digests with the stored ones in liveInst (nil for a create).
//
// It reads every declared recipe file: plan and apply must agree, so a
// missing/unreadable recipe file is a plan error (exit 3 via planComputeError)
// rather than an apply-time surprise (issue #48 B13). All recipe state keys are
// in the lxm-owned `user.lxm.recipe.` namespace.
func buildRecipeSteps(manifest *config.Config, liveInst *InstanceSnapshot, mode string) ([]RecipeStep, error) {
	var declared []recipeDeclaration
	seenKeys := make(map[string]string, len(manifest.Recipes))

	for _, rg := range manifest.Recipes {
		fallback := rg.RunAs
		if fallback == "" {
			fallback = manifest.User
		}
		for _, scriptPath := range rg.Scripts {
			rMeta, err := recipe.LoadRecipe(scriptPath, manifest.ConfigBaseDir)
			if err != nil {
				return nil, fmt.Errorf("recipe %q of instance %q: %w", scriptPath, manifest.Name, err)
			}
			if rMeta == nil {
				return nil, fmt.Errorf("recipe %q of instance %q: no recipe metadata", scriptPath, manifest.Name)
			}
			runAs := recipe.EffectiveRunAs(rMeta, fallback)
			key := recipe.PathQualifiedHashKey(scriptPath, rMeta.Name)
			identity := scriptPath
			if rMeta.Name != "" {
				identity = rMeta.Name
			}
			if prev, ok := seenKeys[key]; ok {
				return nil, fmt.Errorf("recipe hash key collision on instance %q: recipes %q and %q both map to %q", manifest.Name, prev, identity, key)
			}
			seenKeys[key] = identity

			hash, err := recipe.ComputeRecipeHashV2(rMeta, manifest.ConfigBaseDir, runAs)
			if err != nil {
				return nil, fmt.Errorf("recipe %q of instance %q: %w", scriptPath, manifest.Name, err)
			}
			declared = append(declared, recipeDeclaration{
				step: RecipeStep{
					Name:        rMeta.Name,
					Path:        scriptPath,
					RunAs:       runAs,
					Key:         key,
					Hash:        hash,
					RerunAlways: rg.RerunAlways(),
				},
				meta: rMeta,
			})
		}
	}

	declaredKeys := make(map[string]bool, len(declared))
	orderParts := make([]string, 0, len(declared))
	for _, d := range declared {
		declaredKeys[d.step.Key] = true
		orderParts = append(orderParts, d.step.Key)
	}
	desiredOrder := RecipeOrderValue(orderParts)

	var storedOrder string
	if liveInst != nil {
		storedOrder = liveInst.Config[recipe.OrderStateKey]
	}
	// A membership change (one recipe added or removed) is not reorder drift:
	// only a change in the relative order of the keys present in both lists
	// re-runs every declared recipe (review P1-1). Applying the same helper in
	// apply keeps plan preview and execution in agreement.
	orderChanged := len(declared) > 0 && RecipeOrderChanged(storedOrder, desiredOrder)

	for i := range declared {
		d := &declared[i]
		stored := ""
		if liveInst != nil {
			stored = liveInst.Config[d.step.Key]
		}
		d.step.StoredHash = stored

		switch {
		case mode == recipeModeCreate:
			d.step.Action, d.step.Reason, d.step.Changed = RecipeActionRun, RecipeReasonCreate, true
		case mode == recipeModeRecreate:
			d.step.Action, d.step.Reason, d.step.Changed = RecipeActionRun, RecipeReasonRecreate, true
		case orderChanged:
			// Reordering cannot be expressed by per-recipe content digests, so
			// the documented policy is to re-run every declared recipe in the
			// new declared order.
			d.step.Action, d.step.Reason, d.step.Changed = RecipeActionReorder, RecipeReasonOrder, true
		case stored == "":
			d.step.Action, d.step.Reason, d.step.Changed = RecipeActionRun, RecipeReasonNew, true
		case stored == d.step.Hash:
			if d.step.RerunAlways {
				d.step.Action, d.step.Reason, d.step.Changed = RecipeActionRun, RecipeReasonRerunAlways, true
			} else {
				d.step.Action = RecipeActionNoop
			}
		default:
			changed := true
			if recipe.IsLegacyDigest(stored) {
				// Migration tolerance: a stored pre-v2 digest that still
				// matches its own computation means the recipe is unchanged;
				// apply upgrades the digest opportunistically without running
				// it. Never mass re-run recipes just because the schema moved.
				legacy, legacyErr := recipe.ComputeRecipeHash(d.meta, manifest.ConfigBaseDir)
				if legacyErr != nil {
					return nil, fmt.Errorf("recipe %q of instance %q: %w", d.step.Path, manifest.Name, legacyErr)
				}
				if legacy == stored {
					changed = false
				}
			}
			if !changed {
				if d.step.RerunAlways {
					d.step.Action, d.step.Reason, d.step.Changed = RecipeActionRun, RecipeReasonRerunAlways, true
				} else {
					d.step.Action = RecipeActionNoop
				}
			} else {
				d.step.Action, d.step.Reason, d.step.Changed = RecipeActionRun, RecipeReasonChanged, true
			}
		}
	}

	steps := make([]RecipeStep, 0, len(declared))
	for i := range declared {
		steps = append(steps, declared[i].step)
	}

	// Stale hash keys: anything in the lxm-owned recipe namespace that is no
	// longer declared. apply deletes these keys (no exec, no snapshot) so
	// `lxm status` and the docs' "pruned on the next reconcile" claim are true.
	if liveInst != nil {
		var stale []RecipeStep
		for key := range liveInst.Config {
			if declaredKeys[key] {
				continue
			}
			id, ok := recipe.HashKeyID(key)
			if !ok {
				continue
			}
			stale = append(stale, RecipeStep{
				Name:    id,
				Key:     key,
				Action:  RecipeActionForget,
				Reason:  RecipeReasonRemoved,
				Changed: true,
			})
		}
		slices.SortFunc(stale, func(a, b RecipeStep) int {
			return cmp.Compare(a.Key, b.Key)
		})
		steps = append(steps, stale...)
	}

	if len(steps) == 0 {
		return nil, nil
	}
	return steps, nil
}
