package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
)

// newImageCmd implements provider-local image inspection and seeding
// (issue #21, IMAGE-SPEC §4.6):
//
//	lxm image list   — enumerate the provider's own image store
//	lxm image import — pull a simplestreams image into that store once, so an
//	                   airgapped cluster can run instances with local: refs.
func newImageCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	_ = ctx
	_ = opts
	_ = stderr
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Inspect and seed the provider's local image store",
		Long:  "Inspect the images already present in the managed provider's store, or pull one from a simplestreams remote so airgapped clusters can launch from provider-local references (image: local:<fingerprint|alias>).",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newImageListCmd(opts, ctx, stdout, getSvc, logger))
	cmd.AddCommand(newImageImportCmd(opts, ctx, stdout, getSvc, logger))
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
