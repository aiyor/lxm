package incus_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	incus_client "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/incus"
)

func TestClassifyIncusError(t *testing.T) {
	d := incus.NewDriver(nil)

	tests := []struct {
		name         string
		err          error
		intent       string
		wantExitCode int
		wantRetry    bool
	}{
		{
			name:         "nil error",
			err:          nil,
			intent:       "lookup",
			wantExitCode: 0,
			wantRetry:    false,
		},
		{
			name:         "not found with lookup intent",
			err:          errors.New("instance not found"),
			intent:       "lookup",
			wantExitCode: 5,
			wantRetry:    false,
		},
		{
			name:         "not found with existence check intent",
			err:          errors.New("instance not found"),
			intent:       "check",
			wantExitCode: 0,
			wantRetry:    false,
		},
		{
			name:         "404 StatusError lookup",
			err:          api.StatusErrorf(404, "not found"),
			intent:       "lookup",
			wantExitCode: 5,
			wantRetry:    false,
		},
		{
			name:         "412 StatusError ETag conflict",
			err:          api.StatusErrorf(412, "ETag does not match: abc vs def"),
			intent:       "mutate",
			wantExitCode: 4,
			wantRetry:    true,
		},
		{
			name:         "Generic ETag conflict message",
			err:          fmt.Errorf("ETag does not match: 123 vs 456. The configuration has been modified since this change began."),
			intent:       "mutate",
			wantExitCode: 4,
			wantRetry:    true,
		},
		{
			name:         "Generic error",
			err:          errors.New("connection refused"),
			intent:       "mutate",
			wantExitCode: 4,
			wantRetry:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, retry := d.ClassifyError(tt.err, tt.intent)
			if code != tt.wantExitCode || retry != tt.wantRetry {
				t.Errorf("ClassifyError(%v, %q) = (%d, %v), want (%d, %v)", tt.err, tt.intent, code, retry, tt.wantExitCode, tt.wantRetry)
			}
		})
	}
}

func TestIncusDriverMockServer(t *testing.T) {
	ctx := t.Context()
	mux := http.NewServeMux()

	// Server info /1.0
	mux.HandleFunc("/1.0", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1.0" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"auth":"trusted","api_extensions":["instances_rebuild","custom_block_volumes","clustering","container_full","instance_full","network","network_acl","storage","storage_api_custom_volume_handling","projects"],"environment":{"server_name":"mock-incus","server_clustered":true}}}`)
	})

	// Instances
	mux.HandleFunc("/1.0/instances", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"name":"c1","status":"Running","status_code":103,"type":"container","config":{"image.os":"ubuntu"},"state":{"status":"Running","status_code":103,"network":{"eth0":{"addresses":[{"family":"inet","address":"10.0.0.5","netmask":"24","scope":"global"}]}}}}]}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/instances/c1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", "etag-c1")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"name":"c1","status":"Running","status_code":103,"type":"container","config":{"image.os":"ubuntu"}}}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/instances/c1/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"status":"Running","status_code":103,"network":{"eth0":{"addresses":[{"family":"inet","address":"10.0.0.5","netmask":"24","scope":"global"}]}}}}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/instances/c1/snapshots", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"name":"c1/snap0","stateful":false}]}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/networks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"name":"incusbr0","type":"bridge","config":{}}]}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/networks/incusbr0", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"name":"incusbr0","type":"bridge","config":{}}}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/network-acls", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"name":"acl1","egress":[],"ingress":[]}]}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/storage-pools/default/volumes/custom", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"name":"vol1","type":"custom","content_type":"block"}]}`)
		} else {
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		}
	})

	mux.HandleFunc("/1.0/cluster/members", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"server_name":"node1","status":"Online"}]}`)
	})

	mux.HandleFunc("/1.0/projects", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":["/1.0/projects/default"]}`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	d, err := incus.NewRemoteDriver(srv.URL, &incus_client.ConnectionArgs{
		InsecureSkipVerify: true,
	})
	if err != nil {
		t.Fatalf("NewRemoteDriver failed: %v", err)
	}

	if d.ProviderType() != "incus" {
		t.Errorf("expected provider type incus, got: %s", d.ProviderType())
	}
	if !d.HasExtension("instances_rebuild") {
		t.Errorf("expected instances_rebuild extension")
	}
	clustered, err := d.IsClustered(ctx)
	if err != nil || !clustered {
		t.Errorf("expected clustered, got %v, err=%v", clustered, err)
	}

	members, err := d.GetClusterMembers(ctx)
	if err != nil || len(members) != 1 || members[0].ServerName != "node1" {
		t.Errorf("unexpected cluster members: %+v (err=%v)", members, err)
	}

	instances, err := d.ListInstances(ctx)
	if err != nil || len(instances) != 1 || instances[0].Name != "c1" {
		t.Fatalf("unexpected instances: %+v (err=%v)", instances, err)
	}
	if instances[0].State == nil || len(instances[0].State.Network) == 0 {
		t.Errorf("expected state and network on instance: %+v", instances[0])
	}

	ip, err := d.GetIP(ctx, "c1")
	if err != nil || ip != "10.0.0.5" {
		t.Errorf("unexpected IP for c1: %s (err=%v)", ip, err)
	}
	addresses, err := d.GetInstanceAddresses(ctx, "c1")
	if err != nil {
		t.Fatalf("GetInstanceAddresses: %v", err)
	}
	if len(addresses) != 1 || addresses[0].Address != "10.0.0.5" ||
		addresses[0].Interface != "eth0" || addresses[0].Family != "inet" ||
		addresses[0].Scope != "global" || addresses[0].Prefix != 24 {
		t.Errorf("unexpected addresses for c1: %+v", addresses)
	}

	networks, err := d.GetNetworks(ctx)
	if err != nil || len(networks) != 1 {
		t.Errorf("unexpected networks: %+v (err=%v)", networks, err)
	}

	acls, err := d.GetNetworkACLs(ctx)
	if err != nil || len(acls) != 1 {
		t.Errorf("unexpected network acls: %+v (err=%v)", acls, err)
	}

	projects, err := d.GetProjects(ctx)
	if err != nil || len(projects) != 1 {
		t.Errorf("unexpected projects: %+v (err=%v)", projects, err)
	}
}

