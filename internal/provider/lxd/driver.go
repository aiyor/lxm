package lxd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	lxd_client "github.com/canonical/lxd/client"
	"github.com/canonical/lxd/shared/api"
	"github.com/gorilla/websocket"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/common"
)

type Driver struct {
	client  lxd_client.InstanceServer
	project string
	target  string
	// localEndpoint marks a host-local Unix-socket connection: only then may
	// the daemon's local member name mean "the machine lxm runs on".
	localEndpoint bool
}

var _ provider.Driver = (*Driver)(nil)

// NewDriver wraps an existing LXD InstanceServer as a provider.Driver.
func NewDriver(client lxd_client.InstanceServer) *Driver {
	if client != nil {
		client = client.UseProject("default")
	}
	return &Driver{
		client:  client,
		project: "default",
	}
}

// NewUnixDriver connects to a local LXD UNIX socket.
func NewUnixDriver(socket string) (*Driver, error) {
	if socket == "" {
		socket = os.Getenv("LXD_SOCKET")
	}
	if socket == "" {
		candidates := []string{
			"/var/snap/lxd/common/lxd/unix.socket",
			"/var/lib/lxd/unix.socket",
		}
		for _, c := range candidates {
			if _, err := os.Stat(c); err == nil {
				socket = c
				break
			}
		}
	}

	client, err := lxd_client.ConnectLXDUnix(socket, nil)
	if err != nil {
		return nil, err
	}
	driver := NewDriver(client)
	driver.localEndpoint = true
	return driver, nil
}

// NewRemoteDriver connects to a remote LXD HTTPS endpoint.
func NewRemoteDriver(url string, args *lxd_client.ConnectionArgs) (*Driver, error) {
	client, err := lxd_client.ConnectLXD(url, args)
	if err != nil {
		return nil, err
	}
	return NewDriver(client), nil
}

func (d *Driver) ProviderType() provider.ProviderType {
	return provider.ProviderTypeLXD
}

func (d *Driver) UseProject(project string) provider.Driver {
	if project == "" {
		project = "default"
	}
	return &Driver{
		client:        d.client.UseProject(project),
		project:       project,
		target:        d.target,
		localEndpoint: d.localEndpoint,
	}
}

func (d *Driver) UseTarget(targetNode string) provider.Driver {
	var client lxd_client.InstanceServer
	if d.client != nil {
		client = d.client.UseTarget(targetNode)
	}
	return &Driver{
		client:        client,
		project:       d.project,
		target:        targetNode,
		localEndpoint: d.localEndpoint,
	}
}

// IsLocalEndpoint reports whether this driver speaks to the daemon over a
// host-local Unix socket (see provider.Driver).
func (d *Driver) IsLocalEndpoint() bool { return d.localEndpoint }

// TargetNode reports the UseTarget value ("" when untargeted).
func (d *Driver) TargetNode() string { return d.target }

func (d *Driver) clusterClient() lxd_client.InstanceServer {
	if d.target != "" {
		return d.client.UseTarget("")
	}
	return d.client
}

func (d *Driver) GetInstance(ctx context.Context, name string) (*provider.Instance, string, error) {
	inst, etag, err := d.client.GetInstance(name)
	if err != nil {
		return nil, "", err
	}
	return toProviderInstance(inst, etag), etag, nil
}

func (d *Driver) ListInstances(ctx context.Context) ([]provider.Instance, error) {
	fullInstances, err := d.client.GetInstancesFull(lxd_client.GetInstancesFullArgs{InstanceType: api.InstanceTypeAny})
	if err != nil {
		return nil, err
	}
	result := make([]provider.Instance, len(fullInstances))
	for i, inst := range fullInstances {
		result[i] = *toProviderInstanceFull(&inst)
	}
	return result, nil
}

