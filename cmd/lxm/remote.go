package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/remote"
)

type remoteAddFlags struct {
	token             string
	provider          string
	project           string
	insecure          bool
	acceptCert        bool
	serverFingerprint string
	perRemoteCert     bool
	clientCert        string
	clientKey         string
	certValidity      string
}

func newRemoteCmd(opts *cmdOptions, ctx context.Context, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	remoteCmd := &cobra.Command{
		Use:   "remote",
		Short: "Manage Incus and LXD remote endpoints and trust authentication",
		Long:  "Commands to add, list, remove, and configure remote Incus/LXD endpoints in ~/.config/lxm/remotes.yaml.",
	}

	remoteCmd.AddCommand(newRemoteListCmd(opts, stdout, stderr, logger))
	remoteCmd.AddCommand(newRemoteAddCmd(opts, stdout, stderr, logger))
	remoteCmd.AddCommand(newRemoteRemoveCmd(opts, stdout, stderr, logger))
	remoteCmd.AddCommand(newRemoteSetDefaultCmd(opts, stdout, stderr, logger))
	remoteCmd.AddCommand(newRemoteSetProjectCmd(opts, stdout, stderr, logger))
	remoteCmd.AddCommand(newRemoteCertStatusCmd(opts, stdout, stderr, logger))
	remoteCmd.AddCommand(newRemoteRotateCertCmd(opts, stdout, stderr, logger))

	return remoteCmd
}

func newRemoteListCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List configured remote endpoints",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}

			if opts.format == "json" {
				// Fold the registry into the standard lxm/result/v1 envelope
				// (issue #70): emitting the config document here and letting
				// main.go emit the envelope afterwards produced two
				// concatenated JSON documents that no single-document parser
				// accepts. lastRemoteList is consumed by the envelope emitter.
				infos := make(map[string]output.RemoteInfo, len(cfg.Remotes))
				for name, r := range cfg.Remotes {
					infos[name] = output.RemoteInfo{
						Address:     r.Address,
						Provider:    string(r.Provider),
						Project:     r.Project,
						Protocol:    r.Protocol,
						Default:     name == cfg.DefaultRemote,
						Fingerprint: r.ServerFingerprint,
					}
				}
				lastRemoteList = infos
				lastDefaultRemote = cfg.DefaultRemote
				return nil
			}

			w := tabwriter.NewWriter(stdout, 0, 8, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tADDRESS\tPROVIDER\tPROJECT\tDEFAULT")

			for name, r := range cfg.Remotes {
				isDefault := "NO"
				if name == cfg.DefaultRemote {
					isDefault = "YES"
				}
				prov := string(r.Provider)
				if prov == "" {
					prov = "auto"
				}
				proj := r.Project
				if proj == "" {
					proj = "default"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", name, r.Address, prov, proj, isDefault)
			}
			return w.Flush()
		},
	}
}

func newRemoteAddCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	var addFlags remoteAddFlags

	cmd := &cobra.Command{
		Use:   "add <name> <address>",
		Short: "Add a new remote server and enroll client trust certificate",
		Long: `Add a remote Incus/LXD endpoint and persist its trust material.

For HTTPS endpoints the server certificate is discovered and must be trusted
explicitly: interactively (yes/no prompt), with --server-fingerprint SHA256
(pin before enrolling), or with --accept-certificate/-y. A non-interactive
invocation without one of those flags fails closed instead of silently
trusting whatever certificate answered.

The client certificate defaults to the shared ~/.config/lxm/client.{crt,key}
pair. --per-remote-cert generates a dedicated pair under <config>/certs/, and
--client-cert/--client-key reuse an existing pair; --cert-validity controls the
generated lifetime (e.g. 365d).`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			addr := args[1]

			if !strings.HasPrefix(addr, "https://") && !strings.HasPrefix(addr, "unix://") {
				addr = "https://" + addr
			}
			isHTTPS := strings.HasPrefix(addr, "https://")

			provType := provider.ProviderType(addFlags.provider)
			if provType == "" {
				provType = provider.ProviderTypeIncus
			}
			if provType != provider.ProviderTypeIncus && provType != provider.ProviderTypeLXD && provType != provider.ProviderTypeAuto {
				return &exitError{code: 2, err: fmt.Errorf("invalid provider %q: must be 'incus' or 'lxd'", provType)}
			}

			// Flag validation happens before any network or config mutation.
			if addFlags.insecure && (addFlags.serverFingerprint != "" || addFlags.acceptCert) {
				return &exitError{code: 2, err: fmt.Errorf("--insecure cannot be combined with --server-fingerprint or --accept-certificate")}
			}
			if addFlags.insecure && addFlags.token != "" {
				return &exitError{code: 2, err: fmt.Errorf("--insecure cannot be combined with --token: the trust token would be sent over an unverified TLS connection and could be captured by a man-in-the-middle")}
			}
			if addFlags.serverFingerprint != "" {
				if !isHTTPS {
					return &exitError{code: 2, err: fmt.Errorf("--server-fingerprint requires an https:// address")}
				}
				if _, err := remote.NormalizeFingerprint(addFlags.serverFingerprint); err != nil {
					return &exitError{code: 2, err: err}
				}
			}
			if addFlags.perRemoteCert && (addFlags.clientCert != "" || addFlags.clientKey != "") {
				return &exitError{code: 2, err: fmt.Errorf("--per-remote-cert cannot be combined with --client-cert/--client-key")}
			}
			if (addFlags.clientCert == "") != (addFlags.clientKey == "") {
				return &exitError{code: 2, err: fmt.Errorf("--client-cert and --client-key must be provided together")}
			}
			if addFlags.certValidity != "" && !addFlags.perRemoteCert {
				return &exitError{code: 2, err: fmt.Errorf("--cert-validity only applies when generating a per-remote pair with --per-remote-cert")}
			}
			validity, err := remote.ParseCertValidity(addFlags.certValidity)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			if addFlags.perRemoteCert {
				if err := remote.ValidateRemoteCertName(name); err != nil {
					return &exitError{code: 2, err: err}
				}
			}
			if !isHTTPS && (addFlags.perRemoteCert || addFlags.clientCert != "") {
				return &exitError{code: 2, err: fmt.Errorf("client certificate options only apply to https:// remotes")}
			}
			if !isHTTPS && (addFlags.acceptCert || addFlags.insecure || addFlags.token != "") {
				return &exitError{code: 2, err: fmt.Errorf("trust/enrollment flags only apply to https:// remotes")}
			}

			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}
			if _, exists := cfg.Remotes[name]; exists {
				return &exitError{code: 1, err: fmt.Errorf("remote %q already exists", name)}
			}

			var serverCert string
			var serverFp string

			if isHTTPS {
				if !addFlags.insecure {
					var info *remote.ServerInfo
					var err error
					if addFlags.serverFingerprint != "" {
						// Pin first: a mismatch must abort before anything (including
						// client certificate generation) is trusted or saved.
						info, err = remote.ServerFingerprintMatches(addr, addFlags.serverFingerprint)
						if err != nil {
							return &exitError{code: 4, err: fmt.Errorf("verifying server fingerprint at %s: %w", addr, err)}
						}
						logger.Info("Verified server certificate fingerprint", "fingerprint", info.Fingerprint)
					} else {
						info, err = remote.FetchServerCertificate(addr)
						if err != nil {
							return &exitError{code: 4, err: fmt.Errorf("discovering server at %s: %w", addr, err)}
						}
						logger.Info("Discovered server certificate", "fingerprint", info.Fingerprint)
					}
					serverCert = info.CertPEM
					serverFp = info.Fingerprint

					if addFlags.serverFingerprint == "" && !addFlags.acceptCert {
						if term.IsTerminal(int(os.Stdin.Fd())) {
							// Prompts go to stderr so `--format json` stdout stays a
							// single machine-readable document (issue #70 audit).
							fmt.Fprintf(stderr, "Server certificate SHA-256 fingerprint: %s\n", serverFp)
							fmt.Fprintf(stderr, "Trust server certificate? (yes/no): ")
							reader := bufio.NewReader(os.Stdin)
							input, _ := reader.ReadString('\n')
							input = strings.ToLower(strings.TrimSpace(input))
							if input != "y" && input != "yes" {
								return &exitError{code: 2, err: errors.New("certificate verification rejected by user")}
							}
						} else {
							// Fail closed (issue #74): silent TOFU in CI is exactly the
							// hazard the flag surface exists to remove.
							return &exitError{code: 2, err: fmt.Errorf(
								"refusing to trust an unverified server certificate in non-interactive mode; " +
									"pass --server-fingerprint <sha256> to pin the expected certificate, " +
									"--accept-certificate to explicitly trust the discovered one, or --insecure (not recommended)")}
						}
					}
				}

				certPath, keyPath, clientCertSource, err := resolveClientCertForAdd(name, addFlags, validity)
				if err != nil {
					return &exitError{code: 2, err: err}
				}
				if addFlags.token != "" {
					logger.Info("Enrolling client certificate with trust token...", "certificate", certPath, "source", clientCertSource)
					if provType == provider.ProviderTypeLXD {
						if err := remote.EnrollTrustTokenLXD(addr, addFlags.token, certPath, keyPath, serverCert, addFlags.insecure); err != nil {
							return &exitError{code: 4, err: fmt.Errorf("trust enrollment failed with LXD: %w", err)}
						}
					} else {
						if err := remote.EnrollTrustTokenIncus(addr, addFlags.token, certPath, keyPath, serverCert, addFlags.insecure); err != nil {
							return &exitError{code: 4, err: fmt.Errorf("trust enrollment failed with Incus: %w", err)}
						}
					}
					logger.Info("Client certificate successfully trusted by server.")
				}
				entry := remote.RemoteEntry{
					Address:           addr,
					Provider:          provType,
					Project:           addFlags.project,
					ServerCertificate: serverCert,
					ServerFingerprint: serverFp,
					Insecure:          addFlags.insecure,
				}
				if clientCertSource != "shared" {
					entry.ClientCertificate = certPath
					entry.ClientKey = keyPath
				}
				if entry.Project == "" {
					entry.Project = "default"
				}
				cfg.Remotes[name] = entry
			} else {
				proj := addFlags.project
				if proj == "" {
					proj = "default"
				}
				cfg.Remotes[name] = remote.RemoteEntry{Address: addr, Provider: provType, Project: proj}
			}

			if err := remote.SaveConfig(cfg); err != nil {
				return &exitError{code: 1, err: fmt.Errorf("saving remotes: %w", err)}
			}

			recordRemoteMutation(opts, name, "added")
			if opts.format != "json" {
				fmt.Fprintf(stdout, "Remote %q added successfully (%s).\n", name, addr)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&addFlags.token, "token", "", "Trust token for remote server authentication")
	cmd.Flags().StringVar(&addFlags.provider, "provider", "incus", "Server provider type (incus, lxd)")
	cmd.Flags().StringVar(&addFlags.project, "project", "default", "Default project for this remote")
	cmd.Flags().BoolVar(&addFlags.insecure, "insecure", false, "Disable TLS certificate verification (cannot be combined with certificate or fingerprint pinning or --token)")
	cmd.Flags().BoolVarP(&addFlags.acceptCert, "accept-certificate", "y", false, "Automatically accept server certificate fingerprint without prompting")
	cmd.Flags().StringVar(&addFlags.serverFingerprint, "server-fingerprint", "", "Expected server certificate SHA-256 (hex, ':' separators allowed); a mismatch aborts")
	cmd.Flags().BoolVar(&addFlags.perRemoteCert, "per-remote-cert", false, "Generate a dedicated client certificate pair for this remote under <config>/certs/")
	cmd.Flags().StringVar(&addFlags.clientCert, "client-cert", "", "Existing client certificate path to use for this remote (requires --client-key)")
	cmd.Flags().StringVar(&addFlags.clientKey, "client-key", "", "Existing client key path to use for this remote (requires --client-cert)")
	cmd.Flags().StringVar(&addFlags.certValidity, "cert-validity", "", "Lifetime for a generated per-remote certificate (e.g. 365d, 8760h; default 3650d)")

	return cmd
}

