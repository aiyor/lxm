package provider

import (
	"context"
	"errors"
	"io"
)

// InstanceService handles container and VM lifecycle operations.
type InstanceService interface {
	GetInstance(ctx context.Context, name string) (*Instance, string, error)
	ListInstances(ctx context.Context) ([]Instance, error)
	CreateInstance(ctx context.Context, req InstanceCreateRequest) error
	UpdateInstance(ctx context.Context, name string, req InstanceUpdateRequest, etag string) error
	DeleteInstance(ctx context.Context, name string) error
	UpdateInstanceState(ctx context.Context, name string, action string, force bool) error
	RebuildInstance(ctx context.Context, name string, req InstanceRebuildRequest) error

	// Exec & Guest Operations
	ResolveUID(ctx context.Context, name string, username string) (uint32, error)
	ResolveUserEnv(ctx context.Context, name string, username string) (*UserEnv, error)
	ExecInstance(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string) (ExecResult, error)
	// ExecInstanceWithInput runs a command with the supplied stdin stream
	// (issue #68). It exists so script bodies are delivered over stdin instead
	// of argv, which removes the Linux MAX_ARG_STRLEN ceiling and keeps script
	// contents out of the guest's world-readable /proc/<pid>/cmdline. The
	// plain ExecInstance is the empty-stdin form of the same operation.
	ExecInstanceWithInput(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string, stdin io.Reader) (ExecResult, error)
	InteractiveExecInstance(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string) error
	CreateInstanceFile(ctx context.Context, name string, path string, content io.Reader, mode int, uid, gid int64) error
	// WriteInstanceFile writes a file, directory or symlink with explicit
	// options (issue #67). CreateInstanceFile remains the simple file-only
	// wrapper used by recipes and apply.
	WriteInstanceFile(ctx context.Context, name string, path string, content io.Reader, opts InstanceFileWriteOptions) error
	// ReadInstanceFile opens a file inside an instance for reading (issue #67).
	// The returned FileInfo carries the provider-reported ownership/mode so
	// callers can preserve it on a pull-to-file.
	ReadInstanceFile(ctx context.Context, name string, path string) (io.ReadCloser, FileInfo, error)
	DeleteInstanceFile(ctx context.Context, name string, path string) error
	GetIP(ctx context.Context, name string) (string, error)
	// GetInstanceAddresses returns the instance's current network addresses,
	// including interface name, family, prefix length and scope (issue #54).
	// 'lxm list' reads this from the bulk inventory; 'lxm status' uses this
	// method to describe one instance without a full fleet listing.
	GetInstanceAddresses(ctx context.Context, name string) ([]InstanceAddress, error)

	// Snapshot Operations
	CreateInstanceSnapshot(ctx context.Context, name string, snapName string, stateful bool) error
	DeleteInstanceSnapshot(ctx context.Context, name string, snapName string) error
	GetInstanceSnapshots(ctx context.Context, name string) ([]Snapshot, error)
	RestoreInstanceSnapshot(ctx context.Context, name string, snapName string) error

	// Provider Metadata & Error Classification (In-Memory / Context-Free)
	ProviderType() ProviderType
	HasExtension(name string) bool
	ClassifyError(err error, intent string) (int, bool)
}

// NetworkService handles bridges, OVN networks, and Network ACLs.
type NetworkService interface {
	GetNetworks(ctx context.Context) ([]Network, error)
	GetNetwork(ctx context.Context, name string) (*Network, string, error)
	CreateNetwork(ctx context.Context, net NetworkCreateRequest) error
	UpdateNetwork(ctx context.Context, name string, net NetworkUpdateRequest, etag string) error
	DeleteNetwork(ctx context.Context, name string) error
	GetNetworkACLs(ctx context.Context) ([]NetworkACL, error)
	GetNetworkACL(ctx context.Context, name string) (*NetworkACL, string, error)
	CreateNetworkACL(ctx context.Context, acl NetworkACLCreateRequest) error
	UpdateNetworkACL(ctx context.Context, name string, acl NetworkACLUpdateRequest, etag string) error
	DeleteNetworkACL(ctx context.Context, name string) error
}

