package fleet

import (
	"context"
	"fmt"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/ports"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/common"
	"github.com/aiyor/lxm/internal/sockets"
)

// InstanceStatus contains high-level information about a container or virtual-machine instance.
type InstanceStatus struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Status       string   `json:"status"`
	StatusCode   int      `json:"status_code"`
	Architecture string   `json:"architecture"`
	Managed      bool     `json:"managed"`
	Groups       []string `json:"groups,omitempty"`
	Image        string   `json:"image"`
	IPs          []string `json:"ips,omitempty"`
	// Addresses is the structured address set behind IPs (issue #54): family,
	// address, prefix, interface and scope. IPs stays for existing text/JSON
	// consumers and is derived from this list.
	Addresses        []provider.InstanceAddress `json:"addresses,omitempty"`
	RecipeHashes     map[string]string          `json:"recipe_hashes,omitempty"`
	Snapshots        []string                   `json:"snapshots,omitempty"`
	Config           map[string]string          `json:"config,omitempty"`
	PublishedPorts   []ports.PublishedPort      `json:"published_ports,omitempty"`
	PublishedSockets []sockets.PublishedSocket  `json:"published_sockets,omitempty"`
}

// FleetInventory holds full inventory information about the fleet.
type FleetInventory struct {
	Instances []InstanceStatus `json:"instances"`
}

// GetInventory gathers full inventory from the instance service in a single round-trip.
func GetInventory(ctx context.Context, svc provider.Driver) (*FleetInventory, error) {
	instances, err := svc.ListInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing instances: %w", err)
	}

	inv := &FleetInventory{
		Instances: make([]InstanceStatus, 0, len(instances)),
	}

	for _, full := range instances {
		instType := string(full.Type)
		if instType == "" {
			instType = "container"
		}
		// Prefer expanded devices: list/status should show the effective proxy
		// set (local + profile-provided), with profile devices marked unmanaged.
		devices := full.ExpandedDevices
		if len(devices) == 0 {
			devices = full.Devices
		}
		status := InstanceStatus{
			Name:             full.Name,
			Type:             instType,
			Status:           full.Status,
			StatusCode:       full.StatusCode,
			Architecture:     full.Architecture,
			Config:           full.Config,
			RecipeHashes:     make(map[string]string),
			PublishedPorts:   ports.Published(devices),
			PublishedSockets: sockets.Published(devices),
		}

		if status.Config == nil {
			status.Config = make(map[string]string)
		}

		// Managed marker
		status.Managed = (status.Config["user.lxm.managed"] == "true")

		// Groups
		if grpStr := status.Config["user.lxm.groups"]; grpStr != "" {
			for g := range strings.SplitSeq(grpStr, ",") {
				if clean := strings.TrimSpace(g); clean != "" {
					status.Groups = append(status.Groups, clean)
				}
			}
		}

		// Image: report the same identity the plan reconciler compares against
		// (issue #33 finding 3). The manifest reference recorded at
		// create/recreate is authoritative when present; adopted instances
		// fall back to the os:release the daemon recorded, then to the base
		// image fingerprint.
		status.Image = status.Config["user.lxm.image"]
		if status.Image == "" {
			osName := status.Config["image.os"]
			release := status.Config["image.release"]
			switch {
			case osName != "" && release != "":
				status.Image = osName + ":" + release
			case osName != "":
				status.Image = osName
			}
		}
		if status.Image == "" {
			status.Image = status.Config["volatile.base_image"]
		}
		if status.Image == "" {
			status.Image = "unknown"
		}

		// Recipe hashes
		for k, v := range status.Config {
			if recipeName, ok := strings.CutPrefix(k, "user.lxm.recipe."); ok {
				if recipeName, ok = strings.CutSuffix(recipeName, ".hash"); ok {
					status.RecipeHashes[recipeName] = v
				}
			}
		}

		// Extract addresses from full.State if available. The structured list
		// preserves interface/scope/prefix/IPv6 for the result envelope
		// (issue #54); IPs is the legacy flat IPv4 view used by the text table.
		if full.State != nil && full.State.Network != nil {
			status.Addresses = common.ExtractAddresses(full.State.Network)
			for _, addr := range status.Addresses {
				if addr.Family == "inet" {
					status.IPs = append(status.IPs, addr.Address)
				}
			}
		}

		// Snapshots
		for _, snap := range full.Snapshots {
			status.Snapshots = append(status.Snapshots, snap.Name)
		}

		inv.Instances = append(inv.Instances, status)
	}

	return inv, nil
}

// FindOrphans finds managed instances that match the active selector
// but have no matching manifest in the targeted directory.
func FindOrphans(instances []InstanceStatus, targetConfigs []*config.Config, sel *Selector) []InstanceStatus {
	manifestNames := make(map[string]bool)
	for _, c := range targetConfigs {
		if sel == nil || sel.Matches(c.Name, c.Groups) {
			manifestNames[c.Name] = true
		}
	}

	var orphans []InstanceStatus
	for _, inst := range instances {
		if !inst.Managed {
			continue
		}
		if sel != nil && !sel.Matches(inst.Name, inst.Groups) {
			continue
		}
		if !manifestNames[inst.Name] {
			orphans = append(orphans, inst)
		}
	}
	return orphans
}
