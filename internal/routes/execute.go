package routes

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
	"github.com/aiyor/lxm/internal/plan"
)

// Result is the outcome of executing one reconciliation step. Commands lists
// the exact argv lines executed, which is what makes apply observable without a
// live FIB.
type Result struct {
	Kind        string   `json:"kind"`
	Member      string   `json:"member"`
	Destination string   `json:"destination"`
	Changed     bool     `json:"changed"`
	Skipped     bool     `json:"skipped,omitempty"`
	Commands    []string `json:"commands,omitempty"`
	DurationMS  int64    `json:"duration_ms,omitempty"`
	Error       string   `json:"error,omitempty"`
	// RolledBack reports that this step's already-executed mutations were
	// undone after a later command failed or post-apply verification failed
	// (P1-2). RollbackError carries the best-effort rollback failure, if any;
	// the primary Error is never replaced by it.
	RolledBack    bool     `json:"rolled_back,omitempty"`
	RollbackError string   `json:"rollback_error,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

// Executor applies reconciliation steps through a Client. Before executing it
// re-observes the live state and recomputes the actions, so applying a stale
// plan cannot install a route that already exists or delete an orphan twice
// (idempotent apply, ROUTES-SPEC §5). After executing it re-observes the
// affected state and verifies the declared routes were actually reached: a
// surviving foreign route or a missing managed route is a RunnerError (exit 4),
// never a silent success.
type Executor struct {
	client  *Client
	members []string
}

// NewExecutor returns an Executor bound to client, observing the client's
// resolvable members.
func NewExecutor(client *Client) *Executor {
	return NewExecutorWithMembers(client, nil)
}

// NewExecutorWithMembers returns an Executor bound to client with an explicit
// observation member set (the CLI passes the full resolvable union so the
// verification step can detect foreign routes on every observed member).
func NewExecutorWithMembers(client *Client, members []string) *Executor {
	if client == nil {
		client = NewClient(nil)
	}
	return &Executor{client: client, members: sortedUnique(members, client.Members())}
}

// Apply executes the changed steps in plan.RouteStepKindOrder, re-verifying
// each against fresh live state. It stops at the first command failure and
// returns the results gathered so far together with the failing error (a
// *RunnerError for transport failures, a *ConfigError for a foreign-route
// conflict that appeared after planning).
func (e *Executor) Apply(ctx context.Context, steps []plan.RouteStep, desired *config.HostRoutesConfig) ([]Result, error) {
	if len(steps) == 0 {
		return []Result{}, nil
	}
	if desired == nil {
		return nil, &ConfigError{Err: fmt.Errorf("host-route apply: the desired configuration is required to execute steps")}
	}
	live, err := e.client.FetchState(ctx, desired, e.members)
	if err != nil {
		return nil, err
	}
	return e.apply(ctx, steps, desired, live)
}

// apply executes steps against an already-observed live state. It is the seam
// unit tests use to avoid scripting the whole observation path.
func (e *Executor) apply(ctx context.Context, steps []plan.RouteStep, desired *config.HostRoutesConfig, live *LiveState) ([]Result, error) {
	actions, err := computeActions(desired, live)
	if err != nil {
		return nil, err
	}
	fresh := newFreshActions(actions)

	results := make([]Result, 0, len(steps))
	type executedAction struct {
		action      *action
		resultIndex int
	}
	var executed []executedAction
	for _, step := range sortSteps(steps) {
		start := time.Now()
		result := Result{Kind: step.Kind, Member: step.Member, Destination: step.Destination, Changed: step.Changed, Warnings: step.Warnings}
		if !step.Changed {
			result.Skipped = true
			result.DurationMS = time.Since(start).Milliseconds()
			results = append(results, result)
			continue
		}
		act := fresh.take(step)
		if act == nil {
			// The drift vanished between plan and apply: nothing to do.
			result.Changed = false
			result.Skipped = true
			result.DurationMS = time.Since(start).Milliseconds()
			results = append(results, result)
			continue
		}
		result.Kind = act.kind
		if err := e.executeAction(ctx, act, &result); err != nil {
			result.DurationMS = time.Since(start).Milliseconds()
			results = append(results, result)
			return results, err
		}
		result.DurationMS = time.Since(start).Milliseconds()
		results = append(results, result)
		executed = append(executed, executedAction{action: act, resultIndex: len(results) - 1})
	}
	if len(executed) == 0 {
		return results, nil
	}
	executedActions := make([]*action, len(executed))
	for i, executedStep := range executed {
		executedActions[i] = executedStep.action
	}
	if err := e.verify(ctx, executedActions, desired); err != nil {
		// Verification failed after the mutations landed: undo the executed
		// actions in reverse order, best effort, so a partial apply does not
		// leave the fleet in a state that is neither the old nor the declared
		// one. Every executed (changed) result is reported failed with the
		// verification error — never ok=true (R2-P2-4).
		verificationErr := err
		var rollbackErrs []string
		for i := len(executed) - 1; i >= 0; i-- {
			executedStep := executed[i]
			result := &results[executedStep.resultIndex]
			if !hasRollback(executedStep.action, len(executedStep.action.commands)) {
				continue
			}
			result.RolledBack = true
			if rollbackErr := e.rollback(ctx, executedStep.action, len(executedStep.action.commands), result); rollbackErr != nil {
				result.RollbackError = rollbackErr.Error()
				rollbackErrs = append(rollbackErrs, fmt.Sprintf("%s %s on %s: %v", executedStep.action.kind, executedStep.action.destination, executedStep.action.member, rollbackErr))
			}
		}
		if len(rollbackErrs) > 0 {
			verificationErr = fmt.Errorf("%w (rollback was not fully applied: %s)", err, strings.Join(rollbackErrs, "; "))
		}
		for _, executedStep := range executed {
			results[executedStep.resultIndex].Error = verificationErr.Error()
		}
		return results, verificationErr
	}
	return results, nil
}

// verify re-observes the live state and proves that every executed action
// reached its intended effect: no foreign route may survive on an override
// destination and exactly one managed route must match the declaration. A
// failed verification is a RunnerError (exit 4) naming member and destination.
//
// Only the members with executed actions are re-observed (R2-P2-4): an
// unrelated scope member that goes unreachable between plan and apply must not
// fail an apply whose changes were never directed at it.
func (e *Executor) verify(ctx context.Context, executed []*action, desired *config.HostRoutesConfig) error {
	seen := make(map[string]bool, len(executed))
	members := make([]string, 0, len(executed))
	for _, act := range executed {
		if seen[act.member] {
			continue
		}
		seen[act.member] = true
		members = append(members, act.member)
	}
	live, err := e.client.FetchStateMembers(ctx, desired, members)
	if err != nil {
		return err
	}
	for _, act := range executed {
		member := live.Members[act.member]
		managed := member.ManagedFor(act.destination)
		switch act.kind {
		case "create_route", "update_route":
			if act.override {
				if foreign := member.ForeignFor(act.destination); len(foreign) > 0 {
					return verifyError(act, fmt.Sprintf(
						"an unmanaged route for the destination still exists after apply (%s); the override did not take effect",
						describeForeign(foreign)))
				}
			}
			modelled, _ := splitModelled(managed)
			matches := 0
			for _, route := range modelled {
				if actionRouteMatches(act, route) {
					matches++
				}
			}
			if matches != 1 {
				return verifyError(act, fmt.Sprintf(
					"observed %d managed route(s) matching the declared route (want exactly 1); the route was not applied as declared", matches))
			}
		case "delete_route":
			for _, route := range managed {
				if actionRouteMatches(act, route) {
					return verifyError(act, fmt.Sprintf(
						"the managed route is still present after apply (%s)", describeRoute(route)))
				}
			}
		}
	}
	return nil
}

// actionRouteMatches reports whether an observed managed route is the route an
// action installs (or the one a delete action removes). An absent device pin
// matches any device; an unpinned metric (nil) matches the kernel's family
// default.
func actionRouteMatches(act *action, route LiveHostRoute) bool {
	if route.Unmodelled || route.Multipath || route.Via == "" {
		return false
	}
	if route.Destination != act.destination || route.Via != act.via {
		return false
	}
	if act.device != "" && route.Device != act.device {
		return false
	}
	if act.metric != nil && route.Metric != *act.metric {
		return false
	}
	return true
}

// verifyError builds the exit-4 error for a failed post-apply verification.
func verifyError(act *action, detail string) error {
	return &RunnerError{
		Member:  act.member,
		Command: fmt.Sprintf("ip route verify %s", act.destination),
		Err:     errors.New(detail),
	}
}

// freshActions indexes the freshly recomputed actions so a planned step can be
// matched to the action that realises it now. Matching is positional within
// (kind, member, destination) so duplicate-route deletes stay stable; when the
// class changed between plan and apply (for example a create became an update
// because a foreign route appeared) the action for the same (member,
// destination) is executed instead of silently skipping the step (P2-3).
type freshActions struct {
	byKey         map[string][]*action
	byDestination map[string][]*action
	next          map[string]int
	consumed      map[*action]bool
}

func newFreshActions(actions []*action) *freshActions {
	fresh := &freshActions{
		byKey:         make(map[string][]*action, len(actions)),
		byDestination: make(map[string][]*action, len(actions)),
		next:          make(map[string]int, len(actions)),
		consumed:      make(map[*action]bool, len(actions)),
	}
	for _, act := range actions {
		key := baseKey(act.kind, act.member, act.destination)
		fresh.byKey[key] = append(fresh.byKey[key], act)
		dest := destinationKey(act.member, act.destination)
		fresh.byDestination[dest] = append(fresh.byDestination[dest], act)
	}
	return fresh
}

// take returns the executable action for a planned step, or nil when the drift
// vanished.
func (f *freshActions) take(step plan.RouteStep) *action {
	key := baseKey(step.Kind, step.Member, step.Destination)
	if list := f.byKey[key]; len(list) > 0 {
		index := f.next[key]
		if index >= len(list) {
			return nil
		}
		f.next[key] = index + 1
		act := list[index]
		if !act.changed || len(act.commands) == 0 || f.consumed[act] {
			return nil
		}
		f.consumed[act] = true
		return act
	}
	// Drift-class change: execute the action for the same identity if it is
	// executable.
	for _, act := range f.byDestination[destinationKey(step.Member, step.Destination)] {
		if !act.changed || len(act.commands) == 0 || f.consumed[act] {
			continue
		}
		f.consumed[act] = true
		return act
	}
	return nil
}

// sortSteps returns a copy of steps ordered deterministically.
func sortSteps(steps []plan.RouteStep) []plan.RouteStep {
	out := make([]plan.RouteStep, len(steps))
	copy(out, steps)
	sort.SliceStable(out, func(i, j int) bool {
		orderI := plan.RouteStepKindOrder(out[i].Kind)
		orderJ := plan.RouteStepKindOrder(out[j].Kind)
		if orderI != orderJ {
			return orderI < orderJ
		}
		if out[i].Member != out[j].Member {
			return out[i].Member < out[j].Member
		}
		if out[i].Destination != out[j].Destination {
			return out[i].Destination < out[j].Destination
		}
		if out[i].Via != out[j].Via {
			return out[i].Via < out[j].Via
		}
		if out[i].Device != out[j].Device {
			return out[i].Device < out[j].Device
		}
		return metricValue(out[i].Metric) < metricValue(out[j].Metric)
	})
	return out
}

// executeAction runs one action's commands in order. A failed command triggers
// the rollback of the commands that already succeeded (best effort, reverse
// order), so an action that deletes before re-adding cannot leave a hole in the
// FIB (P1-2). The returned error and the result's Error carry both the primary
// failure and any rollback failure: an operator must never see only half of a
// failed-and-not-restored transition (R3 P2).
func (e *Executor) executeAction(ctx context.Context, act *action, result *Result) error {
	for i, argv := range act.commands {
		stdout, stderr, runErr := e.client.runner.Run(ctx, act.member, argv)
		_ = stdout
		result.Commands = append(result.Commands, hostexec.CommandLine(argv))
		if runErr != nil {
			wrapped := runnerErrorf(act.member, hostexec.CommandLine(argv), stderr, runErr)
			failure := wrapped
			result.Error = wrapped.Error()
			if i > 0 && hasRollback(act, i) {
				result.RolledBack = true
				if rollbackErr := e.rollback(ctx, act, i, result); rollbackErr != nil {
					result.RollbackError = rollbackErr.Error()
					failure = fmt.Errorf("%w (rollback failed: %w)", wrapped, rollbackErr)
					result.Error = failure.Error()
				}
			}
			return failure
		}
	}
	return nil
}

// hasRollback reports whether the first executed commands (count) have any
// rollback command at all.
func hasRollback(act *action, count int) bool {
	for i := 0; i < count && i < len(act.rollback); i++ {
		if len(act.rollback[i]) > 0 {
			return true
		}
	}
	return false
}

// rollback executes the undo commands for the first count commands of act, in
// reverse order, best effort. Failures are collected and returned so the caller
// can report both the primary error and the rollback outcome.
func (e *Executor) rollback(ctx context.Context, act *action, count int, result *Result) error {
	var failures []string
	for i := count - 1; i >= 0; i-- {
		if i >= len(act.rollback) || len(act.rollback[i]) == 0 {
			continue
		}
		argv := act.rollback[i]
		_, stderr, runErr := e.client.runner.Run(ctx, act.member, argv)
		result.Commands = append(result.Commands, hostexec.CommandLine(argv))
		if runErr != nil {
			wrapped := runnerErrorf(act.member, hostexec.CommandLine(argv), stderr, runErr)
			failures = append(failures, wrapped.Error())
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}