func (d *Driver) CreateInstance(ctx context.Context, req provider.InstanceCreateRequest) error {
	lxdReq := toLXDInstancePost(req, d.HasExtension("instance_boot_mode"))
	op, err := d.client.CreateInstance(lxdReq)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) UpdateInstance(ctx context.Context, name string, req provider.InstanceUpdateRequest, etag string) error {
	cfg := req.Config
	if !d.HasExtension("instance_boot_mode") {
		cfg = common.TranslateBootModeToDaemon(req.Type, req.Config)
	}
	lxdPut := api.InstancePut{
		Config:      cfg,
		Devices:     req.Devices,
		Profiles:    req.Profiles,
		Description: req.Description,
	}
	op, err := d.client.UpdateInstance(name, lxdPut, etag)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) DeleteInstance(ctx context.Context, name string) error {
	op, err := d.client.DeleteInstance(name, false)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) UpdateInstanceState(ctx context.Context, name string, action string, force bool) error {
	op, err := d.client.UpdateInstanceState(name, api.InstanceStatePut{Action: action, Force: force, Timeout: -1}, "")
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) RebuildInstance(ctx context.Context, name string, req provider.InstanceRebuildRequest) error {
	op, err := d.client.RebuildInstance(name, api.InstanceRebuildPost{
		Source: api.InstanceSource{
			Type:        api.SourceType(req.Source.Type),
			Alias:       req.Source.Alias,
			Fingerprint: req.Source.Fingerprint,
			Server:      req.Source.Server,
			Protocol:    req.Source.Protocol,
			Secret:      req.Source.Secret,
		},
	})
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) CreateInstanceSnapshot(ctx context.Context, name string, snapName string, stateful bool) error {
	op, err := d.client.CreateInstanceSnapshot(name, api.InstanceSnapshotsPost{
		Name:     snapName,
		Stateful: stateful,
	})
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) DeleteInstanceSnapshot(ctx context.Context, name string, snapName string) error {
	op, err := d.client.DeleteInstanceSnapshot(name, snapName, "")
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) GetInstanceSnapshots(ctx context.Context, name string) ([]provider.Snapshot, error) {
	snaps, err := d.client.GetInstanceSnapshots(name)
	if err != nil {
		return nil, err
	}
	result := make([]provider.Snapshot, len(snaps))
	for i, s := range snaps {
		result[i] = provider.Snapshot{
			Name:      s.Name,
			CreatedAt: s.CreatedAt,
			Stateful:  s.Stateful,
		}
	}
	return result, nil
}

func (d *Driver) RestoreInstanceSnapshot(ctx context.Context, name string, snapName string) error {
	op, err := d.client.UpdateInstance(name, api.InstancePut{Restore: snapName}, "")
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) GetNetworks(ctx context.Context) ([]provider.Network, error) {
	nets, err := d.clusterClient().GetNetworks()
	if err != nil {
		return nil, err
	}
	result := make([]provider.Network, len(nets))
	for i, n := range nets {
		result[i] = provider.Network{
			Name:        n.Name,
			Type:        n.Type,
			Description: n.Description,
			Config:      n.Config,
			Managed:     n.Managed,
			Status:      n.Status,
			Locations:   n.Locations,
		}
	}
	return result, nil
}

func (d *Driver) GetNetwork(ctx context.Context, name string) (*provider.Network, string, error) {
	n, etag, err := d.clusterClient().GetNetwork(name)
	if err != nil {
		return nil, "", err
	}
	return &provider.Network{
		Name:        n.Name,
		Type:        n.Type,
		Description: n.Description,
		Config:      n.Config,
		Managed:     n.Managed,
		Status:      n.Status,
		Locations:   n.Locations,
		UsedBy:      n.UsedBy,
		ETag:        etag,
	}, etag, nil
}