// resolveClientCertForAdd selects or generates the client certificate pair used
// for enrollment and persistence (issue #74). It happens before token
// enrollment so the pair the server trusts is exactly the pair saved.
func resolveClientCertForAdd(name string, flags remoteAddFlags, validity time.Duration) (certPath, keyPath, source string, err error) {
	switch {
	case flags.perRemoteCert:
		dir, err := remote.DefaultConfigDir()
		if err != nil {
			return "", "", "", err
		}
		dir = filepath.Join(dir, "certs")
		base := name
		certPath = filepath.Join(dir, base+".crt")
		keyPath = filepath.Join(dir, base+".key")
		if _, statErr := os.Stat(certPath); statErr == nil {
			if _, statErr := os.Stat(keyPath); statErr == nil {
				if _, err := remote.ParseClientCertificate(certPath, keyPath); err != nil {
					return "", "", "", err
				}
				return certPath, keyPath, "per-remote", nil
			}
		}
		certPath, keyPath, err = remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: dir, BaseName: base, Validity: validity})
		if err != nil {
			return "", "", "", err
		}
		return certPath, keyPath, "per-remote", nil
	case flags.clientCert != "":
		if _, err := remote.ParseClientCertificate(flags.clientCert, flags.clientKey); err != nil {
			return "", "", "", err
		}
		// Persist absolute paths: a relative path recorded in remotes.yaml
		// would be re-resolved against whatever CWD a later lxm invocation has.
		certAbs, err := filepath.Abs(flags.clientCert)
		if err != nil {
			return "", "", "", err
		}
		keyAbs, err := filepath.Abs(flags.clientKey)
		if err != nil {
			return "", "", "", err
		}
		return certAbs, keyAbs, "per-remote", nil
	default:
		certPath, keyPath, err := remote.EnsureClientCertificate()
		if err != nil {
			return "", "", "", err
		}
		return certPath, keyPath, "shared", nil
	}
}

func newRemoteRemoveCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm"},
		Short:   "Remove a remote endpoint from config",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}

			if _, exists := cfg.Remotes[name]; !exists {
				return &exitError{code: 5, err: fmt.Errorf("remote %q not found", name)}
			}

			delete(cfg.Remotes, name)
			if cfg.DefaultRemote == name {
				cfg.DefaultRemote = "local"
			}

			if err := remote.SaveConfig(cfg); err != nil {
				return &exitError{code: 1, err: fmt.Errorf("saving remotes: %w", err)}
			}

			recordRemoteMutation(opts, name, "removed")
			if opts.format != "json" {
				fmt.Fprintf(stdout, "Remote %q removed.\n", name)
			}
			return nil
		},
	}
}

func newRemoteSetDefaultCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:     "set-default <name>",
		Aliases: []string{"switch"},
		Short:   "Set the default remote for CLI operations",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}

			if _, exists := cfg.Remotes[name]; !exists {
				return &exitError{code: 5, err: fmt.Errorf("remote %q not found", name)}
			}

			cfg.DefaultRemote = name
			if err := remote.SaveConfig(cfg); err != nil {
				return &exitError{code: 1, err: fmt.Errorf("saving remotes: %w", err)}
			}

			recordRemoteMutation(opts, name, "default")
			if opts.format != "json" {
				fmt.Fprintf(stdout, "Default remote set to %q.\n", name)
			}
			return nil
		},
	}
}

func newRemoteSetProjectCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "set-project <remote> <project>",
		Short: "Set the default project for a remote endpoint",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			remName := args[0]
			proj := args[1]

			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}

			entry, exists := cfg.Remotes[remName]
			if !exists {
				return &exitError{code: 5, err: fmt.Errorf("remote %q not found", remName)}
			}

			entry.Project = proj
			cfg.Remotes[remName] = entry

			if err := remote.SaveConfig(cfg); err != nil {
				return &exitError{code: 1, err: fmt.Errorf("saving remotes: %w", err)}
			}

			recordRemoteMutation(opts, remName, "project")
			if opts.format != "json" {
				fmt.Fprintf(stdout, "Remote %q project set to %q.\n", remName, proj)
			}
			return nil
		},
	}
}

// recordRemoteMutation records a remote-registry mutation for the JSON
// envelope (issue #70 audit): add/remove/set-default/set-project used to write
// human text to stdout even under --format json, so the envelope was preceded
// by non-JSON text and the command emitted an invalid single-document stream.
func recordRemoteMutation(opts *cmdOptions, name, action string) {
	if opts.format != "json" {
		return
	}
	lastCommandResults = append(lastCommandResults, output.ResultItem{
		Container: name,
		Action:    action,
		Changed:   true,
		OK:        true,
	})
}

