package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// DigestDomain is the versioned domain separator for plan digests. Any change
// to the canonical projection must bump it so a digest produced by one lxm
// version cannot be compared against another version's digest.
const DigestDomain = "lxm/plan-digest/v1"

// Targeting identifies the provider plane a plan was computed against
// (issue #71). It is part of the plan and of its digest: the same mutations on
// a different remote/project/target are a different plan.
type Targeting struct {
	Provider string `json:"provider,omitempty"`
	Remote   string `json:"remote,omitempty"`
	Project  string `json:"project,omitempty"`
	Target   string `json:"target,omitempty"`
}

// digestEnvelope is the canonical object hashed by Digest.
type digestEnvelope struct {
	Domain string `json:"domain"`
	Plan   Plan   `json:"plan"`
}

// Digest returns the deterministic SHA-256 (lowercase hex) of the plan's
// semantic content (issue #71). It binds the mutations lxm would perform, so a
// reviewed `lxm plan` output can be handed to `lxm apply --expect-plan-sha256`.
//
// Excluded from the digest (documented in SPEC_RESULT):
//   - Step.ETag: the live instance's opaque version token. It changes on any
//     live mutation, including ones that do not change the plan (e.g. a
//     volatile key update), so binding it would produce spurious drift.
//   - Step.ConfigBaseDir and Plan.Manifest: absolute host paths that differ
//     between a developer checkout and a CI runner.
//   - Step.Wait / Step.WaitPolicy: runtime waiting policy, overridden by
//     `apply --wait`; it never selects a mutation, so a plan reviewed without
//     --wait must match an apply with --wait.
//   - RecipeStep.Action / Reason / Changed: plan-preview annotations that
//     `plan --force` rewrites; apply is hash-authoritative and the declared
//     recipe identity (path/run_as/key/hash/stored_hash/order) is included.
//   - Warnings, Checks, Summary: advisory/derived content that never selects a
//     mutation.
//   - Plan.SHA256 itself (self-reference) and Plan.Offline (already visible in
//     the plan's steps; kept out so an offline and a live plan that agree on
//     the mutations compare equal).
//
// Everything else is included verbatim, including the instance/network/OVS/
// route payloads built by the planner, so a change in any executable field
// changes the digest.
func Digest(p *Plan) (string, error) {
	if p == nil {
		return "", nil
	}
	clone := *p
	clone.SHA256 = ""
	clone.Offline = false
	clone.Manifest = ""
	clone.Warnings = nil
	clone.Checks = nil

	clone.Steps = make([]Step, len(p.Steps))
	copy(clone.Steps, p.Steps)
	for i := range clone.Steps {
		clone.Steps[i].ETag = ""
		clone.Steps[i].ConfigBaseDir = ""
		clone.Steps[i].Wait = false
		clone.Steps[i].WaitPolicy = nil
		if clone.Steps[i].Recipes != nil {
			// Deep-copy before sanitizing: a shallow Step copy shares the
			// Recipes backing array with the live plan.
			recipes := make([]RecipeStep, len(clone.Steps[i].Recipes))
			copy(recipes, clone.Steps[i].Recipes)
			for j := range recipes {
				recipes[j].Action = ""
				recipes[j].Reason = ""
				recipes[j].Changed = false
			}
			clone.Steps[i].Recipes = recipes
		}
	}

	clone.OVSSteps = make([]OVSStep, len(p.OVSSteps))
	copy(clone.OVSSteps, p.OVSSteps)
	for i := range clone.OVSSteps {
		clone.OVSSteps[i].Warnings = nil
	}

	clone.RouteSteps = make([]RouteStep, len(p.RouteSteps))
	copy(clone.RouteSteps, p.RouteSteps)
	for i := range clone.RouteSteps {
		clone.RouteSteps[i].Warnings = nil
	}

	clone.NetworkSteps = make([]NetworkStep, len(p.NetworkSteps))
	copy(clone.NetworkSteps, p.NetworkSteps)

	data, err := json.Marshal(digestEnvelope{Domain: DigestDomain, Plan: clone})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