func (d *Driver) CreateNetwork(ctx context.Context, net provider.NetworkCreateRequest) error {
	clustered, err := d.IsClustered(ctx)
	if err != nil {
		return fmt.Errorf("failed to check cluster state before creating network %q: %w", net.Name, err)
	}
	if clustered && net.Type != "ovn" {
		// Phase 1: stage a pending definition on every member with only the
		// member-specific config subset (issue #20, NETWORK-SPEC §8.6).
		if err := d.stageNetworkOnMembers(ctx, net); err != nil {
			return err
		}
	}

	// Phase 2 (clustered) / the only phase (single node or OVN): one
	// targetless create commits the FULL config. On a cluster this finalizes
	// the pending definitions staged above; the cluster-wide keys, including
	// user.* keys, are only legal here (NETWORK-SPEC §8.6).
	post := api.NetworksPost{
		NetworkPut: api.NetworkPut{
			Description: net.Description,
			Config:      net.Config,
		},
		Name: net.Name,
		Type: net.Type,
	}
	err = d.clusterClient().CreateNetwork(post)
	if err != nil {
		return err
	}

	// Poll until network transitions from Pending to Created/active state
	timeout := 15 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if remaining := time.Until(dl); remaining > 0 && remaining < timeout {
			timeout = remaining
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		n, _, getErr := d.clusterClient().GetNetwork(net.Name)
		if getErr == nil && n != nil && n.Status != "" && n.Status != "Pending" && (n.Status == "Created" || n.Managed) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	n, _, getErr := d.clusterClient().GetNetwork(net.Name)
	if getErr != nil {
		return fmt.Errorf("failed to verify network %q creation: %w", net.Name, getErr)
	}
	if n == nil || n.Status == "Pending" || n.Status == "" {
		status := "<nil>"
		if n != nil {
			status = n.Status
		}
		return fmt.Errorf("network %q not ready after creation (status: %q, OVN chassis or uplink may be unresponsive)", net.Name, status)
	}
	return nil
}

// stageNetworkOnMembers creates the network in its pending state on each
// cluster member before the targetless commit finalizes it (issue #20, issue
// #23, NETWORK-SPEC §8.6). The staged request carries only the member-specific
// config subset; for today's lxm vswitch fields that subset is EMPTY, so the
// request holds back every cluster-wide key and every user.* key, which LXD
// would reject with `Config key "..." may not be used as member-specific key`.
//
// Every member is attempted unconditionally: a member-targeted create is the
// only per-member operation that distinguishes "this member already has the
// definition" from "another member has it". Do not probe with GetNetwork first:
// on a cluster it is cluster-scoped and succeeds for a network staged on any
// other member, which made the staging loop skip every member after the first
// (issue #42).
func (d *Driver) stageNetworkOnMembers(ctx context.Context, net provider.NetworkCreateRequest) error {
	members, err := d.GetClusterMembers(ctx)
	if err != nil {
		return fmt.Errorf("failed to list cluster members for network %q staging: %w", net.Name, err)
	}
	memberConfig, _ := provider.SplitStagedNetworkConfig(net)
	// A member-targeted create must not carry the description: Incus 6.16+
	// rejects it with "The network description cannot be set for a specific
	// member" (the field is cluster-wide, only legal in the targetless commit).
	post := api.NetworksPost{
		NetworkPut: api.NetworkPut{
			Config: memberConfig,
		},
		Name: net.Name,
		Type: net.Type,
	}
	for _, m := range members {
		if err := stageNetworkOnMember(d.client.UseTarget(m.ServerName), post); err != nil {
			return fmt.Errorf("failed to stage network %q on cluster member %q: %w", net.Name, m.ServerName, err)
		}
	}
	return nil
}

// stageNetworkOnMember stages the network on a single member.
//
// A member-targeted create that fails because this member already has the
// definition (retry, concurrent apply) is success for staging. LXD maps the
// per-member duplicate to HTTP 400 Bad Request; the wording is "...already
// defined on member %q" since 5.0.1 and "...already defined on node %q" in
// 5.0.0, so match on the status plus the stable "already defined on " part.
// There is no other reliable way to observe per-member staging through the
// cluster API (issue #42).
func stageNetworkOnMember(client lxd_client.InstanceServer, post api.NetworksPost) error {
	err := client.CreateNetwork(post)
	if err == nil {
		return nil
	}
	if api.StatusErrorCheck(err, http.StatusBadRequest) && strings.Contains(err.Error(), "already defined on ") {
		return nil
	}
	return err
}

func (d *Driver) UpdateNetwork(ctx context.Context, name string, net provider.NetworkUpdateRequest, etag string) error {
	return d.clusterClient().UpdateNetwork(name, api.NetworkPut{
		Description: net.Description,
		Config:      net.Config,
	}, etag)
}

func (d *Driver) DeleteNetwork(ctx context.Context, name string) error {
	return d.clusterClient().DeleteNetwork(name)
}

func (d *Driver) GetNetworkACLs(ctx context.Context) ([]provider.NetworkACL, error) {
	acls, err := d.clusterClient().GetNetworkACLs()
	if err != nil {
		return nil, err
	}
	result := make([]provider.NetworkACL, len(acls))
	for i, a := range acls {
		result[i] = toProviderNetworkACL(&a, "")
	}
	return result, nil
}

func (d *Driver) GetNetworkACL(ctx context.Context, name string) (*provider.NetworkACL, string, error) {
	acl, etag, err := d.clusterClient().GetNetworkACL(name)
	if err != nil {
		return nil, "", err
	}
	res := toProviderNetworkACL(acl, etag)
	return &res, etag, nil
}

func (d *Driver) CreateNetworkACL(ctx context.Context, acl provider.NetworkACLCreateRequest) error {
	return d.clusterClient().CreateNetworkACL(api.NetworkACLsPost{
		NetworkACLPost: api.NetworkACLPost{
			Name: acl.Name,
		},
		NetworkACLPut: api.NetworkACLPut{
			Description: acl.Description,
			Egress:      toLXDRules(acl.Egress),
			Ingress:     toLXDRules(acl.Ingress),
			Config:      acl.Config,
		},
	})
}

func (d *Driver) UpdateNetworkACL(ctx context.Context, name string, acl provider.NetworkACLUpdateRequest, etag string) error {
	return d.clusterClient().UpdateNetworkACL(name, api.NetworkACLPut{
		Description: acl.Description,
		Egress:      toLXDRules(acl.Egress),
		Ingress:     toLXDRules(acl.Ingress),
		Config:      acl.Config,
	}, etag)
}

func (d *Driver) DeleteNetworkACL(ctx context.Context, name string) error {
	return d.clusterClient().DeleteNetworkACL(name)
}

func (d *Driver) GetStoragePoolNames(ctx context.Context) ([]string, error) {
	return d.client.GetStoragePoolNames()
}

func (d *Driver) GetStoragePoolVolume(ctx context.Context, pool, volType, name string) (*provider.StorageVolume, string, error) {
	v, etag, err := d.client.GetStoragePoolVolume(pool, volType, name)
	if err != nil {
		return nil, "", err
	}
	return &provider.StorageVolume{
		Name:        v.Name,
		Type:        v.Type,
		ContentType: v.ContentType,
		Description: v.Description,
		Pool:        pool,
		Config:      v.Config,
		Location:    v.Location,
		UsedBy:      v.UsedBy,
		ETag:        etag,
	}, etag, nil
}

func (d *Driver) GetStoragePoolVolumes(ctx context.Context, pool string) ([]provider.StorageVolume, error) {
	vols, err := d.client.GetStoragePoolVolumes(pool)
	if err != nil {
		return nil, err
	}
	result := make([]provider.StorageVolume, len(vols))
	for i, v := range vols {
		result[i] = provider.StorageVolume{
			Name:        v.Name,
			Type:        v.Type,
			ContentType: v.ContentType,
			Description: v.Description,
			Pool:        pool,
			Config:      v.Config,
			Location:    v.Location,
			UsedBy:      v.UsedBy,
		}
	}
	return result, nil
}

func (d *Driver) CreateStoragePoolVolume(ctx context.Context, pool string, vol provider.StorageVolumeCreateRequest) error {
	op, err := d.client.CreateStoragePoolVolume(pool, api.StorageVolumesPost{
		Name:        vol.Name,
		Type:        vol.Type,
		ContentType: vol.ContentType,
		StorageVolumePut: api.StorageVolumePut{
			Description: vol.Description,
			Config:      vol.Config,
		},
	})
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) UpdateStoragePoolVolume(ctx context.Context, pool, volType, name string, vol provider.StorageVolumeUpdateRequest, etag string) error {
	op, err := d.client.UpdateStoragePoolVolume(pool, volType, name, api.StorageVolumePut{
		Description: vol.Description,
		Config:      vol.Config,
	}, etag)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) DeleteStoragePoolVolume(ctx context.Context, pool, volType, name string) error {
	op, err := d.client.DeleteStoragePoolVolume(pool, volType, name)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) GetImages(ctx context.Context) ([]provider.Image, error) {
	images, err := d.client.GetImages()
	if err != nil {
		return nil, err
	}
	result := make([]provider.Image, len(images))
	for i, img := range images {
		aliases := make([]provider.ImageAlias, len(img.Aliases))
		for j, a := range img.Aliases {
			aliases[j] = provider.ImageAlias{
				Name:        a.Name,
				Description: a.Description,
				Target:      img.Fingerprint,
			}
		}
		result[i] = provider.Image{
			Fingerprint:  img.Fingerprint,
			Type:         provider.InstanceType(img.Type),
			Architecture: img.Architecture,
			Properties:   img.Properties,
			Aliases:      aliases,
		}
	}
	return result, nil
}

func (d *Driver) GetImageAliases(ctx context.Context) ([]provider.ImageAlias, error) {
	aliases, err := d.client.GetImageAliases()
	if err != nil {
		return nil, err
	}
	result := make([]provider.ImageAlias, len(aliases))
	for i, a := range aliases {
		result[i] = provider.ImageAlias{
			Name:        a.Name,
			Description: a.Description,
			Target:      a.Target,
		}
	}
	return result, nil
}

func (d *Driver) CopyRemoteImage(ctx context.Context, remoteURL, alias, imageType, localAlias string) error {
	op, err := d.client.CreateImage(api.ImagesPost{
		Source: &api.ImagesPostSource{
			ImageSource: api.ImageSource{
				Protocol:  "simplestreams",
				Server:    remoteURL,
				Alias:     alias,
				ImageType: imageType,
			},
			Mode: "pull",
			Type: api.SourceTypeImage,
		},
		Aliases: []api.ImageAlias{{Name: localAlias}},
	}, nil)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

// WriteInstanceFile writes a file, directory or symlink with explicit options
// (issue #67). LXD can apply mode/uid/gid to an existing file when the
// instances_files_modify_permissions extension is present (5.21+).
func (d *Driver) WriteInstanceFile(ctx context.Context, name string, path string, content io.Reader, opts provider.InstanceFileWriteOptions) error {
	var readSeeker io.ReadSeeker
	if rs, ok := content.(io.ReadSeeker); ok {
		readSeeker = rs
	} else if content != nil {
		b, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		readSeeker = bytes.NewReader(b)
	}

	fileType := opts.Type
	if fileType == "" {
		fileType = "file"
	}
	mode := opts.Mode
	if mode < 0 {
		if fileType == "directory" {
			mode = 0o755
		} else {
			mode = 0o644
		}
	}
	uid, gid := opts.UID, opts.GID
	if uid < 0 {
		uid = 0
	}
	if gid < 0 {
		gid = 0
	}
	args := lxd_client.InstanceFileArgs{
		Content:   readSeeker,
		UID:       uid,
		GID:       gid,
		Mode:      mode,
		Type:      fileType,
		WriteMode: "overwrite",
	}
	if opts.ModifyExisting {
		args.UIDModifyExisting = true
		args.GIDModifyExisting = true
		args.ModeModifyExisting = true
	}
	return d.client.CreateInstanceFile(name, path, args)
}

// PublishImage turns a stopped instance into a local image (issue #66). The
// alias is deliberately not part of the request: LXD creates the image before
// inserting aliases, so a collision would otherwise leave an orphan image and
// possibly replace the previous golden image.
func (d *Driver) PublishImage(ctx context.Context, req provider.ImagePublishRequest) (*provider.Image, error) {
	post := api.ImagesPost{
		Source: &api.ImagesPostSource{
			Type: api.SourceType("instance"),
			Name: req.Instance,
		},
		CompressionAlgorithm: req.Compression,
	}
	if len(req.Properties) > 0 {
		post.ImagePut = api.ImagePut{Properties: req.Properties}
	}
	op, err := d.client.CreateImage(post, nil)
	if err != nil {
		return nil, err
	}
	waitErr := common.WaitOpContext(ctx, op)
	// Metadata (including the produced fingerprint) is only populated once the
	// operation has settled, so read it after the wait — on success and on the
	// duplicate-image failure path alike.
	var metadata map[string]any
	if op != nil {
		metadata = op.Get().Metadata
	}
	fingerprint, _ := metadata["fingerprint"].(string)
	if waitErr != nil && fingerprint != "" {
		// The daemon can refuse to create an image that already exists (for
		// example a second publish of an unchanged instance). The operation
		// metadata still names the fingerprint: when that image is readable,
		// treat the publish as the idempotent success it is (the command layer
		// reports changed=false because the fingerprint was already present).
		if img, _, getErr := d.client.GetImage(fingerprint); getErr == nil && img != nil {
			return &provider.Image{
				Fingerprint:  img.Fingerprint,
				Type:         provider.InstanceType(img.Type),
				Architecture: img.Architecture,
				Properties:   img.Properties,
			}, nil
		}
		return nil, waitErr
	}
	if waitErr != nil {
		return nil, waitErr
	}
	if fingerprint == "" {
		return nil, fmt.Errorf("publish succeeded but the daemon returned no image fingerprint")
	}
	img, _, err := d.client.GetImage(fingerprint)
	if err != nil {
		return nil, fmt.Errorf("published image %s could not be read back: %w", fingerprint, err)
	}
	return &provider.Image{
		Fingerprint:  img.Fingerprint,
		Type:         provider.InstanceType(img.Type),
		Architecture: img.Architecture,
		Properties:   img.Properties,
	}, nil
}

// SetImageAlias creates or repoints an image alias (issue #66). The update is a
// single ETag-checked write; an existing alias is preserved unless Replace is
// set.
func (d *Driver) SetImageAlias(ctx context.Context, req provider.ImageAliasRequest) (provider.ImageAlias, bool, error) {
	existing, etag, err := d.client.GetImageAlias(req.Name)
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return provider.ImageAlias{}, false, err
		}
		aliasType := req.Type
		if aliasType == "" {
			aliasType = string(provider.InstanceTypeContainer)
		}
		if err := d.client.CreateImageAlias(api.ImageAliasesPost{
			ImageAliasesEntry: api.ImageAliasesEntry{
				Name:        req.Name,
				Description: req.Description,
				Type:        aliasType,
				Target:      req.Target,
			},
		}); err != nil {
			return provider.ImageAlias{}, false, err
		}
		return provider.ImageAlias{Name: req.Name, Description: req.Description, Target: req.Target}, true, nil
	}
	if !req.Replace {
		return provider.ImageAlias{}, false, provider.ErrImageAliasExists
	}
	if existing.Target == req.Target && existing.Description == req.Description {
		return provider.ImageAlias{Name: req.Name, Description: existing.Description, Target: existing.Target}, false, nil
	}
	if err := d.client.UpdateImageAlias(req.Name, api.ImageAliasesEntryPut{
		Description: req.Description,
		Target:      req.Target,
	}, etag); err != nil {
		return provider.ImageAlias{}, false, err
	}
	return provider.ImageAlias{Name: req.Name, Description: req.Description, Target: req.Target}, true, nil
}