// newRemoteCertStatusCmd reports client-certificate expiry per remote
// (issue #74). Expiry is advisory: exit stays 0 and the state is both printed
// and exposed in remote_certificates[] JSON.
func newRemoteCertStatusCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	_ = logger
	return &cobra.Command{
		Use:   "cert-status [name]",
		Short: "Show client certificate paths and expiry for configured remotes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}
			names := make([]string, 0, len(cfg.Remotes))
			if len(args) == 1 {
				if _, ok := cfg.Remotes[args[0]]; !ok {
					return &exitError{code: 5, err: fmt.Errorf("remote %q not found", args[0])}
				}
				names = append(names, args[0])
			} else {
				for name := range cfg.Remotes {
					names = append(names, name)
				}
				sort.Strings(names)
			}

			infos := make([]output.RemoteCertInfo, 0, len(names))
			for _, name := range names {
				entry := cfg.Remotes[name]
				info := output.RemoteCertInfo{Remote: name, ServerFingerprint: entry.ServerFingerprint}
				switch {
				case entry.ClientCertificate != "" || entry.ClientKey != "":
					info.Certificate = entry.ClientCertificate
					info.Key = entry.ClientKey
					info.Source = "per-remote"
				default:
					dir, derr := remote.DefaultConfigDir()
					if derr != nil {
						continue
					}
					info.Certificate = filepath.Join(dir, "client.crt")
					info.Key = filepath.Join(dir, "client.key")
					info.Source = "shared"
				}
				leaf, cerr := remote.ParseClientCertificate(info.Certificate, info.Key)
				if cerr != nil {
					info.CommonName = ""
					if opts.format != "json" {
						fmt.Fprintf(stderr, "Warning: remote %q: %v\n", name, cerr)
					}
					lastCommandWarnings = append(lastCommandWarnings, fmt.Sprintf("remote %q: %v", name, cerr))
					infos = append(infos, info)
					continue
				}
				info.CommonName = leaf.Subject.CommonName
				info.NotBefore = leaf.NotBefore.UTC().Format(time.RFC3339)
				info.NotAfter = leaf.NotAfter.UTC().Format(time.RFC3339)
				info.DaysRemaining = int(time.Until(leaf.NotAfter).Hours() / 24)
				info.Expired = time.Now().After(leaf.NotAfter)
				if info.Expired {
					lastCommandWarnings = append(lastCommandWarnings, fmt.Sprintf("remote %q: client certificate expired on %s", name, info.NotAfter))
				}
				infos = append(infos, info)
			}
			lastRemoteCerts = infos
			if opts.format == "json" {
				return nil
			}
			w := tabwriter.NewWriter(stdout, 0, 8, 2, ' ', 0)
			fmt.Fprintln(w, "REMOTE\tSOURCE\tCOMMON NAME\tNOT AFTER\tDAYS\tSTATE\tCERTIFICATE")
			for _, info := range infos {
				state := "ok"
				if info.Expired {
					state = "EXPIRED"
				} else if info.DaysRemaining < 30 {
					state = "EXPIRING"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", info.Remote, info.Source, info.CommonName, info.NotAfter, info.DaysRemaining, state, info.Certificate)
			}
			_ = w.Flush()
			return nil
		},
	}
}

