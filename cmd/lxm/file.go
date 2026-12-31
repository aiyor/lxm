package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
)

const (
	// fileModifyPermissionsExtension is the provider capability that allows
	// mode/uid/gid to be applied to an already-existing guest file (LXD
	// 5.21+). Incus does not expose it, so on Incus explicit attributes only
	// apply when the file is created.
	fileModifyPermissionsExtension = "instances_files_modify_permissions"

	// fileCreateDirsMode is the mode requested for parent directories created
	// by --create-dirs. Providers apply it only when the directory is new.
	fileCreateDirsMode = 0o755

	// fileStdinMode is the guest mode used for a stdin push without --mode.
	fileStdinMode = 0o644

	// fileFallbackMode is used for a pulled local file when the provider
	// reports no usable mode (FileInfo.Mode == 0).
	fileFallbackMode = 0o644

	// fileMaxSymlinkTarget bounds how much of a symlink target is read into an
	// error message. The provider returns the link target as file content.
	fileMaxSymlinkTarget = 4096
)

// newFileCmd implements provider-file transfer for one instance (issue #67):
//
//	lxm file push <local-path|-> <instance>:<remote-path>
//	lxm file pull <instance>:<remote-path> <local-path|->
//
// Both subcommands go through the provider file API and therefore work over
// every transport the global targeting flags select (--provider, --remote,
// --project, --target) without invoking the incus or lxc CLI.
func newFileCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "file",
		Short: "Push and pull files to and from instances",
		Long: `Transfer single files between the local host and an instance through the provider file API.

push writes a local file (or stdin) into the guest; pull reads one guest file back. Both honour
the invocation targeting flags (--provider, --remote, --project, --target) and never shell out to
the incus or lxc CLI. Push is a direct in-place write (the provider file API has no atomic
replace); pull-to-file writes a temporary file next to the destination and renames it, so the
local destination is never left partially written.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newFilePushCmd(opts, ctx, stdout, stderr, getSvc, logger))
	cmd.AddCommand(newFilePullCmd(opts, ctx, stdout, stderr, getSvc, logger))
	return cmd
}

// newFilePushCmd implements `lxm file push`. The destination is written
// directly by the daemon (no temp+rename primitive is exposed by the provider
// file API); --create-dirs creates missing guest parents with the directory
// API, never by exec'ing mkdir in the guest.
func newFilePushCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	_ = logger
	var (
		modeFlag   string
		uidFlag    int64
		gidFlag    int64
		createDirs bool
	)

	cmd := &cobra.Command{
		Use:   "push <local-path|-> <instance>:<remote-path>",
		Short: "Copy a local file (or stdin) into an instance",
		Long: `Copy one local file, or standard input when <local-path> is "-", into an instance at
<instance>:<remote-path>. The guest path is resolved root-relative and normalised (path.Clean);
relative paths are accepted.

The provider writes the file directly, overwriting an existing file in place. Explicit
--mode/--uid/--gid are applied to a newly created file and, on providers with the
instances_files_modify_permissions extension (LXD 5.21+), also to an existing file; on Incus
they only apply when the file is created, and a warning is emitted. --mode only accepts
0000-0777 because setuid/setgid/sticky bits cannot be represented through the provider file API.