// DeleteImage deletes a local image by fingerprint (issue #66). The daemon
// cascades aliases pointing at it, which the command layer reports.
func (d *Driver) DeleteImage(ctx context.Context, fingerprint string) error {
	op, err := d.client.DeleteImage(fingerprint)
	if err != nil {
		return err
	}
	return common.WaitOpContext(ctx, op)
}

func (d *Driver) IsClustered(ctx context.Context) (bool, error) {
	server, _, err := d.client.GetServer()
	if err != nil {
		return false, err
	}
	return server.Environment.ServerClustered, nil
}

// LocalMemberName reports the local cluster member name from the daemon's
// server environment (Environment.ServerName), which is authoritative for "is
// this member the machine lxm runs on?". It is empty when the provider is not
// clustered.
func (d *Driver) LocalMemberName(ctx context.Context) (string, error) {
	server, _, err := d.client.GetServer()
	if err != nil {
		return "", err
	}
	if !server.Environment.ServerClustered {
		return "", nil
	}
	return server.Environment.ServerName, nil
}

func (d *Driver) GetClusterMembers(ctx context.Context) ([]provider.ClusterMember, error) {
	members, err := d.client.GetClusterMembers()
	if err != nil {
		return nil, err
	}
	result := make([]provider.ClusterMember, len(members))
	for i, m := range members {
		result[i] = provider.ClusterMember{
			ServerName:   m.ServerName,
			URL:          m.URL,
			Database:     m.Database,
			Status:       provider.ClusterMemberStatus(m.Status),
			Message:      m.Message,
			Architecture: m.Architecture,
			Roles:        m.Roles,
		}
	}
	return result, nil
}

