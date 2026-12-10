package ovs

import (
	"github.com/aiyor/lxm/internal/hostexec"
)

// The raw-OVS provider shares the fleet host transport with the host-routes
// provider. The types below are thin aliases so every existing OVS call site
// and test keeps working unchanged while there is exactly one transport
// implementation (OVS-SPEC §8, ROUTES-SPEC §3).

// LocalHost is the reserved host key for the machine lxm runs on. An OVS
// bridge whose ovs.hosts member is empty also resolves to the local host
// (OVS-SPEC §8).
const LocalHost = hostexec.LocalHost

// Runner executes one program with arguments on an OVS host. host is a key in
// ovs.hosts (or the merged fleet hosts: view); the empty string and "local"
// both mean the local machine, and an ssh:// target is executed over ssh with
// BatchMode (never prompting).
type Runner = hostexec.Runner

// NewRunner returns the production Runner. hosts maps an ovs.hosts key to
// either "local" or "ssh://[user@]host[:port]"; a bridge's member names the
// key. Unknown keys are a configuration error surfaced at execution time.
func NewRunner(hosts map[string]string) Runner { return hostexec.NewRunner(hosts) }

// CommandLine renders argv as one diagnostic line (not shell-quoted; for
// results and error messages only).
func CommandLine(argv []string) string { return hostexec.CommandLine(argv) }