Use --create-dirs (-p) to create missing parent directories in the guest (mode 0755) through the
provider directory API.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			localPath := args[0]
			instance, guestPath, err := parseInstanceFileTarget(args[1])
			if err != nil {
				return &exitError{code: 2, err: err}
			}

			// Resolve the guest mode before touching the daemon: the default is
			// the local file's permission bits (following symlinks), 0644 for
			// stdin. This also rejects a missing/non-regular local source with
			// a usage error before any remote work happens.
			mode, err := localPushMode(localPath)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			if cmd.Flags().Changed("mode") {
				mode, err = parseFileMode(modeFlag)
				if err != nil {
					return &exitError{code: 2, err: err}
				}
			}
			if uidFlag < 0 {
				return &exitError{code: 2, err: fmt.Errorf("--uid must be a non-negative owner id, got %d", uidFlag)}
			}
			if gidFlag < 0 {
				return &exitError{code: 2, err: fmt.Errorf("--gid must be a non-negative group id, got %d", gidFlag)}
			}

			svc, err := getSvc()
			if err != nil {
				return err
			}
			// Pre-check the instance so a 404 below is unambiguously the file
			// path, not a mistyped instance name (matches status/snapshot/run).
			if _, _, err := svc.GetInstance(ctx, instance); err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", instance, err)}
			}

			explicitAttrs := cmd.Flags().Changed("mode") || cmd.Flags().Changed("uid") || cmd.Flags().Changed("gid")
			modifyExisting := explicitAttrs && svc.HasExtension(fileModifyPermissionsExtension)
			if explicitAttrs && !modifyExisting {
				warning := fmt.Sprintf("provider does not support changing the permissions of an existing file (the %s extension is absent); --mode/--uid/--gid apply only when the guest file is created", fileModifyPermissionsExtension)
				lastCommandWarnings = append(lastCommandWarnings, warning)
				if !isJSONOutput(opts) {
					printWarnings(stderr, []string{warning}, opts.quietWarnings)
				}
			}

			if opts.dryRun {
				if isJSONOutput(opts) {
					lastCommandResults = append(lastCommandResults, fileResultItem(instance, "would-push", guestPath, 0))
					return nil
				}
				fmt.Fprintf(stdout, "Dry-run: would push %s -> %s:%s (mode %04o, uid %d, gid %d)\n", localPath, instance, guestPath, mode, uidFlag, gidFlag)
				return nil
			}

			// stdin is spooled to a bounded, seekable host temp file (mode 0600)
			// instead of being read into memory: the provider may need a
			// ReadSeeker and large streams stay bounded. A local file is already
			// seekable, so it is streamed directly.
			reader, size, digest, cleanup, err := openPushSource(cmd, localPath)
			if err != nil {
				return err
			}
			defer cleanup()

			if createDirs {
				if err := ensureGuestDirs(ctx, svc, instance, path.Dir(guestPath)); err != nil {
					return &exitError{code: 4, err: fmt.Errorf("--create-dirs: %w", err)}
				}
			}

			err = svc.WriteInstanceFile(ctx, instance, guestPath, reader, provider.InstanceFileWriteOptions{
				Type:           "file",
				Mode:           mode,
				UID:            uidFlag,
				GID:            gidFlag,
				ModifyExisting: modifyExisting,
			})
			if err != nil {
				writeErr := fmt.Errorf("writing %s:%s: %w", instance, guestPath, err)
				if !createDirs && isMissingGuestPathError(err) {
					writeErr = fmt.Errorf("%w; re-run with --create-dirs (-p) to create missing parent directories", writeErr)
				}
				return &exitError{code: 4, err: writeErr}
			}

			lastCommandResults = append(lastCommandResults, fileResultItem(instance, "pushed", guestPath, size))
			if isJSONOutput(opts) {
				return nil // envelope emitted by main.go
			}
			fmt.Fprintf(stdout, "Pushed %s -> %s:%s (%d bytes, mode %04o, uid %d, gid %d, sha256 %s)\n",
				localPath, instance, guestPath, size, mode, uidFlag, gidFlag, digest)
			return nil
		},
	}

	cmd.Flags().StringVar(&modeFlag, "mode", "", "Permissions for the guest file, octal 0000-0777 (default: the local file's mode; 0644 for stdin)")
	cmd.Flags().Int64Var(&uidFlag, "uid", 0, "Owner uid for a newly created file (default 0)")
	cmd.Flags().Int64Var(&gidFlag, "gid", 0, "Owner gid for a newly created file (default 0)")
	cmd.Flags().BoolVarP(&createDirs, "create-dirs", "p", false, "Create missing parent directories in the guest (mode 0755)")
	return cmd
}