func (d *Driver) GetClusterMember(ctx context.Context, name string) (*provider.ClusterMember, error) {
	m, _, err := d.client.GetClusterMember(name)
	if err != nil {
		return nil, err
	}
	return &provider.ClusterMember{
		ServerName:   m.ServerName,
		URL:          m.URL,
		Database:     m.Database,
		Status:       provider.ClusterMemberStatus(m.Status),
		Message:      m.Message,
		Architecture: m.Architecture,
		Roles:        m.Roles,
	}, nil
}

func (d *Driver) GetProjects(ctx context.Context) ([]string, error) {
	return d.client.GetProjectNames()
}

func (d *Driver) ProjectExists(ctx context.Context, name string) (bool, error) {
	projects, err := d.client.GetProjectNames()
	if err != nil {
		return false, err
	}
	return slices.Contains(projects, name), nil
}

func (d *Driver) CreateProject(ctx context.Context, name string, description string) error {
	return d.client.CreateProject(api.ProjectsPost{
		Name: name,
		ProjectPut: api.ProjectPut{
			Description: description,
		},
	})
}

func (d *Driver) HasExtension(name string) bool {
	if d.client == nil {
		return false
	}
	return d.client.HasExtension(name)
}

func (d *Driver) ClassifyError(err error, intent string) (int, bool) {
	return common.ClassifyError(err, intent)
}

