package main

import (
	"errors"
	"fmt"
)

// fleetConflictError reports that one invocation's manifests disagree on a
// fleet-level targeting plane (cluster member target, remote, provider, or
// project). The invocation model resolves exactly one value per plane, so a
// mixed fleet cannot be reconciled in one run — the message names the real
// workaround instead of suggesting a flag the reporter could not find
// (issue #47 D3).
type fleetConflictError struct {
	// What is the plural noun used in the message, e.g. "cluster target nodes".
	What string
	// Noun is the singular concept one invocation binds, e.g. "target".
	Noun string
	// Flag is the CLI override for this plane, e.g. "--target".
	Flag string
	// First and Second are the two conflicting values.
	First  string
	Second string
}

func (e *fleetConflictError) Error() string {
	return fmt.Sprintf(
		"fleet contains conflicting %s (%q, %q); one lxm invocation resolves a single %s — "+
			"reconcile each %s separately (one directory per %s, or one manifest at a time), "+
			"or pass %s to override every manifest for this run",
		e.What, e.First, e.Second, e.Noun, e.Noun, e.Noun, e.Flag,
	)
}

// isFleetConflict reports whether err is a fleet-level targeting conflict, so
// callers can map it to CONFIG_ERROR (exit 3) instead of matching on message
// text.
func isFleetConflict(err error) bool {
	var conflict *fleetConflictError
	return errors.As(err, &conflict)
}