// newFilePullCmd implements `lxm file pull`. A local file destination is
// written atomically (temp file in the destination directory + rename); "-"
// streams the raw bytes to stdout and therefore cannot share stdout with the
// JSON envelope.
func newFilePullCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, getSvc serviceGetter, logger *slog.Logger) *cobra.Command {
	_ = logger
	_ = stderr
	var createDirs bool

	cmd := &cobra.Command{
		Use:   "pull <instance>:<remote-path> <local-path|->",
		Short: "Copy a file from an instance to the local host (or stdout)",
		Long: `Copy one regular file from an instance to a local path, or to standard output when
<local-path> is "-". The guest path is resolved root-relative and normalised (path.Clean).

A local destination is written atomically: the bytes go to a temporary file in the destination
directory and are renamed into place, so a failed or interrupted pull never truncates the existing
destination. A newly created local file takes the guest file's mode; an existing local file keeps
its current mode. Directory and symlink pulls are refused (exit 2) because the provider file API
returns no portable recursive/target representation; pull the individual file instead.

"-" writes only the raw file bytes to stdout (no text summary), so it is rejected with
--format json (exit 2). Use --create-dirs (-p) to create missing parent directories of
<local-path>.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			instance, guestPath, err := parseInstanceFileTarget(args[0])
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			localPath := args[1]
			if localPath == "" {
				return &exitError{code: 2, err: fmt.Errorf("local path must not be empty (use - to write to stdout)")}
			}
			toStdout := localPath == "-"
			// Reject the conflict before any provider work or stdout output:
			// main.go appends the JSON envelope after RunE, which would corrupt
			// a raw byte stream (and vice versa).
			if toStdout && isJSONOutput(opts) {
				return &exitError{code: 2, err: fmt.Errorf("raw stdout (local path \"-\") cannot be combined with --format json: write to a local file or omit --format json")}
			}

			svc, err := getSvc()
			if err != nil {
				return err
			}
			if _, _, err := svc.GetInstance(ctx, instance); err != nil {
				return &exitError{code: 5, err: fmt.Errorf("instance %q not found: %w", instance, err)}
			}

			if opts.dryRun {
				if isJSONOutput(opts) {
					lastCommandResults = append(lastCommandResults, fileResultItem(instance, "would-pull", guestPath, 0))
					return nil
				}
				fmt.Fprintf(stdout, "Dry-run: would pull %s:%s -> %s\n", instance, guestPath, localPath)
				return nil
			}

			body, info, err := svc.ReadInstanceFile(ctx, instance, guestPath)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("reading %s:%s: %w", instance, guestPath, err)}
			}

			// Branch on the provider-reported type before writing anything
			// locally: a symlink's "content" is its target path, and a directory
			// has no portable file body.
			switch info.Type {
			case "directory":
				closeFileBody(body)
				return &exitError{code: 2, err: fmt.Errorf("%s:%s is a directory; recursive pull is not supported — pull individual files or archive it in the guest", instance, guestPath)}
			case "symlink":
				target := readSymlinkTarget(body)
				closeFileBody(body)
				return &exitError{code: 2, err: fmt.Errorf("%s:%s is a symlink to %q; pulling symlinks is not supported — pull the target file directly", instance, guestPath, target)}
			}
			if body == nil {
				return &exitError{code: 1, err: fmt.Errorf("provider returned no content for %s:%s", instance, guestPath)}
			}
			defer body.Close()

			if toStdout {
				if _, err := io.Copy(stdout, body); err != nil {
					return &exitError{code: 4, err: fmt.Errorf("streaming %s:%s to stdout: %w", instance, guestPath, err)}
				}
				return nil
			}

			size, err := pullFileAtomically(body, localPath, info, createDirs)
			if err != nil {
				return &exitError{code: 2, err: err}
			}

			lastCommandResults = append(lastCommandResults, fileResultItem(instance, "pulled", guestPath, size))
			if isJSONOutput(opts) {
				return nil // envelope emitted by main.go
			}
			mode := effectiveFileMode(info.Mode)
			fmt.Fprintf(stdout, "Pulled %s:%s -> %s (%d bytes, mode %04o, uid %d, gid %d)\n",
				instance, guestPath, localPath, size, mode, info.UID, info.GID)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&createDirs, "create-dirs", "p", false, "Create missing parent directories of <local-path>")
	return cmd
}

// parseInstanceFileTarget splits "<instance>:<remote-path>" on the first
// colon. Remote selection is the --remote global flag, never a
// "remote:instance:path" prefix. The guest path is normalised root-relatively
// (mirroring lxc) and must name something below "/".
func parseInstanceFileTarget(spec string) (instance, guestPath string, err error) {
	if strings.ContainsRune(spec, 0) {
		return "", "", fmt.Errorf("invalid target %q: NUL bytes are not allowed", spec)
	}
	instance, raw, ok := strings.Cut(spec, ":")
	if !ok {
		return "", "", fmt.Errorf("invalid target %q: expected <instance>:<remote-path>", spec)
	}
	if instance == "" {
		return "", "", fmt.Errorf("invalid target %q: instance name is empty", spec)
	}
	if raw == "" {
		return "", "", fmt.Errorf("invalid target %q: remote path is empty", spec)
	}
	guestPath = path.Clean("/" + raw)
	if guestPath == "/" {
		return "", "", fmt.Errorf("invalid target %q: remote path must name a file below /, not the guest root", spec)
	}
	return instance, guestPath, nil
}

// parseFileMode accepts a 1-4 digit octal mode in 0000-0777. Anything wider is
// rejected rather than silently reinterpreted by the daemon (the provider
// formats the mode header with %04o and parses it base-0, so setuid/sticky bits
// cannot be represented and 4-digit values with a leading non-zero digit would
// corrupt the permission bits).
func parseFileMode(raw string) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("--mode must not be empty; expected octal 0000-0777")
	}
	if len(raw) > 4 {
		return 0, fmt.Errorf("invalid --mode %q: expected octal 0000-0777 (setuid/setgid/sticky bits cannot be represented through the provider file API)", raw)
	}
	for _, r := range raw {
		if r < '0' || r > '7' {
			return 0, fmt.Errorf("invalid --mode %q: expected octal digits 0-7 in 0000-0777", raw)
		}
	}
	value, err := strconv.ParseUint(raw, 8, 32)
	if err != nil || value > 0o777 {
		return 0, fmt.Errorf("invalid --mode %q: expected octal 0000-0777 (setuid/setgid/sticky bits cannot be represented through the provider file API)", raw)
	}
	return int(value), nil
}

// localPushMode resolves the default guest mode for a push: the local file's
// permission bits (following symlinks) or 0644 for stdin. It also rejects a
// missing, directory or otherwise non-regular local source as a usage error.
func localPushMode(localPath string) (int, error) {
	if localPath == "-" {
		return fileStdinMode, nil
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return 0, fmt.Errorf("local file %q: %w", localPath, err)
	}
	if info.IsDir() {
		return 0, fmt.Errorf("local path %q is a directory; only a single regular file can be pushed", localPath)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("local path %q is not a regular file; only regular files can be pushed", localPath)
	}
	return int(info.Mode().Perm()), nil
}

// openPushSource opens the local source as a seekable reader and returns the
// byte count and sha256 digest of exactly what will be written. stdin is
// spooled to a mode-0600 host temp file that the returned cleanup removes.
func openPushSource(cmd *cobra.Command, localPath string) (reader io.ReadSeeker, size int64, digest string, cleanup func(), err error) {
	hasher := sha256.New()
	if localPath == "-" {
		tmp, tmpErr := os.CreateTemp("", "lxm-file-push-*")
		if tmpErr != nil {
			return nil, 0, "", nil, &exitError{code: 2, err: fmt.Errorf("spooling stdin to a temporary file: %w", tmpErr)}
		}
		cleanup = func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
		size, err = io.Copy(io.MultiWriter(tmp, hasher), cmd.InOrStdin())
		if err != nil {
			cleanup()
			return nil, 0, "", nil, &exitError{code: 2, err: fmt.Errorf("reading stdin: %w", err)}
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			cleanup()
			return nil, 0, "", nil, &exitError{code: 1, err: fmt.Errorf("rewinding stdin spool file: %w", err)}
		}
		return tmp, size, hex.EncodeToString(hasher.Sum(nil)), cleanup, nil
	}

	file, openErr := os.Open(localPath)
	if openErr != nil {
		return nil, 0, "", nil, &exitError{code: 2, err: fmt.Errorf("opening local file %q: %w", localPath, openErr)}
	}
	cleanup = func() { _ = file.Close() }
	size, err = io.Copy(hasher, file)
	if err != nil {
		cleanup()
		return nil, 0, "", nil, &exitError{code: 2, err: fmt.Errorf("reading local file %q: %w", localPath, err)}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, "", nil, &exitError{code: 1, err: fmt.Errorf("rewinding local file %q: %w", localPath, err)}
	}
	return file, size, hex.EncodeToString(hasher.Sum(nil)), cleanup, nil
}

// ensureGuestDirs creates dir and every missing ancestor inside the guest
// through the provider directory API (never by exec'ing mkdir). It mirrors
// lxc's recursiveMkdir: find the deepest existing ancestor, verify it is a
// directory, then create the missing components top-down (the provider treats
// an existing directory as success, so the walk is idempotent).
func ensureGuestDirs(ctx context.Context, svc provider.Driver, instance, dir string) error {
	dir = path.Clean("/" + dir)
	if dir == "/" {
		return nil
	}
	components := strings.Split(strings.TrimPrefix(dir, "/"), "/")

	existing := 0
	for i := len(components); i >= 1; i-- {
		current := "/" + strings.Join(components[:i], "/")
		body, info, err := svc.ReadInstanceFile(ctx, instance, current)
		if err != nil {
			closeFileBody(body)
			continue // not present (or not readable as a file): keep walking up
		}
		closeFileBody(body)
		if info.Type != "directory" {
			return fmt.Errorf("%s exists in the guest and is not a directory (type %q)", current, info.Type)
		}
		existing = i
		break
	}

	for i := existing + 1; i <= len(components); i++ {
		current := "/" + strings.Join(components[:i], "/")
		err := svc.WriteInstanceFile(ctx, instance, current, nil, provider.InstanceFileWriteOptions{
			Type: "directory",
			Mode: fileCreateDirsMode,
			UID:  -1, // provider default ownership
			GID:  -1,
		})
		if err != nil {
			return fmt.Errorf("creating guest directory %s: %w", current, err)
		}
	}
	return nil
}

// pullFileAtomically streams body into a temp file next to localPath and
// renames it into place. A new destination takes the guest file's mode; an
// existing destination keeps its current mode. createDirs creates missing
// local parent directories.
func pullFileAtomically(body io.Reader, localPath string, info provider.FileInfo, createDirs bool) (int64, error) {
	destination := filepath.Clean(localPath)

	isNew := true
	var existingMode os.FileMode
	if stat, err := os.Stat(destination); err == nil {
		if stat.IsDir() {
			return 0, fmt.Errorf("local path %q is a directory", localPath)
		}
		existingMode = stat.Mode().Perm()
		isNew = false
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("inspecting local path %q: %w", localPath, err)
	}

	dir := filepath.Dir(destination)
	if createDirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, fmt.Errorf("creating local parent directories for %q: %w", localPath, err)
		}
	}

	tmp, err := os.CreateTemp(dir, ".lxm-file-pull-*")
	if err != nil {
		if !createDirs && errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("creating a temporary file next to %q: %w; re-run with --create-dirs (-p) to create missing local parent directories", localPath, err)
		}
		return 0, fmt.Errorf("creating a temporary file next to %q: %w", localPath, err)
	}
	tmpName := tmp.Name()
	removeTemp := true
	defer func() {
		_ = tmp.Close()
		if removeTemp {
			_ = os.Remove(tmpName)
		}
	}()

	size, err := io.Copy(tmp, body)
	if err != nil {
		return 0, fmt.Errorf("writing local file %q: %w", localPath, err)
	}
	mode := effectiveFileMode(info.Mode)
	if !isNew {
		mode = existingMode
	}
	if err := tmp.Chmod(mode); err != nil {
		return 0, fmt.Errorf("setting mode %04o on local file %q: %w", uint32(mode), localPath, err)
	}
	if err := tmp.Sync(); err != nil {
		return 0, fmt.Errorf("syncing local file %q: %w", localPath, err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("closing local file %q: %w", localPath, err)
	}
	if err := os.Rename(tmpName, destination); err != nil {
		return 0, fmt.Errorf("installing local file %q: %w", localPath, err)
	}
	removeTemp = false
	return size, nil
}

// effectiveFileMode returns the provider-reported permission bits, falling back
// to 0644 when the provider reports none (the SDK response carries no mode for
// every provider/auth combination).
func effectiveFileMode(mode os.FileMode) os.FileMode {
	if perm := mode.Perm(); perm != 0 {
		return perm
	}
	return fileFallbackMode
}

// fileResultItem builds the additive results[] entry for a file transfer
// (issue #67). The guest path is the path key; pull-to-stdout emits no result
// because it is rejected with --format json.
func fileResultItem(instance, action, guestPath string, size int64) output.ResultItem {
	return output.ResultItem{
		Container: instance,
		Action:    action,
		Changed:   true,
		OK:        true,
		Path:      guestPath,
		Size:      size,
	}
}

// isJSONOutput reports whether the invocation asked for the JSON envelope. The
// root command validates case-insensitively, so the comparison must too.
func isJSONOutput(opts *cmdOptions) bool {
	return strings.EqualFold(opts.format, "json")
}

// isMissingGuestPathError reports whether a provider write error looks like a
// missing parent directory, so the CLI can suggest --create-dirs. The exact
// daemon text varies (LXD 404 "Not Found", SFTP "no such file"), so this is a
// hint classifier only; the exit code is 4 either way.
func isMissingGuestPathError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, fragment := range []string{"not found", "no such file", "does not exist", "missing"} {
		if strings.Contains(message, fragment) {
			return true
		}
	}
	return false
}

// readSymlinkTarget reads the bounded link target the provider returns as
// symlink content, for an actionable pull error message.
func readSymlinkTarget(body io.Reader) string {
	if body == nil {
		return ""
	}
	target, err := io.ReadAll(io.LimitReader(body, fileMaxSymlinkTarget))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(target))
}

// closeFileBody closes a provider file body when one was returned.
func closeFileBody(body io.ReadCloser) {
	if body != nil {
		_ = body.Close()
	}
}