func (d *Driver) ResolveUID(ctx context.Context, name string, username string) (uint32, error) {
	return common.ResolveUID(ctx, d.ExecInstance, name, username)
}

func (d *Driver) ResolveUserEnv(ctx context.Context, name string, username string) (*provider.UserEnv, error) {
	return common.ResolveUserEnv(ctx, d.ExecInstance, name, username)
}

func (d *Driver) ExecInstance(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
	return d.execInstance(ctx, name, cmd, uid, env, nil)
}

// ExecInstanceWithInput runs a command with streamed stdin (issue #68). Script
// bodies are delivered here instead of in argv: the command line is then tiny
// (no MAX_ARG_STRLEN ceiling) and script contents never appear in the guest's
// /proc/<pid>/cmdline.
func (d *Driver) ExecInstanceWithInput(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string, stdin io.Reader) (provider.ExecResult, error) {
	return d.execInstance(ctx, name, cmd, uid, env, stdin)
}

func (d *Driver) execInstance(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string, stdin io.Reader) (provider.ExecResult, error) {
	var stdout, stderr bytes.Buffer

	execReq := api.InstanceExecPost{
		Command:     cmd,
		WaitForWS:   true,
		Interactive: false,
		User:        uid,
		Environment: env,
	}

	var stdinPipe io.ReadCloser
	if stdin != nil {
		stdinPipe = io.NopCloser(stdin)
	} else {
		stdinPipe = io.NopCloser(bytes.NewReader(nil))
	}

	execArgs := &lxd_client.InstanceExecArgs{
		Stdin:  stdinPipe,
		Stdout: &stdout,
		Stderr: &stderr,
	}

	op, err := d.client.ExecInstance(name, execReq, execArgs)
	if err != nil {
		return provider.ExecResult{ExitCode: -1}, err
	}
	waitErr := common.WaitOpContext(ctx, op)
	var metadata map[string]any
	if op != nil {
		metadata = op.Get().Metadata
	}
	exitCode, finalErr := common.ExtractExecExitCode(metadata, waitErr)
	return provider.ExecResult{
		ExitCode: exitCode,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}, finalErr
}

