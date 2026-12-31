package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
)

// newImageCmd implements provider-local image inspection and seeding
// (issue #21, IMAGE-SPEC §4.6):
//
//	lxm image list    — enumerate the provider's own image store
//	lxm image import  — pull a simplestreams image into that store once, so an
//	                    airgapped cluster can run instances with local: refs.
//	lxm image publish — publish a stopped instance into the store and create or
//	                    repoint aliases (issue #66)
//	lxm image delete  — remove a superseded local image (issue #66)
func newImageCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Inspect, seed, publish and delete provider-local images",
		Long:  "Inspect the images already present in the managed provider's store, pull one from a simplestreams remote, publish a configured instance as a golden image, or delete a superseded image. Every subcommand honours the global --provider/--remote/--project/--target flags, so image work stays on the same daemon and project the next apply targets.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newImageListCmd(opts, ctx, stdout, getSvc, logger))
	cmd.AddCommand(newImageImportCmd(opts, ctx, stdout, getSvc, logger))
	cmd.AddCommand(newImagePublishCmd(opts, ctx, stdout, stderr, getSvc, logger))
	cmd.AddCommand(newImageDeleteCmd(opts, ctx, stdout, stderr, getSvc, logger))
	return cmd
}

func newImageListCmd(opts *cmdOptions, ctx context.Context, stdout io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	_ = logger
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List images present in the provider's local store",
		Long:  "List the images already present in the managed provider's local image store. Any listed fingerprint or alias can be referenced as image: local:<fingerprint|alias> without any remote resolution or fetch.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			svc, err := getSvc()
			if err != nil {
				return err
			}
			images, err := svc.GetImages(ctx)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("listing provider-local images: %w", err)}
			}

			infos := make([]output.ImageInfo, 0, len(images))
			for _, img := range images {
				aliases := make([]string, 0, len(img.Aliases))
				for _, a := range img.Aliases {
					aliases = append(aliases, a.Name)
				}
				sort.Strings(aliases)
				infos = append(infos, output.ImageInfo{
					Fingerprint:  img.Fingerprint,
					Type:         string(img.Type),
					Architecture: img.Architecture,
					Aliases:      aliases,
					OS:           img.Properties["os"],
					Release:      img.Properties["release"],
				})
			}
			sort.Slice(infos, func(i, j int) bool { return infos[i].Fingerprint < infos[j].Fingerprint })
			lastImageResults = infos

			if opts.format == "json" {
				return nil // envelope emitted by main.go
			}
			if len(infos) == 0 {
				fmt.Fprintln(stdout, "No images present in the provider's local store.")
				fmt.Fprintln(stdout, "Seed one with: lxm image import <remote:alias>")
				return nil
			}
			w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "FINGERPRINT\tTYPE\tARCH\tOS\tALIASES")
			for _, info := range infos {
				osName := info.OS
				if info.Release != "" {
					if osName != "" {
						osName += "/"
					}
					osName += info.Release
				}
				aliases := strings.Join(info.Aliases, ",")
				if aliases == "" {
					aliases = "-"
				}
				arch := info.Architecture
				if arch == "" {
					arch = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", info.Fingerprint, info.Type, arch, osName, aliases)
			}
			_ = w.Flush()
			fmt.Fprintln(stdout)
			fmt.Fprintln(stdout, "Reference any of these without a fetch: image: local:<fingerprint-or-alias>")
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

func newImageImportCmd(opts *cmdOptions, ctx context.Context, stdout io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	var localAlias string
	var imageType string
	var remoteURL string

	cmd := &cobra.Command{
		Use:   "import <remote:alias>",
		Short: "Pull an image from a simplestreams remote into the provider's local store",
		Long: `Pull an image once from a simplestreams remote into the managed provider's local
image store. The image is then available offline as image: local:<alias> — the
supported path for seeding an airgapped cluster.

The remote name is resolved against the built-in simplestreams remotes
(ubuntu, images, …) unless --remote-url is given.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := args[0]
			remote, alias, isRemote := config.SplitImageRef(ref)
			if !isRemote {
				return &exitError{code: 3, err: fmt.Errorf("image import requires a remote:alias reference (e.g. images:ubuntu/24.04); %q is already a local reference", ref)}
			}

			svc, err := getSvc()
			if err != nil {
				return err
			}

			url := remoteURL
			if url == "" {
				remotes := config.BuiltinImageRemotesForProvider(string(svc.ProviderType()))
				var ok bool
				url, ok = remotes[remote]
				if !ok {
					known := make([]string, 0, len(remotes))
					for name := range remotes {
						known = append(known, name)
					}
					sort.Strings(known)
					return &exitError{code: 3, err: fmt.Errorf("unknown image remote %q for import; known remotes: %s (or pass --remote-url)", remote, strings.Join(known, ", "))}
				}
			}

			instType := provider.InstanceTypeContainer
			switch imageType {
			case "", "container":
			case "vm", "virtual-machine":
				instType = provider.InstanceTypeVirtualMachine
			default:
				return &exitError{code: 2, err: fmt.Errorf("invalid --type %q (expected container or virtual-machine)", imageType)}
			}

			aliasName := localAlias
			if aliasName == "" {
				aliasName = remote + "/" + alias
				if instType == provider.InstanceTypeVirtualMachine {
					aliasName += "/vm"
				}
			}

			if opts.dryRun {
				fmt.Fprintf(stdout, "Dry-run: would import %s:%s from %s into the provider's local store as alias %q\n", remote, alias, url, aliasName)
				return nil
			}

			if err := svc.CopyRemoteImage(ctx, url, alias, string(instType), aliasName); err != nil {
				return &exitError{code: 4, err: fmt.Errorf("importing image %q from %s: %w", ref, url, err)}
			}

			lastCommandResults = append(lastCommandResults, output.ResultItem{
				Container: aliasName,
				Action:    "imported",
				OK:        true,
			})
			if opts.format == "json" {
				return nil
			}
			fmt.Fprintf(stdout, "Imported %s from %s as local alias %q\n", ref, url, aliasName)
			fmt.Fprintf(stdout, "Reference it offline as: image: local:%s\n", aliasName)
			return nil
		},
	}
	cmd.Flags().StringVar(&localAlias, "alias", "", "Local alias to assign (default: <remote>/<alias>[/vm])")
	cmd.Flags().StringVar(&imageType, "type", "container", "Image type to import (container|virtual-machine)")
	cmd.Flags().StringVar(&remoteURL, "remote-url", "", "Override the simplestreams remote URL (built-in remotes are used by default)")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	_ = logger
	return cmd
}

// imageCompressionAlgorithms is the CLI allowlist for `image publish
// --compression` (issue #66). The daemon validates the value again; restricting
// it here keeps typos and shell-expanded garbage out of the publish request.
var imageCompressionAlgorithms = map[string]bool{
	"none": true,
	"gzip": true,
	"xz":   true,
	"zstd": true,
}

// imageCompressionExtension is the provider extension that gates
// --compression (advertised by both LXD and Incus).
const imageCompressionExtension = "image_compression_algorithm"

// newImagePublishCmd implements `lxm image publish <instance>` (issue #66).
//
// The ordering is the safety contract: the instance is published by
// fingerprint first, and aliases are written only after the publish succeeded.
// A failed publish therefore never touches the previous golden-image alias; a
// failed alias write leaves the reported image in the store for the caller to
// clean up (never auto-deleted).
func newImagePublishCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	_ = logger

	var (
		aliasFlags   []string
		replaceAlias bool
		description  string
		propertyVals []string
		compression  string
		stopInstance bool
		forceStop    bool
	)

	cmd := &cobra.Command{
		Use:   "publish <instance>",
		Short: "Publish a stopped instance as a local image and create/repoint aliases",
		Long: `Publish a stopped instance into the managed provider's local image store and
optionally create or repoint image aliases, honouring --provider, --remote,
--project and --target.

The image is published by fingerprint first; aliases are written only after the
publish succeeds, so a failed publish never deletes or repoints an existing
alias. An existing alias is only repointed with --replace-alias. Publishing an
unchanged stopped instance twice is normally idempotent: when the daemon
reproduces the fingerprint it is reported with changed=false. The fingerprint is
content+metadata-derived, so provider-side metadata (and --property,
--description, --compression) can yield a new fingerprint; changed is always
computed from the observed result.

--stop gracefully stops a running instance before publishing, --force-stop
force-stops it; both leave the instance stopped. --dry-run previews the publish
without stopping the instance, publishing, or writing aliases.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			instance := args[0]

			svc, err := getSvc()
			if err != nil {
				return err
			}

			// The instance must exist before any flag or mutation work; a miss
			// is TARGET_NOT_FOUND (exit 5), like status/snapshot/run.
			inst, _, err := svc.GetInstance(ctx, instance)
			if err != nil {
				code, _ := svc.ClassifyError(err, "lookup")
				if code == 0 {
					code = 4
				}
				return &exitError{code: code, err: fmt.Errorf("instance %q not found: %w", instance, err)}
			}
			if inst == nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found", instance)}
			}

			// Warnings are collected here, then flushed at return so both the
			// text `Warning:` lines and the JSON warnings[] carry them.
			var warnings []string
			addWarning := func(format string, a ...any) {
				warnings = append(warnings, fmt.Sprintf(format, a...))
			}
			defer func() {
				if len(warnings) == 0 {
					return
				}
				lastCommandWarnings = append(lastCommandWarnings, warnings...)
				if opts.format != "json" {
					printWarnings(stderr, warnings, opts.quietWarnings)
				}
			}()

			// Flag validation: every usage error exits 2 before any mutation.
			sortedAliases, err := validatePublishAliases(aliasFlags)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			if stopInstance && forceStop {
				return &exitError{code: 2, err: errors.New("--stop and --force-stop are mutually exclusive")}
			}
			if replaceAlias && len(sortedAliases) == 0 {
				return &exitError{code: 2, err: errors.New("--replace-alias requires at least one --alias")}
			}
			props, err := parseImageProperties(propertyVals)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			if description != "" {
				props["description"] = description
			}
			compression = strings.ToLower(strings.TrimSpace(compression))
			if compression != "" {
				if !imageCompressionAlgorithms[compression] {
					return &exitError{code: 2, err: fmt.Errorf("invalid --compression %q (allowed: none, gzip, xz, zstd)", compression)}
				}
				if !svc.HasExtension(imageCompressionExtension) {
					return &exitError{code: 4, err: fmt.Errorf("--compression is not supported by this provider: the %q extension is not advertised; omit --compression", imageCompressionExtension)}
				}
			}

			// A running instance cannot be published; require an explicit stop
			// choice and make the "left stopped" consequence visible.
			running := imageInstanceIsRunning(inst)
			if running && !stopInstance && !forceStop {
				return &exitError{code: 2, err: fmt.Errorf("instance %q is running; pass --stop to stop it gracefully or --force-stop to force it before publishing (the instance is left stopped)", instance)}
			}

			// Stop the instance (never in dry-run: a preview mutates nothing)
			// and confirm the daemon reached Stopped before publishing.
			if running && !opts.dryRun {
				if err := svc.UpdateInstanceState(ctx, instance, "stop", forceStop); err != nil {
					return &exitError{code: 4, err: fmt.Errorf("stopping instance %q to publish it: %w", instance, err)}
				}
				stopped, _, err := svc.GetInstance(ctx, instance)
				if err != nil {
					return &exitError{code: 4, err: fmt.Errorf("reading instance %q state after stopping it: %w", instance, err)}
				}
				if stopped == nil || imageInstanceIsRunning(stopped) {
					return &exitError{code: 4, err: fmt.Errorf("instance %q is still running after stopping it; refusing to publish", instance)}
				}
				addWarning("instance %q was stopped to publish and is left stopped", instance)
			}

			// Alias preflight: an existing alias without --replace-alias is a
			// usage error before the publish, so no image is orphaned and the
			// previous alias stays untouched. The current target is reported.
			existingAliases := make(map[string]provider.ImageAlias, len(sortedAliases))
			if len(sortedAliases) > 0 {
				list, err := svc.GetImageAliases(ctx)
				if err != nil {
					return &exitError{code: 4, err: fmt.Errorf("listing image aliases: %w", err)}
				}
				for _, alias := range list {
					existingAliases[alias.Name] = alias
				}
				for _, name := range sortedAliases {
					if old, exists := existingAliases[name]; exists && !replaceAlias {
						return &exitError{code: 2, err: fmt.Errorf("image alias %q already exists (currently targeting %s); pass --replace-alias to repoint it to the published image", name, shortFingerprint(old.Target))}
					}
				}
			}

			// Dry-run: preview only.
			if opts.dryRun {
				if running {
					addWarning("instance %q is running; publishing would stop it and leave it stopped", instance)
				}
				for _, name := range sortedAliases {
					if old, exists := existingAliases[name]; exists && replaceAlias && old.Target != "" {
						addWarning("alias %q would be repointed from %s to the published image", name, shortFingerprint(old.Target))
					}
				}
				lastCommandResults = append(lastCommandResults, output.ResultItem{
					Container: instance,
					Type:      string(inst.Type),
					Action:    "would-publish",
					Changed:   true,
					OK:        true,
				})
				if opts.format == "json" {
					return nil
				}
				preview := fmt.Sprintf("Dry-run: would publish %q as a %s image", instance, imageDisplayType(inst.Type))
				if len(sortedAliases) > 0 {
					preview += fmt.Sprintf(" (aliases: %s)", strings.Join(sortedAliases, ", "))
				} else {
					preview += " (no aliases)"
				}
				fmt.Fprintln(stdout, preview)
				return nil
			}

			// Idempotence bookkeeping: a fingerprint that already existed means
			// this invocation mutated nothing unless an alias actually changed.
			before := make(map[string]struct{})
			imagesBefore, err := svc.GetImages(ctx)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("listing provider-local images: %w", err)}
			}
			for _, image := range imagesBefore {
				before[image.Fingerprint] = struct{}{}
			}

			// Publish WITHOUT aliases: the alias writes below are the only way
			// an existing alias can change, so a publish failure preserves it.
			var publishProps map[string]string
			if len(props) > 0 {
				publishProps = props
			}
			img, err := svc.PublishImage(ctx, provider.ImagePublishRequest{
				Instance:    instance,
				Properties:  publishProps,
				Compression: compression,
			})
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("publishing instance %q as an image: %w", instance, err)}
			}
			if img == nil || img.Fingerprint == "" {
				return &exitError{code: 4, err: fmt.Errorf("publishing instance %q: the provider returned no image fingerprint", instance)}
			}

			imageType := string(img.Type)
			if imageType == "" {
				imageType = imageDisplayType(inst.Type)
			}
			requested := make(map[string]struct{}, len(sortedAliases))
			for _, name := range sortedAliases {
				requested[name] = struct{}{}
			}
			applied := make([]string, 0, len(sortedAliases))
			type aliasOutcome struct {
				name      string
				existed   bool
				oldTarget string
				changed   bool
			}
			outcomes := make([]aliasOutcome, 0, len(sortedAliases))
			aliasChanged := false

			for _, name := range sortedAliases {
				old, existed := existingAliases[name]
				// Preserve an existing alias description unless --description
				// explicitly replaces it (the provider PUT replaces the whole
				// description, so sending "" would clear it).
				aliasDescription := description
				if aliasDescription == "" && existed {
					aliasDescription = old.Description
				}
				_, changed, err := svc.SetImageAlias(ctx, provider.ImageAliasRequest{
					Name:        name,
					Target:      img.Fingerprint,
					Description: aliasDescription,
					Type:        imageType,
					Replace:     replaceAlias,
				})
				if err != nil {
					// The image is already published: never auto-delete it,
					// but make the fingerprint and clean-up action prominent.
					lastImageResults = []output.ImageInfo{imageInfoFromProvider(img, imagePostAliases(existingAliases, requested, applied, img.Fingerprint))}
					addWarning("image %q was published but alias %q could not be set: %v", img.Fingerprint, name, err)
					return &exitError{code: 4, err: fmt.Errorf("image %s was published, but setting alias %q failed: %w; the image is left in the local store (clean up with: lxm image delete %s --force)", shortFingerprint(img.Fingerprint), name, err, shortFingerprint(img.Fingerprint))}
				}
				outcomes = append(outcomes, aliasOutcome{name: name, existed: existed, oldTarget: old.Target, changed: changed})
				applied = append(applied, name)
				aliasChanged = aliasChanged || changed
				if existed && changed && old.Target != img.Fingerprint {
					addWarning("alias %q repointed from %s to %s", name, shortFingerprint(old.Target), shortFingerprint(img.Fingerprint))
				}
			}

			_, fingerprintExisted := before[img.Fingerprint]
			changed := aliasChanged || !fingerprintExisted

			// The reported image is the post-alias view, so callers see the
			// aliases they just requested (plus any unrelated alias that still
			// targets the same fingerprint).
			postAliases := imagePostAliases(existingAliases, requested, applied, img.Fingerprint)
			lastImageResults = []output.ImageInfo{imageInfoFromProvider(img, postAliases)}
			lastCommandResults = append(lastCommandResults, output.ResultItem{
				Container: instance,
				Type:      imageType,
				Action:    "published",
				Changed:   changed,
				OK:        true,
			})

			if opts.format == "json" {
				return nil
			}
			fmt.Fprintf(stdout, "Published instance %q as image %s (%s)\n", instance, shortFingerprint(img.Fingerprint), imageTypeArch(img.Type, img.Architecture))
			for _, outcome := range outcomes {
				switch {
				case !outcome.existed:
					fmt.Fprintf(stdout, "Alias %q -> %s (created)\n", outcome.name, shortFingerprint(img.Fingerprint))
				case outcome.changed && outcome.oldTarget == img.Fingerprint:
					fmt.Fprintf(stdout, "Alias %q -> %s (description updated)\n", outcome.name, shortFingerprint(img.Fingerprint))
				case outcome.changed:
					fmt.Fprintf(stdout, "Alias %q -> %s (repointed from %s)\n", outcome.name, shortFingerprint(img.Fingerprint), shortFingerprint(outcome.oldTarget))
				default:
					fmt.Fprintf(stdout, "Alias %q -> %s (unchanged)\n", outcome.name, shortFingerprint(img.Fingerprint))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&aliasFlags, "alias", nil, "Alias to create or repoint; repeatable (e.g. --alias golden/web)")
	cmd.Flags().BoolVar(&replaceAlias, "replace-alias", false, "Repoint an existing alias to the published image")
	cmd.Flags().StringVar(&description, "description", "", "Image description (stored as property \"description\"; also used for new/repointed aliases)")
	cmd.Flags().StringArrayVar(&propertyVals, "property", nil, "Image property key=value; repeatable (e.g. --property os=Ubuntu)")
	cmd.Flags().StringVar(&compression, "compression", "", "Compression algorithm forwarded to the provider (none|gzip|xz|zstd)")
	cmd.Flags().BoolVar(&stopInstance, "stop", false, "Gracefully stop a running instance before publishing (it is left stopped)")
	cmd.Flags().BoolVar(&forceStop, "force-stop", false, "Force-stop a running instance before publishing (mutually exclusive with --stop; left stopped)")
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

// newImageDeleteCmd implements `lxm image delete <fingerprint|prefix|alias>`
// (issue #66).
func newImageDeleteCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	_ = logger

	cmd := &cobra.Command{
		Use:   "delete <fingerprint|prefix|alias>",
		Short: "Delete an image from the provider's local store",
		Long: `Delete an image from the managed provider's local image store by fingerprint,
unique fingerprint prefix or alias (an optional local: prefix is accepted).

The provider removes every alias pointing at the image together with it. An
image that still has aliases, or that is the base image of an existing
instance, is only deleted with --force; the command then reports everything
that disappears. --dry-run resolves and reports the deletion without deleting
anything and without requiring --force.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := strings.TrimSpace(args[0])
			if inner, ok := config.SplitProviderLocalImage(ref); ok {
				ref = inner
			}
			if ref == "" {
				return &exitError{code: 2, err: errors.New("image delete requires a fingerprint, fingerprint prefix or alias")}
			}

			svc, err := getSvc()
			if err != nil {
				return err
			}
			images, err := svc.GetImages(ctx)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("listing provider-local images: %w", err)}
			}
			aliases, err := svc.GetImageAliases(ctx)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("listing image aliases: %w", err)}
			}

			img, imageAliases, err := resolveImageDeleteTarget(ref, images, aliases)
			if err != nil {
				return err
			}

			// Instances are not prevented from referencing a deleted image by
			// the daemon, but losing a base image breaks recreate/rebuild, so
			// the cheap live check makes that consequence explicit.
			var warnings []string
			var instanceUsage []string
			var instanceUsageErr error
			instances, err := svc.ListInstances(ctx)
			if err != nil {
				instanceUsageErr = err
			} else {
				for _, inst := range instances {
					base := inst.Config["volatile.base_image"]
					if base == "" {
						continue
					}
					if imageFingerprintMatches(base, img.Fingerprint) {
						instanceUsage = append(instanceUsage, inst.Name)
					}
				}
				sort.Strings(instanceUsage)
			}

			gated := len(imageAliases) > 0 || len(instanceUsage) > 0
			if !opts.dryRun && gated && !opts.force {
				return &exitError{code: 2, err: imageDeleteRefusal(ref, img, imageAliases, instanceUsage)}
			}

			if instanceUsageErr != nil {
				warnings = append(warnings, fmt.Sprintf("could not check whether image %s is the base image of an instance: %v", shortFingerprint(img.Fingerprint), instanceUsageErr))
			}
			if len(imageAliases) > 0 {
				if opts.dryRun {
					warnings = append(warnings, fmt.Sprintf("image still referenced by aliases: %s (--force would remove them with the image)", strings.Join(imageAliases, ", ")))
				} else {
					warnings = append(warnings, fmt.Sprintf("image still referenced by aliases: %s (removed with --force)", strings.Join(imageAliases, ", ")))
				}
			}
			if len(instanceUsage) > 0 {
				warnings = append(warnings, fmt.Sprintf("image is the base image of instances: %s; they keep running, but recreate/rebuild will need the image again", strings.Join(instanceUsage, ", ")))
			}
			defer func() {
				if len(warnings) == 0 {
					return
				}
				lastCommandWarnings = append(lastCommandWarnings, warnings...)
				if opts.format != "json" {
					printWarnings(stderr, warnings, opts.quietWarnings)
				}
			}()

			lastImageResults = []output.ImageInfo{imageInfoFromProvider(img, imageAliases)}

			if opts.dryRun {
				lastCommandResults = append(lastCommandResults, output.ResultItem{
					Container: ref,
					Action:    "would-delete",
					Changed:   true,
					OK:        true,
				})
				if opts.format == "json" {
					return nil
				}
				line := fmt.Sprintf("Dry-run: would delete image %s (%s)", shortFingerprint(img.Fingerprint), imageTypeArch(img.Type, img.Architecture))
				if len(imageAliases) > 0 {
					line += fmt.Sprintf("; aliases removed with it: %s", strings.Join(imageAliases, ", "))
				}
				fmt.Fprintln(stdout, line)
				return nil
			}

			if err := svc.DeleteImage(ctx, img.Fingerprint); err != nil {
				return &exitError{code: 4, err: fmt.Errorf("deleting image %s: %w", shortFingerprint(img.Fingerprint), err)}
			}
			lastCommandResults = append(lastCommandResults, output.ResultItem{
				Container: ref,
				Action:    "deleted",
				Changed:   true,
				OK:        true,
			})

			if opts.format == "json" {
				return nil
			}
			fmt.Fprintf(stdout, "Deleted image %s (%s)\n", shortFingerprint(img.Fingerprint), imageTypeArch(img.Type, img.Architecture))
			if len(imageAliases) > 0 {
				fmt.Fprintf(stdout, "Cascaded aliases: %s\n", strings.Join(imageAliases, ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "text", "Output format (text|json)")
	return cmd
}

// validatePublishAliases validates repeatable --alias values and returns them
// sorted. Duplicates and values that cannot be expressed as `image:
// local:<alias>` are usage errors (exit 2).
func validatePublishAliases(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	aliases := make([]string, 0, len(raw))
	for _, name := range raw {
		if name == "" {
			return nil, errors.New("--alias must not be empty")
		}
		if strings.Contains(name, ":") {
			return nil, fmt.Errorf("invalid --alias %q: aliases must not contain \":\" (reference them as image: local:<alias>)", name)
		}
		if strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("invalid --alias %q: aliases must not contain control characters", name)
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, fmt.Errorf("duplicate --alias %q", name)
		}
		seen[name] = struct{}{}
		aliases = append(aliases, name)
	}
	sort.Strings(aliases)
	return aliases, nil
}