// clusterNetworkMock is a minimal in-memory Incus daemon for exercising the
// CreateNetwork cluster-member staging path without a live cluster.
type clusterNetworkMock struct {
	clustered   bool
	failMember  string
	memberHas   map[string]bool
	globalHas   bool
	staged      []api.NetworksPost
	globalPosts []api.NetworksPost
	// rejectedStaged records member-targeted create requests that carried a
	// cluster-wide or user.* key, with the offending key (issue #20).
	rejectedStaged []string
	// duplicateStatus/duplicateFormat model the daemon's "this member already
	// has the pending definition" response (409 since Incus 6.0.3, 400 with the
	// same message in 6.0.0-6.0.2).
	duplicateStatus int
	duplicateFormat string
	// failMemberStatus/failMemberMessage override the generic staging failure.
	failMemberStatus  int
	failMemberMessage string
}

func newClusterNetworkMock(t *testing.T, clustered bool, failMember string) (*clusterNetworkMock, *httptest.Server) {
	t.Helper()
	m := &clusterNetworkMock{
		clustered:         clustered,
		failMember:        failMember,
		memberHas:         map[string]bool{},
		duplicateStatus:   http.StatusConflict,
		duplicateFormat:   `Network %q is already defined on member %q`,
		failMemberStatus:  http.StatusInternalServerError,
		failMemberMessage: "failed to stage network",
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/1.0", func(w http.ResponseWriter, r *http.Request) {
		clusteredJSON := "false"
		if m.clustered {
			clusteredJSON = "true"
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"auth":"trusted","api_extensions":["clustering","network"],"environment":{"server_name":"mock","server_clustered":%s}}}`, clusteredJSON)
	})

	mux.HandleFunc("/1.0/cluster/members", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[{"server_name":"node1","status":"Online"},{"server_name":"node2","status":"Online"}]}`)
	})

	mux.HandleFunc("/1.0/networks", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":[]}`)
		case http.MethodPost:
			var post api.NetworksPost
			if err := json.NewDecoder(r.Body).Decode(&post); err != nil {
				t.Errorf("decode networks post: %v", err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			target := r.URL.Query().Get("target")
			if target != "" {
				if target == m.failMember {
					writeClusterMockError(w, m.failMemberStatus, m.failMemberMessage)
					return
				}
				// Incus rejects cluster-wide keys — including every user.* key
				// — in a --target request (issue #20). Enforcing that here makes
				// the staging test genuinely regression-proof: a driver that
				// regresses to staging the full config fails with the same
				// daemon error instead of silently passing.
				if key := forbiddenMemberSpecificKey(post.Config); key != "" {
					m.rejectedStaged = append(m.rejectedStaged, key)
					writeClusterMockError(w, http.StatusBadRequest, fmt.Sprintf("Config key %q may not be used as member-specific key", key))
					return
				}
				// Incus 6.16+ rejects a member-targeted create that sets the
				// (cluster-wide) description; the staging request must omit it.
				if post.Description != "" {
					writeClusterMockError(w, http.StatusBadRequest, "The network description cannot be set for a specific member")
					return
				}
				// Real Incus reports a duplicate member-targeted definition as
				// 409 Conflict (6.0.3+) or 400 with the same message (6.0.0-6.0.2);
				// against an already committed network the DB rejects it with
				// "Network is not in pending state" (500). A driver must attempt
				// the create to learn any of this; GetNetwork is cluster-scoped
				// and cannot tell (issue #42).
				if m.globalHas {
					writeClusterMockError(w, http.StatusInternalServerError, "Network is not in pending state")
					return
				}
				if m.memberHas[target] {
					writeClusterMockError(w, m.duplicateStatus, fmt.Sprintf(m.duplicateFormat, post.Name, target))
					return
				}
				m.staged = append(m.staged, post)
				m.memberHas[target] = true
			} else {
				// The targetless commit only succeeds once every member has a
				// pending definition (real Incus: "Network not defined on
				// nodes: node2"), except for OVN which is never staged.
				if m.clustered && post.Type != "ovn" {
					for _, member := range []string{"node1", "node2"} {
						if !m.memberHas[member] {
							writeClusterMockError(w, http.StatusInternalServerError, fmt.Sprintf("Network not defined on nodes: %s", member))
							return
						}
					}
				}
				m.globalPosts = append(m.globalPosts, post)
				m.globalHas = true
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200}`)
		default:
			http.NotFound(w, r)
		}
	})

	mux.HandleFunc("GET /1.0/networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		// Real Incus is cluster-scoped here: once the network exists on any
		// member, a targeted GET succeeds on every member (issue #42). The
		// mock models that so the staging loop cannot regress to probing.
		has := m.globalHas || len(m.memberHas) > 0
		if !has {
			writeClusterMockError(w, http.StatusNotFound, "not found")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"name":%q,"type":"bridge","status":"Created","managed":true,"config":{}}}`, name)
	})

	srv := httptest.NewServer(mux)
	return m, srv
}