func (d *Driver) InteractiveExecInstance(ctx context.Context, name string, cmd []string, uid uint32, env map[string]string) error {
	return common.RunInteractiveTerminal(func(width, height int, controlChan <-chan common.ControlMessage) error {
		execReq := api.InstanceExecPost{
			Command:     cmd,
			WaitForWS:   true,
			Interactive: true,
			Width:       width,
			Height:      height,
			User:        uid,
			Environment: env,
		}

		execArgs := &lxd_client.InstanceExecArgs{
			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,
			Control: func(conn *websocket.Conn) {
				for msg := range controlChan {
					_ = conn.WriteJSON(api.InstanceExecControl{
						Command: msg.Command,
						Args:    msg.Args,
					})
				}
			},
		}

		op, err := d.client.ExecInstance(name, execReq, execArgs)
		if err != nil {
			return fmt.Errorf("starting interactive exec: %w", err)
		}

		return op.Wait()
	})
}

func (d *Driver) CreateInstanceFile(ctx context.Context, name string, path string, content io.Reader, mode int, uid, gid int64) error {
	var readSeeker io.ReadSeeker
	if rs, ok := content.(io.ReadSeeker); ok {
		readSeeker = rs
	} else if content != nil {
		b, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		readSeeker = bytes.NewReader(b)
	}

	args := lxd_client.InstanceFileArgs{
		Content:   readSeeker,
		UID:       uid,
		GID:       gid,
		Mode:      mode,
		Type:      "file",
		WriteMode: "overwrite",
	}
	return d.client.CreateInstanceFile(name, path, args)
}

func (d *Driver) DeleteInstanceFile(ctx context.Context, name string, path string) error {
	return d.client.DeleteInstanceFile(name, path)
}

// ReadInstanceFile opens a guest file for reading through the provider file API
// (issue #67). The caller owns the returned ReadCloser.
func (d *Driver) ReadInstanceFile(ctx context.Context, name string, path string) (io.ReadCloser, provider.FileInfo, error) {
	content, resp, err := d.client.GetInstanceFile(name, path)
	if err != nil {
		return nil, provider.FileInfo{}, err
	}
	info := provider.FileInfo{}
	if resp != nil {
		info = provider.FileInfo{
			//nolint:gosec // G115: the provider file API reports trusted permission bits (bounded to 0777)
			Mode: os.FileMode(resp.Mode),
			UID:  resp.UID,
			GID:  resp.GID,
			Type: resp.Type,
		}
	}
	return content, info, nil
}

// GetServerInfo returns the daemon's own version/kernel identity facts
// (issue #73). Values are read from the server environment and may be empty on
// daemons that predate the corresponding API fields.
func (d *Driver) GetServerInfo(ctx context.Context) (*provider.ServerInfo, error) {
	server, _, err := d.client.GetServer()
	if err != nil {
		return nil, err
	}
	env := server.Environment
	return &provider.ServerInfo{
		Provider:      provider.ProviderTypeLXD,
		ServerVersion: env.ServerVersion,
		Kernel:        env.Kernel,
		KernelVersion: env.KernelVersion,
		Driver:        env.Driver,
		ServerName:    env.ServerName,
		Clustered:     env.ServerClustered,
	}, nil
}

func (d *Driver) GetIP(ctx context.Context, name string) (string, error) {
	state, _, err := d.client.GetInstanceState(name)
	if err != nil {
		return "", err
	}
	pState := toProviderInstanceState(state)
	if pState != nil {
		return common.ExtractIPv4(pState.Network)
	}
	return "", fmt.Errorf("no state available for %q", name)
}

// GetInstanceAddresses returns the instance's current network addresses with
// interface, family, prefix length and scope (issue #54).
func (d *Driver) GetInstanceAddresses(ctx context.Context, name string) ([]provider.InstanceAddress, error) {
	state, _, err := d.client.GetInstanceState(name)
	if err != nil {
		return nil, err
	}
	pState := toProviderInstanceState(state)
	if pState == nil {
		return nil, fmt.Errorf("no state available for %q", name)
	}
	return common.ExtractAddresses(pState.Network), nil
}

// ============================================================================
// Helpers & Mapping Functions
// ============================================================================

func toProviderInstance(inst *api.Instance, etag string) *provider.Instance {
	if inst == nil {
		return nil
	}
	cfg := inst.Config
	if inst.Type == string(api.InstanceTypeVM) {
		cfg = common.TranslateDaemonToBootMode(provider.InstanceTypeVM, cfg)
	}

	return &provider.Instance{
		Name:            inst.Name,
		Type:            provider.InstanceType(inst.Type),
		Status:          inst.Status,
		StatusCode:      int(inst.StatusCode),
		Architecture:    inst.Architecture,
		Location:        inst.Location,
		Description:     inst.Description,
		Config:          cfg,
		ExpandedConfig:  inst.ExpandedConfig,
		Devices:         inst.Devices,
		ExpandedDevices: inst.ExpandedDevices,
		Profiles:        inst.Profiles,
		Ephemeral:       inst.Ephemeral,
		ETag:            etag,
		CreatedAt:       inst.CreatedAt,
		LastUsedAt:      inst.LastUsedAt,
	}
}