// parseImageProperties parses repeatable --property key=value flags. A value
// may be empty; a missing "=" or an empty key is a usage error (exit 2).
func parseImageProperties(raw []string) (map[string]string, error) {
	props := make(map[string]string, len(raw))
	for _, pair := range raw {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid --property %q: expected key=value", pair)
		}
		props[key] = value
	}
	return props, nil
}

// imageInstanceIsRunning reports whether the instance's reported state is
// Running. The daemon rejects publishing a running instance.
func imageInstanceIsRunning(inst *provider.Instance) bool {
	if inst == nil {
		return false
	}
	return strings.EqualFold(inst.Status, "Running") || inst.StatusCode == 103
}

// imagePostAliases returns every alias that targets fingerprint after the
// command's alias writes: requested aliases that were applied, plus unrelated
// pre-existing aliases that already targeted the same fingerprint.
func imagePostAliases(existing map[string]provider.ImageAlias, requested map[string]struct{}, applied []string, fingerprint string) []string {
	set := make(map[string]struct{}, len(applied)+len(existing))
	for name, alias := range existing {
		if _, isRequested := requested[name]; isRequested {
			continue
		}
		if alias.Target == fingerprint {
			set[name] = struct{}{}
		}
	}
	for _, name := range applied {
		set[name] = struct{}{}
	}
	aliases := make([]string, 0, len(set))
	for name := range set {
		aliases = append(aliases, name)
	}
	sort.Strings(aliases)
	return aliases
}