func writeClusterMockError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"type":"error","error":%q,"error_code":%d}`, msg, code)
}

// forbiddenMemberSpecificKey mimics the Incus/LXD cluster rule from issue #20: a
// member-targeted create request may not carry cluster-wide keys or any user.*
// key. It returns the first offending key, if any.
func forbiddenMemberSpecificKey(cfg map[string]string) string {
	for key := range cfg {
		for _, prefix := range []string{"user.", "bridge.", "ipv4.", "ipv6.", "dns.", "security."} {
			if strings.HasPrefix(key, prefix) {
				return key
			}
		}
	}
	return ""
}

func newIncusClusterTestDriver(t *testing.T, srv *httptest.Server) *incus.Driver {
	t.Helper()
	d, err := incus.NewRemoteDriver(srv.URL, &incus_client.ConnectionArgs{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("NewRemoteDriver: %v", err)
	}
	return d
}

func TestIncusDriver_CreateNetwork_ClusterStaging(t *testing.T) {
	ctx := t.Context()
	req := provider.NetworkCreateRequest{
		Name:        "testbr0",
		Type:        "bridge",
		Description: "lxm managed vswitch (group vms)",
		Config: map[string]string{
			"bridge.driver":    "openvswitch",
			"bridge.mtu":       "1442",
			"ipv4.address":     "10.30.0.1/24",
			"ipv4.nat":         "false",
			"ipv4.dhcp":        "true",
			"ipv6.address":     "none",
			"dns.domain":       "lxd",
			"user.lxm.managed": "true",
		},
	}
	ovnReq := provider.NetworkCreateRequest{
		Name:   "ovn0",
		Type:   "ovn",
		Config: map[string]string{"network": "incusbr0", "ipv4.address": "10.60.0.1/24"},
	}

	t.Run("stages every member with only the member-specific config then commits cluster-wide", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "")
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		if err := d.CreateNetwork(ctx, req); err != nil {
			t.Fatalf("CreateNetwork: %v", err)
		}
		if len(m.rejectedStaged) != 0 {
			t.Fatalf("member staging carried cluster-wide keys (issue #20 regression): %v", m.rejectedStaged)
		}
		if len(m.staged) != 2 {
			t.Fatalf("expected 2 member staging creates, got %d", len(m.staged))
		}
		for _, s := range m.staged {
			if s.Name != req.Name || s.Type != req.Type {
				t.Errorf("member staging request lost name/type: %+v", s)
			}
			// The description is cluster-wide: Incus 6.16+ rejects a
			// member-targeted create that carries one, so it must only appear
			// in the targetless commit.
			if s.Description != "" {
				t.Errorf("member staging request must not carry a description (Incus rejects it): %+v", s)
			}
			if s.Config == nil {
				t.Errorf("member staging request must carry an empty config map, got nil")
			}
			if len(s.Config) != 0 {
				t.Errorf("member staging payload must be empty (all lxm vswitch keys are cluster-wide), got %v", s.Config)
			}
		}
		if len(m.globalPosts) != 1 {
			t.Fatalf("expected 1 global create, got %d", len(m.globalPosts))
		}
		global := m.globalPosts[0]
		if global.Name != req.Name || global.Type != req.Type || global.Description != req.Description {
			t.Errorf("global create request lost name/type/description: %+v", global)
		}
		for key, want := range req.Config {
			if got := global.Config[key]; got != want {
				t.Errorf("global create payload lost %q: got %q want %q", key, got, want)
			}
		}
	})

	t.Run("mock rejects cluster-wide keys in member-targeted requests", func(t *testing.T) {
		_, srv := newClusterNetworkMock(t, true, "")
		defer srv.Close()
		client, err := incus_client.ConnectIncus(srv.URL, &incus_client.ConnectionArgs{InsecureSkipVerify: true})
		if err != nil {
			t.Fatalf("ConnectIncus: %v", err)
		}
		client = client.UseProject("default").UseTarget("node1")
		err = client.CreateNetwork(api.NetworksPost{
			NetworkPut: api.NetworkPut{Config: map[string]string{"user.lxm.managed": "true"}},
			Name:       "badbr0",
			Type:       "bridge",
		})
		if err == nil || !strings.Contains(err.Error(), `Config key "user.lxm.managed" may not be used as member-specific key`) {
			t.Fatalf("mock must reproduce the Incus member-specific rejection, got: %v", err)
		}
	})

	// Direct regression for issue #42: a pending definition on node1 makes the
	// cluster-scoped GetNetwork succeed on node2 too, so a probe-based skip would
	// leave node2 unstaged and the targetless commit rejected. The driver must
	// attempt node2's targeted create anyway.
	t.Run("stages a member whose cluster-scoped GetNetwork already succeeds", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "")
		m.memberHas["node1"] = true
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		if err := d.CreateNetwork(ctx, req); err != nil {
			t.Fatalf("CreateNetwork: %v", err)
		}
		if len(m.staged) != 1 {
			t.Fatalf("expected exactly the missing node2 definition to be staged, got %d", len(m.staged))
		}
	})

	t.Run("accepts Incus 6.0.0 400 duplicate response for an already-staged member", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "")
		m.memberHas["node1"] = true
		m.duplicateStatus = http.StatusBadRequest
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		if err := d.CreateNetwork(ctx, req); err != nil {
			t.Fatalf("CreateNetwork: %v", err)
		}
		if len(m.staged) != 1 {
			t.Fatalf("expected only the missing node2 definition to be staged, got %d", len(m.staged))
		}
	})

	t.Run("does not treat an unrelated 400 as an already-staged member", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "node1")
		m.failMemberStatus = http.StatusBadRequest
		m.failMemberMessage = `Config key "bridge.mtu" may not be used as member-specific key`
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		err := d.CreateNetwork(ctx, req)
		if err == nil || !strings.Contains(err.Error(), "may not be used as member-specific key") {
			t.Fatalf("expected the staging error to propagate, got: %v", err)
		}
		if len(m.globalPosts) != 0 {
			t.Errorf("global create must not run after a staging failure, got %d", len(m.globalPosts))
		}
	})

	// A network committed earlier by someone else must not be mistaken for an
	// already-staged member: the daemon's "not in pending state" failure is a
	// real error, not idempotent success.
	t.Run("fails when a committed network already exists", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "")
		m.globalHas = true
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		err := d.CreateNetwork(ctx, req)
		if err == nil || !strings.Contains(err.Error(), "not in pending state") {
			t.Fatalf("expected the committed-network rejection to propagate, got: %v", err)
		}
	})

	t.Run("is idempotent when every member already has the pending definition", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "")
		m.memberHas["node1"] = true
		m.memberHas["node2"] = true
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		if err := d.CreateNetwork(ctx, req); err != nil {
			t.Fatalf("CreateNetwork: %v", err)
		}
		if len(m.staged) != 0 {
			t.Fatalf("no member create should have been recorded for already-staged members, got %d", len(m.staged))
		}
		if len(m.globalPosts) != 1 {
			t.Fatalf("expected the finalizing global create, got %d", len(m.globalPosts))
		}
	})

	t.Run("propagates member staging errors and aborts before the global create", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "node1")
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		err := d.CreateNetwork(ctx, req)
		if err == nil || !strings.Contains(err.Error(), `network "testbr0"`) || !strings.Contains(err.Error(), `member "node1"`) {
			t.Fatalf("expected staging error attributing network testbr0 and member node1, got: %v", err)
		}
		if len(m.globalPosts) != 0 {
			t.Errorf("global create must not run after a staging failure, got %d", len(m.globalPosts))
		}
	})

	t.Run("does not stage members for OVN networks", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, true, "")
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		if err := d.CreateNetwork(ctx, ovnReq); err != nil {
			t.Fatalf("CreateNetwork: %v", err)
		}
		if len(m.staged) != 0 {
			t.Errorf("OVN networks must not be staged per-member, got %d", len(m.staged))
		}
		if len(m.globalPosts) != 1 {
			t.Errorf("expected 1 global create, got %d", len(m.globalPosts))
		}
		if got := m.globalPosts[0].Config["network"]; got != "incusbr0" {
			t.Errorf("OVN global create lost config: %+v", m.globalPosts[0])
		}
	})

	t.Run("does not stage on a non-clustered server", func(t *testing.T) {
		m, srv := newClusterNetworkMock(t, false, "")
		defer srv.Close()
		d := newIncusClusterTestDriver(t, srv)
		if err := d.CreateNetwork(ctx, req); err != nil {
			t.Fatalf("CreateNetwork: %v", err)
		}
		if len(m.staged) != 0 {
			t.Errorf("single-node server must not stage members, got %d", len(m.staged))
		}
		if len(m.globalPosts) != 1 {
			t.Errorf("expected 1 global create, got %d", len(m.globalPosts))
		}
		for key, want := range req.Config {
			if got := m.globalPosts[0].Config[key]; got != want {
				t.Errorf("single-node create payload lost %q: got %q want %q", key, got, want)
			}
		}
	})
}

// TestIncusDriverLocalMemberName proves the local cluster-member identity comes
// from the daemon's server environment (Environment.ServerName), not from
// guessing with os.Hostname(), and is empty for a non-clustered daemon.
func TestIncusDriverLocalMemberName(t *testing.T) {
	for _, tc := range []struct {
		name      string
		clustered bool
		want      string
	}{
		{name: "clustered", clustered: true, want: "node-a"},
		{name: "standalone", clustered: false, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/1.0", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"auth":"trusted","api_extensions":[],"environment":{"server_name":"node-a","server_clustered":%t}}}`, tc.clustered)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			d, err := incus.NewRemoteDriver(srv.URL, &incus_client.ConnectionArgs{InsecureSkipVerify: true})
			if err != nil {
				t.Fatalf("NewRemoteDriver failed: %v", err)
			}
			got, err := d.LocalMemberName(t.Context())
			if err != nil {
				t.Fatalf("LocalMemberName: %v", err)
			}
			if got != tc.want {
				t.Errorf("LocalMemberName = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDriver_TransportIdentity proves the local-endpoint/target identity is
// exposed for host-execution features: a remote endpoint is never "this
// machine", and UseTarget carries the target node (P1-1).
func TestDriver_TransportIdentity(t *testing.T) {
	t.Parallel()
	conservative := incus.NewDriver(nil)
	if conservative.IsLocalEndpoint() {
		t.Error("NewDriver must be conservative: an arbitrary client is not known to be a host-local endpoint")
	}
	if conservative.TargetNode() != "" {
		t.Errorf("TargetNode = %q, want empty", conservative.TargetNode())
	}
	targeted := conservative.UseTarget("node2")
	if targeted.TargetNode() != "node2" {
		t.Errorf("TargetNode = %q, want node2", targeted.TargetNode())
	}
	if targeted.IsLocalEndpoint() {
		t.Error("targeting must not make the endpoint local")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/1.0", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"type":"sync","status":"Success","status_code":200,"metadata":{"auth":"trusted","api_extensions":[],"environment":{"server_name":"node-a","server_clustered":true}}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	remote, err := incus.NewRemoteDriver(srv.URL, &incus_client.ConnectionArgs{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("NewRemoteDriver: %v", err)
	}
	if remote.IsLocalEndpoint() {
		t.Error("a TLS/HTTPS endpoint must not be reported as a local endpoint")
	}
}