// newRemoteRotateCertCmd rotates a per-remote client certificate safely
// (issue #74): the old (still trusted) pair enrolls the replacement on the
// server first — copying the old trust record so a restricted credential never
// silently becomes full-admin — and only then are the local files swapped.
// The shared certificate is intentionally not rotatable in this release.
func newRemoteRotateCertCmd(opts *cmdOptions, stdout, stderr io.Writer, logger *slog.Logger) *cobra.Command {
	var validityStr string
	var rotateForce bool
	cmd := &cobra.Command{
		Use:   "rotate-cert <name>",
		Short: "Rotate one remote's per-remote client certificate (server re-enrollment first)",
		Long: `Rotate a per-remote client certificate. The current certificate is used to
enroll the replacement on the server (preserving restricted/projects), and the
local pair is swapped only after the server accepted it. The previous files are
kept next to the new pair as .bak.<unixts>.

Remotes using the shared ~/.config/lxm/client.{crt,key} pair are refused in this
release: rotating that pair would simultaneously break trust for every remote
that uses it. Re-add such remotes with --per-remote-cert to opt in.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			validity, err := remote.ParseCertValidity(validityStr)
			if err != nil {
				return &exitError{code: 2, err: err}
			}
			cfg, err := remote.LoadConfig()
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("loading remotes: %w", err)}
			}
			entry, ok := cfg.Remotes[name]
			if !ok {
				return &exitError{code: 5, err: fmt.Errorf("remote %q not found", name)}
			}
			if !strings.HasPrefix(entry.Address, "https://") {
				return &exitError{code: 2, err: fmt.Errorf("remote %q is not an HTTPS endpoint; client certificates do not apply", name)}
			}
			if entry.ClientCertificate == "" || entry.ClientKey == "" {
				return &exitError{code: 2, err: fmt.Errorf(
					"remote %q uses the shared client certificate; rotating it would affect every remote that shares it. "+
						"Re-add the remote with --per-remote-cert to get a rotatable credential", name)}
			}
			if !rotateForce && !opts.force {
				return &exitError{code: 2, err: fmt.Errorf("rotate-cert replaces the remote's credential files; pass --force to confirm (the server must re-trust the replacement)")}
			}
			ctx := cmd.Context()
			if _, err := remote.ParseClientCertificate(entry.ClientCertificate, entry.ClientKey); err != nil {
				return &exitError{code: 4, err: fmt.Errorf("remote %q: %w", name, err)}
			}

			identity, err := remote.FetchClientCertIdentity(ctx, entry.Address, entry.ClientCertificate, entry.ClientKey, entry.ServerCertificate, entry.Insecure)
			if err != nil {
				return &exitError{code: 4, err: fmt.Errorf("remote %q: %w", name, err)}
			}

			dir := filepath.Dir(entry.ClientCertificate)
			stem := strings.TrimSuffix(filepath.Base(entry.ClientCertificate), ".crt")
			newBase := stem + ".new-" + fmt.Sprintf("%d", time.Now().UnixNano())
			newCert, newKey, err := remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: dir, BaseName: newBase, Validity: validity})
			if err != nil {
				return &exitError{code: 1, err: fmt.Errorf("generating replacement certificate: %w", err)}
			}
			committed := false
			defer func() {
				if !committed {
					_ = os.Remove(newCert)
					_ = os.Remove(newKey)
				}
			}()

			if _, err := remote.ParseClientCertificate(newCert, newKey); err != nil {
				return &exitError{code: 1, err: fmt.Errorf("generated replacement pair is invalid: %w", err)}
			}
			newPEM, err := os.ReadFile(newCert)
			if err != nil {
				return &exitError{code: 1, err: err}
			}
			if err := remote.EnrollReplacementCertificate(ctx, entry.Address, entry.ClientCertificate, entry.ClientKey, entry.ServerCertificate, entry.Insecure, string(newPEM), identity); err != nil {
				return &exitError{code: 4, err: fmt.Errorf("remote %q: server did not accept the replacement certificate (local pair unchanged): %w", name, err)}
			}

			backupSuffix := fmt.Sprintf(".bak.%d", time.Now().Unix())
			if err := swapCertificatePair(entry.ClientCertificate, entry.ClientKey, newCert, newKey, backupSuffix); err != nil {
				return &exitError{code: 1, err: fmt.Errorf("remote %q: replacement enrolled but local swap failed: %w", name, err)}
			}
			committed = true

			recordRemoteMutation(opts, name, "rotated")
			if opts.format != "json" {
				fmt.Fprintf(stdout, "Rotated client certificate for remote %q.\n", name)
				fmt.Fprintf(stdout, "  new certificate: %s\n", entry.ClientCertificate)
				fmt.Fprintf(stdout, "  previous pair kept as: %s%s, %s%s\n", entry.ClientCertificate, backupSuffix, entry.ClientKey, backupSuffix)
				fmt.Fprintf(stdout, "  server trust record: %s (restricted=%v projects=%v)\n", identity.Fingerprint, identity.Restricted, identity.Projects)
				fmt.Fprintf(stdout, "  remove the old certificate from the server's trust store once the new one is verified.\n")
			}
			_ = logger
			return nil
		},
	}
	cmd.Flags().StringVar(&validityStr, "cert-validity", "", "Lifetime for the replacement certificate (e.g. 365d, 8760h; default 3650d)")
	cmd.Flags().BoolVar(&rotateForce, "force", false, "Confirm replacing the remote's credential files")
	_ = stderr
	return cmd
}

// swapCertificatePair atomically replaces the local certificate pair, keeping
// the previous files with the given backup suffix. A failure while swapping is
// rolled back so the remote can still authenticate with its old credential.
func swapCertificatePair(certPath, keyPath, newCert, newKey, backupSuffix string) error {
	oldCertBackup := certPath + backupSuffix
	oldKeyBackup := keyPath + backupSuffix
	if err := os.Rename(certPath, oldCertBackup); err != nil {
		return fmt.Errorf("backing up old certificate: %w", err)
	}
	if err := os.Rename(keyPath, oldKeyBackup); err != nil {
		_ = os.Rename(oldCertBackup, certPath)
		return fmt.Errorf("backing up old key: %w", err)
	}
	if err := os.Rename(newCert, certPath); err != nil {
		_ = os.Rename(oldCertBackup, certPath)
		_ = os.Rename(oldKeyBackup, keyPath)
		return fmt.Errorf("installing new certificate: %w", err)
	}
	if err := os.Rename(newKey, keyPath); err != nil {
		_ = os.Remove(certPath)
		_ = os.Rename(oldCertBackup, certPath)
		_ = os.Rename(oldKeyBackup, keyPath)
		return fmt.Errorf("installing new key: %w", err)
	}
	return nil
}