// imageInfoFromProvider converts a provider image into the envelope's ImageInfo
// (post-alias view when aliases is supplied).
func imageInfoFromProvider(img *provider.Image, aliases []string) output.ImageInfo {
	info := output.ImageInfo{
		Fingerprint:  img.Fingerprint,
		Type:         string(img.Type),
		Architecture: img.Architecture,
		Aliases:      aliases,
	}
	if img.Properties != nil {
		info.OS = img.Properties["os"]
		info.Release = img.Properties["release"]
	}
	return info
}

// imageDisplayType is the human/JSON default for an instance type that a
// provider did not report.
func imageDisplayType(instType provider.InstanceType) string {
	if instType == "" {
		return string(provider.InstanceTypeContainer)
	}
	return string(instType)
}

// imageTypeArch renders "type/architecture" for text output.
func imageTypeArch(instType provider.InstanceType, architecture string) string {
	arch := architecture
	if arch == "" {
		arch = "-"
	}
	return imageDisplayType(instType) + "/" + arch
}

// shortFingerprint renders the 12-hex-character form used in text output; JSON
// always carries the full fingerprint.
func shortFingerprint(fingerprint string) string {
	if len(fingerprint) > 12 {
		return fingerprint[:12]
	}
	return fingerprint
}

// imageFingerprintMatches reports whether a configured image reference (a full
// fingerprint or prefix, as stored in volatile.base_image) identifies
// fingerprint.
func imageFingerprintMatches(fingerprint, ref string) bool {
	if ref == "" || fingerprint == "" {
		return false
	}
	if len(ref) < 7 {
		return ref == fingerprint
	}
	return strings.HasPrefix(fingerprint, ref) || strings.HasPrefix(ref, fingerprint)
}