// StorageService handles custom storage pools and volumes.
type StorageService interface {
	GetStoragePoolNames(ctx context.Context) ([]string, error)
	GetStoragePoolVolume(ctx context.Context, pool, volType, name string) (*StorageVolume, string, error)
	GetStoragePoolVolumes(ctx context.Context, pool string) ([]StorageVolume, error)
	CreateStoragePoolVolume(ctx context.Context, pool string, vol StorageVolumeCreateRequest) error
	UpdateStoragePoolVolume(ctx context.Context, pool, volType, name string, vol StorageVolumeUpdateRequest, etag string) error
	DeleteStoragePoolVolume(ctx context.Context, pool, volType, name string) error
}

// ImageService handles local image aliases and remote simplestreams fetches.
type ImageService interface {
	GetImages(ctx context.Context) ([]Image, error)
	GetImageAliases(ctx context.Context) ([]ImageAlias, error)
	CopyRemoteImage(ctx context.Context, remoteURL, alias, imageType, localAlias string) error
	// PublishImage turns a stopped instance into a local image and returns the
	// published image (fingerprint/type/architecture/properties). Issue #66.
	PublishImage(ctx context.Context, req ImagePublishRequest) (*Image, error)
	// SetImageAlias creates an alias or repoints an existing one. A duplicate
	// name without Replace returns ErrImageAliasExists. The bool reports
	// whether anything changed (issue #66).
	SetImageAlias(ctx context.Context, req ImageAliasRequest) (ImageAlias, bool, error)
	// DeleteImage deletes a local image by full fingerprint. The daemon
	// cascades any aliases pointing at it; callers surface what disappears.
	DeleteImage(ctx context.Context, fingerprint string) error
}

// ErrImageAliasExists is returned by ImageService.SetImageAlias when the alias
// already exists and the request did not ask to replace it (issue #66).
var ErrImageAliasExists = errors.New("image alias already exists")

// ClusterService defines operations for cluster discovery and member management.
type ClusterService interface {
	IsClustered(ctx context.Context) (bool, error)
	GetClusterMembers(ctx context.Context) ([]ClusterMember, error)
	GetClusterMember(ctx context.Context, name string) (*ClusterMember, error)
	// LocalMemberName reports the name of the cluster member this lxm process
	// is talking to (the daemon's Environment.ServerName), so host-scoped
	// features can decide "is this member the machine I am on?" without
	// guessing from os.Hostname(). It is empty when the provider is not
	// clustered.
	LocalMemberName(ctx context.Context) (string, error)
}

// ProjectService defines operations for multi-tenant project management.
type ProjectService interface {
	GetProjects(ctx context.Context) ([]string, error)
	ProjectExists(ctx context.Context, name string) (bool, error)
	CreateProject(ctx context.Context, name string, description string) error
}

// Driver combines all operational services under a unified provider handle.
type Driver interface {
	InstanceService
	NetworkService
	StorageService
	ImageService
	ClusterService
	ProjectService

	// Scope and Targeting
	//
	// UseTarget returns a driver scoped to one cluster member ("" clears the
	// target). A decorator implementing Driver MUST forward UseTarget and
	// LocalMemberName faithfully: the mount-placement validator resolves "this
	// machine's member" through UseTarget("").LocalMemberName, and a target
	// leak would make a remote member look local (issues #46/#51/#53).
	UseProject(project string) Driver
	UseTarget(targetNode string) Driver

	// Transport identity. IsLocalEndpoint reports whether the driver speaks to
	// the daemon over a host-local Unix socket (as opposed to a remote HTTPS
	// URL); TargetNode reports the UseTarget value ("" when untargeted). Host
	// execution features use both to decide whether a cluster member name
	// really is "the machine lxm runs on": on a remote or targeted endpoint it
	// is not.
	IsLocalEndpoint() bool
	TargetNode() string

	// GetServerInfo returns the daemon's own identity/version facts (issue
	// #73). Doctor uses it for provider-aware diagnostics; the request is
	// cheap and never mutates state.
	GetServerInfo(ctx context.Context) (*ServerInfo, error)
}
