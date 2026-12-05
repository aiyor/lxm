package ovs

import (
	"context"
	"fmt"
	"slices"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// Manager is the package-level façade used by the CLI and (later) by
// lxm apply: it owns the desired raw-OVS configuration and a transport client,
// and exposes plan/apply/status. Every command it runs goes through the
// injectable Runner behind Client, so no test requires a real OVS daemon
// (OVS-SPEC §8).
type Manager struct {
	cfg    *config.OvsConfig
	client *Client
}

// NewManager returns a Manager for the unioned ovs: configuration.
func NewManager(cfg *config.OvsConfig) *Manager {
	var hosts map[string]string
	if cfg != nil {
		hosts = cfg.Hosts
	}
	return &Manager{cfg: cfg, client: NewClient(hosts)}
}

// NewManagerWithClient returns a Manager using the supplied transport client.
// It is the seam used by tests and by callers that share a client.
func NewManagerWithClient(cfg *config.OvsConfig, client *Client) *Manager {
	if client == nil {
		client = NewClient(nil)
	}
	return &Manager{cfg: cfg, client: client}
}

// Client returns the transport client (read-only use).
func (m *Manager) Client() *Client {
	if m == nil {
		return nil
	}
	return m.client
}

// Config returns the desired configuration the manager reconciles.
func (m *Manager) Config() *config.OvsConfig {
	if m == nil {
		return nil
	}
	return m.cfg
}

// Plan observes live state and computes the reconciliation steps. The returned
// steps are ordered by plan.OVSStepKindOrder; observational steps
// (Changed=false) carry warnings and must not be executed.
func (m *Manager) Plan(ctx context.Context) ([]plan.OVSStep, error) {
	if m == nil || m.cfg == nil {
		return nil, nil
	}
	live, err := m.client.FetchState(ctx, m.cfg)
	if err != nil {
		return nil, err
	}
	return NewReconciler().Plan(m.cfg, live)
}

// Apply executes the changed steps. It is idempotent: the executor re-observes
// live state and skips anything already reconciled.
func (m *Manager) Apply(ctx context.Context, steps []plan.OVSStep) ([]Result, error) {
	if m == nil || m.cfg == nil {
		if len(steps) == 0 {
			return []Result{}, nil
		}
		return nil, &ConfigError{Err: errNoConfig}
	}
	return NewExecutor(m.client).Apply(ctx, steps, m.cfg)
}

// Status probes every OVS host that is declared or used by a bridge and
// classifies bridge ownership for the doctor/status surface (OVS-SPEC §10).
func (m *Manager) Status(ctx context.Context) (*Status, error) {
	var hosts []string
	if m != nil && m.cfg != nil {
		seen := make(map[string]bool)
		add := func(host string) {
			if !seen[host] {
				seen[host] = true
				hosts = append(hosts, host)
			}
		}
		for host := range m.cfg.Hosts {
			add(host)
		}
		for _, bridge := range m.cfg.Bridges {
			add(bridge.Member)
		}
		slices.Sort(hosts)
	}
	if len(hosts) == 0 {
		hosts = []string{""}
	}
	client := m.client
	if client == nil {
		client = NewClient(nil)
	}
	return client.Status(ctx, hosts)
}

var errNoConfig = &ConfigError{Err: fmt.Errorf("ovs manager has no configuration")}