// resolveImageDeleteTarget resolves a delete reference against the provider's
// images: exact fingerprint, then a unique fingerprint prefix, then an exact
// alias name (following the alias target). It returns the image and the
// aliases that point at it (sorted).
func resolveImageDeleteTarget(ref string, images []provider.Image, aliases []provider.ImageAlias) (*provider.Image, []string, error) {
	for i := range images {
		if images[i].Fingerprint == ref {
			return &images[i], imageAliasesForTarget(images[i].Fingerprint, aliases), nil
		}
	}

	var matches []*provider.Image
	for i := range images {
		if strings.HasPrefix(images[i].Fingerprint, ref) {
			matches = append(matches, &images[i])
		}
	}
	if len(matches) > 1 {
		short := make([]string, 0, len(matches))
		for _, match := range matches {
			short = append(short, shortFingerprint(match.Fingerprint))
		}
		sort.Strings(short)
		return nil, nil, &exitError{code: 2, err: fmt.Errorf("ambiguous fingerprint prefix %q: matches %d images (%s); use a longer prefix or the full fingerprint", ref, len(matches), strings.Join(short, ", "))}
	}
	if len(matches) == 1 {
		return matches[0], imageAliasesForTarget(matches[0].Fingerprint, aliases), nil
	}

	for _, alias := range aliases {
		if alias.Name != ref {
			continue
		}
		for i := range images {
			if images[i].Fingerprint == alias.Target {
				return &images[i], imageAliasesForTarget(images[i].Fingerprint, aliases), nil
			}
		}
		return nil, nil, &exitError{code: 5, err: fmt.Errorf("image alias %q points at image %s, which is not present in the local store", ref, shortFingerprint(alias.Target))}
	}

	return nil, nil, &exitError{code: 5, err: fmt.Errorf("image %q not found in the provider's local store (not a fingerprint, unique fingerprint prefix or alias); run 'lxm image list' to see the available images", ref)}
}

// imageAliasesForTarget returns the sorted names of every alias targeting
// fingerprint.
func imageAliasesForTarget(fingerprint string, aliases []provider.ImageAlias) []string {
	names := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if alias.Name != "" && alias.Target == fingerprint {
			names = append(names, alias.Name)
		}
	}
	sort.Strings(names)
	return names
}

// imageDeleteRefusal builds the exit-2 error for an image that still has
// aliases or instance references and was not forced.
func imageDeleteRefusal(ref string, img *provider.Image, aliases, instances []string) error {
	reasons := make([]string, 0, 2)
	if len(aliases) > 0 {
		reasons = append(reasons, fmt.Sprintf("aliases: %s", strings.Join(aliases, ", ")))
	}
	if len(instances) > 0 {
		reasons = append(reasons, fmt.Sprintf("instances: %s", strings.Join(instances, ", ")))
	}
	return fmt.Errorf("refusing to delete image %q (%s): still referenced by %s; pass --force to delete it anyway (aliases are removed with the image and existing instances keep running, but recreate/rebuild will need the image again)", ref, shortFingerprint(img.Fingerprint), strings.Join(reasons, " and "))
}
