package ovs

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// Result is the outcome of executing one reconciliation step. Commands lists
// the resolved argv lines actually executed (lookup reads included), which is
// what makes apply observable without a live datapath.
type Result struct {
	Kind     string   `json:"kind"`
	Host     string   `json:"host,omitempty"`
	Bridge   string   `json:"bridge"`
	Changed  bool     `json:"changed"`
	Skipped  bool     `json:"skipped,omitempty"`
	Commands []string `json:"commands,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Executor applies reconciliation steps through a Client. Before executing it
// re-observes the live state and recomputes the actions, so applying a stale
// plan cannot install a flow that already exists or delete an orphan twice
// (idempotent apply, OVS-SPEC §7.3). Steps with Changed=false are observations
// carrying warnings and are never executed.
type Executor struct {
	client *Client
}

// NewExecutor returns an Executor bound to client.
func NewExecutor(client *Client) *Executor {
	if client == nil {
		client = NewClient(nil)
	}
	return &Executor{client: client}
}

// Apply executes the changed steps in plan.OVSStepKindOrder, re-verifying each
// against fresh live state. It stops at the first command failure and returns
// the results gathered so far together with the failing error (a *RunnerError
// for provider failures, a *ConfigError for declaration failures).
func (e *Executor) Apply(ctx context.Context, steps []plan.OVSStep, desired *config.OvsConfig) ([]Result, error) {
	if len(steps) == 0 {
		return []Result{}, nil
	}
	if desired == nil {
		return nil, &ConfigError{Err: fmt.Errorf("ovs apply: the desired configuration is required to execute steps")}
	}

	live, err := e.client.FetchState(ctx, desired)
	if err != nil {
		return nil, err
	}
	return e.apply(ctx, steps, desired, live)
}

// apply executes steps against an already-observed live state. It is the seam
// unit tests use to avoid scripting the whole OVSDB read path.
func (e *Executor) apply(ctx context.Context, steps []plan.OVSStep, desired *config.OvsConfig, live *LiveState) ([]Result, error) {
	actions, err := computeActions(desired, live)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]*action, len(actions))
	for _, act := range actions {
		byKey[actionKey(act.kind, act.host, act.bridge)] = act
	}

	results := make([]Result, 0, len(steps))
	for _, step := range sortSteps(steps) {
		result := Result{Kind: step.Kind, Host: step.Host, Bridge: step.Bridge, Changed: step.Changed}
		if !step.Changed {
			result.Skipped = true
			results = append(results, result)
			continue
		}
		act, ok := byKey[actionKey(step.Kind, step.Host, step.Bridge)]
		if !ok || !act.changed || len(act.commands) == 0 {
			// The drift vanished between plan and apply: nothing to do.
			result.Changed = false
			result.Skipped = true
			results = append(results, result)
			continue
		}
		if err := e.executeAction(ctx, act, &result); err != nil {
			results = append(results, result)
			return results, err
		}
		results = append(results, result)
	}
	return results, nil
}

// sortSteps returns a copy of steps ordered by OVS-SPEC §7.2.
func sortSteps(steps []plan.OVSStep) []plan.OVSStep {
	out := make([]plan.OVSStep, len(steps))
	copy(out, steps)
	sort.SliceStable(out, func(i, j int) bool {
		orderI := plan.OVSStepKindOrder(out[i].Kind)
		orderJ := plan.OVSStepKindOrder(out[j].Kind)
		if orderI != orderJ {
			return orderI < orderJ
		}
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		if out[i].Bridge != out[j].Bridge {
			return out[i].Bridge < out[j].Bridge
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// executeAction runs one action's commands, resolving lookup placeholders
// (in_port numbers and port UUIDs) immediately before the command that needs
// them.
func (e *Executor) executeAction(ctx context.Context, act *action, result *Result) error {
	for _, argv := range act.commands {
		resolved, lookups, err := e.resolvePlaceholders(ctx, act.host, argv)
		if err != nil {
			result.Error = err.Error()
			return err
		}
		for _, lookup := range lookups {
			result.Commands = append(result.Commands, CommandLine(lookup))
		}
		_, stderr, runErr := e.client.runner.Run(ctx, act.host, resolved)
		result.Commands = append(result.Commands, CommandLine(resolved))
		if runErr != nil {
			runErr = runnerErrorf(act.host, CommandLine(resolved), stderr, runErr)
			result.Error = runErr.Error()
			return runErr
		}
	}
	return nil
}

// resolvePlaceholders replaces @@ofport:NAME@@ and @@portuuid:NAME@@ tokens by
// querying the live datapath first. Lookup commands are returned in deterministic
// order so apply output is stable.
func (e *Executor) resolvePlaceholders(ctx context.Context, host string, argv []string) ([]string, [][]string, error) {
	matches := lookupPlaceholderRe.FindAllString(strings.Join(argv, "\x00"), -1)
	if len(matches) == 0 {
		return argv, nil, nil
	}
	seen := make(map[string]bool, len(matches))
	lookups := make([][]string, 0, len(matches))
	values := make(map[string]string, len(matches))
	for _, match := range matches {
		inner := strings.TrimSuffix(strings.TrimPrefix(match, "@@"), "@@")
		kind, name, ok := strings.Cut(inner, ":")
		if !ok || name == "" || seen[inner] {
			continue
		}
		seen[inner] = true
		var lookup []string
		switch kind {
		case "ofport":
			lookup = []string{"ovs-vsctl", "get", "Interface", name, "ofport"}
		case "portuuid":
			lookup = []string{"ovs-vsctl", "get", "Port", name, "_uuid"}
		default:
			return nil, lookups, &ConfigError{Err: fmt.Errorf("unknown lookup %q in command", inner)}
		}
		lookups = append(lookups, lookup)
		stdout, err := e.client.run(ctx, host, lookup...)
		if err != nil {
			return nil, lookups, err
		}
		value := cleanLookupValue(stdout)
		if value == "" {
			return nil, lookups, runnerErrorf(host, CommandLine(lookup), "", fmt.Errorf("lookup returned no value"))
		}
		if kind == "ofport" {
			if _, parseErr := strconv.Atoi(value); parseErr != nil {
				return nil, lookups, runnerErrorf(host, CommandLine(lookup), "", fmt.Errorf("interface %q has no OpenFlow port number yet (got %q)", name, value))
			}
		}
		values[inner] = value
	}

	resolved := make([]string, len(argv))
	for i, arg := range argv {
		resolved[i] = lookupPlaceholderRe.ReplaceAllStringFunc(arg, func(match string) string {
			inner := strings.TrimSuffix(strings.TrimPrefix(match, "@@"), "@@")
			return values[inner]
		})
	}
	return resolved, lookups, nil
}

// cleanLookupValue trims whitespace and OVSDB quoting from a get response.
func cleanLookupValue(out string) string {
	value := strings.TrimSpace(out)
	value = strings.Trim(value, "\"")
	if value == "[]" || value == "{}" {
		return ""
	}
	return value
}
