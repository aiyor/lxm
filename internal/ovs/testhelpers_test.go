package ovs

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// testLiveBridge returns an existing live bridge with initialised maps.
func testLiveBridge(host, name string, managed bool) *LiveBridge {
	return &LiveBridge{
		Host:        host,
		Name:        name,
		Exists:      true,
		Managed:     managed,
		Ports:       []string{},
		PortTypes:   map[string]string{},
		PortNumbers: map[string]int{},
		Mirrors:     map[string]LiveMirror{},
		QoS:         map[string]QoSState{},
		Addresses:   map[string][]string{},
		Routes:      map[string][]LiveRoute{},
	}
}

// testLiveState builds a LiveState from bridges.
func testLiveState(bridges ...*LiveBridge) *LiveState {
	state := &LiveState{Bridges: map[string]*LiveBridge{}}
	for _, bridge := range bridges {
		state.Bridges[LiveKey(bridge.Host, bridge.Name)] = bridge
	}
	return state
}

// testDesiredConfig returns a desired config with the prototype cookie prefix.
func testDesiredConfig(bridges ...config.OvsBridge) *config.OvsConfig {
	return &config.OvsConfig{CookiePrefix: testPrefix, Bridges: bridges}
}

// testInstalledLine builds a realistic dump-flows line for an lxm-owned flow.
func testInstalledLine(prefix uint16, id string, priority int, match, actions string) string {
	cookie := CookieFor(prefix, id)
	line := "cookie=" + FormatCookie(cookie) + ", duration=1.250s, table=0, n_packets=0, n_bytes=0, idle_age=0, priority=" + strconv.Itoa(priority)
	if match != "" {
		line += "," + match
	}
	return line + " actions=" + actions
}

// testInstalledFlow is testInstalledLine as a LiveFlow.
func testInstalledFlow(prefix uint16, id string, priority int, match, actions string) LiveFlow {
	cookie := CookieFor(prefix, id)
	return LiveFlow{Cookie: cookie, Line: testInstalledLine(prefix, id, priority, match, actions)}
}

// testForeignFlow builds a flow outside the lxm cookie range.
func testForeignFlow(cookie uint64, priority int, match, actions string) LiveFlow {
	line := "cookie=" + FormatCookie(cookie) + ", duration=3.000s, table=0, n_packets=0, n_bytes=0, priority=" + strconv.Itoa(priority)
	if match != "" {
		line += "," + match
	}
	return LiveFlow{Cookie: cookie, Line: line + " actions=" + actions}
}

// testTableMissFlow is the implicit cookie-0 table-miss flow OVS installs.
func testTableMissFlow() LiveFlow {
	line := "cookie=0x0, duration=1200.000s, table=0, n_packets=42, n_bytes=3528, priority=0 actions=NORMAL"
	return LiveFlow{Cookie: 0, Line: line}
}

// findStep returns the step for a (kind, bridge) pair.
func findStep(steps []plan.OVSStep, kind, bridge string) *plan.OVSStep {
	for i := range steps {
		if steps[i].Kind == kind && steps[i].Bridge == bridge {
			return &steps[i]
		}
	}
	return nil
}

// countChanged counts steps that represent an actual mutation.
func countChanged(steps []plan.OVSStep) int {
	count := 0
	for _, step := range steps {
		if step.Changed {
			count++
		}
	}
	return count
}

// computeActionMap indexes computeActions results by kind (single-bridge tests)
// and by full key.
func computeActionMap(t *testing.T, desired *config.OvsConfig, live *LiveState) map[string]*action {
	t.Helper()
	actions, err := computeActions(desired, live)
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	index := make(map[string]*action, len(actions)*2)
	for _, act := range actions {
		index[act.kind] = act
		index[actionKey(act.kind, act.host, act.bridge)] = act
	}
	return index
}

// commandContaining returns the first rendered command containing every
// fragment, or "".
func commandContaining(commands [][]string, fragments ...string) string {
	for _, argv := range commands {
		line := CommandLine(argv)
		matched := true
		for _, fragment := range fragments {
			if !strings.Contains(line, fragment) {
				matched = false
				break
			}
		}
		if matched {
			return line
		}
	}
	return ""
}

// testBridgeState wraps one live bridge in a LiveState.
func testBridgeState(bridge *LiveBridge) *LiveState { return testLiveState(bridge) }

// testRunner is a scripted Runner: it records every argv and answers through a
// respond function, so no test needs a real OVS daemon.
type testRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	respond func(host string, argv []string) (stdout string, stderr string, err error)
}

type recordedCall struct {
	host string
	argv []string
}

func newTestRunner(respond func(host string, argv []string) (string, string, error)) *testRunner {
	return &testRunner{respond: respond}
}

func (r *testRunner) Run(_ context.Context, host string, argv []string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{host: host, argv: append([]string(nil), argv...)})
	respond := r.respond
	r.mu.Unlock()
	if respond == nil {
		return "", "", nil
	}
	return respond(host, argv)
}

// recordedCommands renders the executed argv lines in order.
func (r *testRunner) recordedCommands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := make([]string, 0, len(r.calls))
	for _, call := range r.calls {
		lines = append(lines, CommandLine(call.argv))
	}
	return lines
}
