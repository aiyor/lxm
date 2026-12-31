package plan

import (
	"fmt"
	"path"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// mountShadowPrefixes are container paths whose directory (or a descendant) is
// commonly replaced by a container-managed tmpfs during boot. When a bind mount
// is installed on one of these paths, the later tmpfs mount shadows it: the
// device remains configured and visible in /proc/mounts, but the path is gone
// inside the container (issue #63). Longest-first so /run/lock wins over /run.
var mountShadowPrefixes = []string{
	"/run/lock",
	"/var/run",
	"/var/lock",
	"/dev/shm",
	"/dev/pts",
	"/run",
	"/dev",
	"/proc",
	"/sys",
	"/tmp",
}

// mountShadowPrefix returns the most specific known tmpfs prefix containing
// cleanPath, or "" when the path is not under one.
func mountShadowPrefix(mountPath string) string {
	cleanPath := path.Clean(mountPath)
	for _, prefix := range mountShadowPrefixes {
		if cleanPath == prefix || strings.HasPrefix(cleanPath, prefix+"/") {
			return prefix
		}
	}
	return ""
}

// appendMountShadowWarnings adds the issue #63 advisory for mounts whose
// container path is under a directory the container's init commonly mounts as
// tmpfs. It is deliberately a warning: /tmp and several other prefixes can be
// legitimate in some images, but the failure mode (apply success + silently
// unreachable credential path) is severe enough that silence is wrong.
func appendMountShadowWarnings(p *Plan, manifest *config.Config) {
	if p == nil || manifest == nil || manifest.Status == "absent" || manifest.Type == "virtual-machine" {
		return
	}
	for i := range manifest.Mounts {
		mountPath := manifest.Mounts[i].Path
		if mountPath == "" {
			continue
		}
		cleanPath := path.Clean(mountPath)
		prefix := mountShadowPrefix(cleanPath)
		if prefix == "" {
			continue
		}
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"mount path %q of instance %q (mount %d) is at or under %q, which the container's init commonly mounts as tmpfs; the mount may be shadowed and unreachable; use a path outside container-managed tmpfs (for example /opt/secrets or /etc/lxm/secrets)",
			mountPath, manifest.Name, i, prefix))
	}
	// Container filesystem storage volumes (issue #72) are attached exactly like
	// bind mounts and are shadowed by the same init tmpfs: warn for their path.
	for i := range manifest.Disks {
		d := &manifest.Disks[i]
		if d.Status != "present" || d.Path == "" {
			continue
		}
		cleanPath := path.Clean(d.Path)
		prefix := mountShadowPrefix(cleanPath)
		if prefix == "" {
			continue
		}
		p.Warnings = append(p.Warnings, fmt.Sprintf(
			"disk %q path %q of instance %q (disk %d) is at or under %q, which the container's init commonly mounts as tmpfs; the disk may be shadowed and unreachable; use a path outside container-managed tmpfs (for example /opt/data or /var/lib/lxm)",
			d.Name, d.Path, manifest.Name, i, prefix))
	}
}