func toProviderInstanceFull(inst *api.InstanceFull) *provider.Instance {
	if inst == nil {
		return nil
	}
	pInst := toProviderInstance(&inst.Instance, "")
	if inst.State != nil {
		pInst.State = toProviderInstanceState(inst.State)
	}
	if len(inst.Snapshots) > 0 {
		pInst.HasSnapshots = true
		snaps := make([]provider.Snapshot, len(inst.Snapshots))
		for i, s := range inst.Snapshots {
			snaps[i] = provider.Snapshot{
				Name:      s.Name,
				CreatedAt: s.CreatedAt,
				Stateful:  s.Stateful,
			}
		}
		pInst.Snapshots = snaps
	}
	return pInst
}

func toProviderInstanceState(state *api.InstanceState) *provider.InstanceState {
	if state == nil {
		return nil
	}
	netMap := make(map[string]provider.InstanceStateNetwork, len(state.Network))
	for name, net := range state.Network {
		addrs := make([]provider.InstanceStateNetworkAddress, len(net.Addresses))
		for j, addr := range net.Addresses {
			addrs[j] = provider.InstanceStateNetworkAddress{
				Family:  addr.Family,
				Address: addr.Address,
				Netmask: addr.Netmask,
				Scope:   addr.Scope,
			}
		}
		netMap[name] = provider.InstanceStateNetwork{
			Addresses: addrs,
			Counters: provider.InstanceStateNetworkCounters{
				BytesReceived:   net.Counters.BytesReceived,
				BytesSent:       net.Counters.BytesSent,
				PacketsReceived: net.Counters.PacketsReceived,
				PacketsSent:     net.Counters.PacketsSent,
			},
			Hwaddr:   net.Hwaddr,
			Mtu:      net.Mtu,
			State:    net.State,
			Type:     net.Type,
			HostName: net.HostName,
		}
	}

	return &provider.InstanceState{
		Status:     state.Status,
		StatusCode: int(state.StatusCode),
		Pid:        state.Pid,
		Processes:  state.Processes,
		Network:    netMap,
	}
}

func toProviderNetworkACL(acl *api.NetworkACL, etag string) provider.NetworkACL {
	if acl == nil {
		return provider.NetworkACL{}
	}
	egress := make([]provider.NetworkACLRule, len(acl.Egress))
	for i, r := range acl.Egress {
		egress[i] = provider.NetworkACLRule{
			Action:          r.Action,
			Source:          r.Source,
			Destination:     r.Destination,
			Protocol:        r.Protocol,
			SourcePort:      r.SourcePort,
			DestinationPort: r.DestinationPort,
			ICMPType:        r.ICMPType,
			ICMPCode:        r.ICMPCode,
			State:           r.State,
			Description:     r.Description,
		}
	}
	ingress := make([]provider.NetworkACLRule, len(acl.Ingress))
	for i, r := range acl.Ingress {
		ingress[i] = provider.NetworkACLRule{
			Action:          r.Action,
			Source:          r.Source,
			Destination:     r.Destination,
			Protocol:        r.Protocol,
			SourcePort:      r.SourcePort,
			DestinationPort: r.DestinationPort,
			ICMPType:        r.ICMPType,
			ICMPCode:        r.ICMPCode,
			State:           r.State,
			Description:     r.Description,
		}
	}
	return provider.NetworkACL{
		Name:        acl.Name,
		Description: acl.Description,
		Egress:      egress,
		Ingress:     ingress,
		Config:      acl.Config,
		ETag:        etag,
	}
}

func toLXDRules(rules []provider.NetworkACLRule) []api.NetworkACLRule {
	result := make([]api.NetworkACLRule, len(rules))
	for i, r := range rules {
		result[i] = api.NetworkACLRule{
			Action:          r.Action,
			Source:          r.Source,
			Destination:     r.Destination,
			Protocol:        r.Protocol,
			SourcePort:      r.SourcePort,
			DestinationPort: r.DestinationPort,
			ICMPType:        r.ICMPType,
			ICMPCode:        r.ICMPCode,
			State:           r.State,
			Description:     r.Description,
		}
	}
	return result
}

func toLXDInstancePost(req provider.InstanceCreateRequest, hasBootModeExtension bool) api.InstancesPost {
	cfg := req.Config
	if !hasBootModeExtension {
		cfg = common.TranslateBootModeToDaemon(req.Type, req.Config)
	}

	return api.InstancesPost{
		Name: req.Name,
		Type: api.InstanceType(req.Type),
		Source: api.InstanceSource{
			Type:        api.SourceType(req.Source.Type),
			Alias:       req.Source.Alias,
			Fingerprint: req.Source.Fingerprint,
			Server:      req.Source.Server,
			Protocol:    req.Source.Protocol,
			Secret:      req.Source.Secret,
		},
		InstancePut: api.InstancePut{
			Description: req.Description,
			Config:      cfg,
			Devices:     req.Devices,
			Profiles:    req.Profiles,
			Ephemeral:   req.Ephemeral,
		},
	}
}
