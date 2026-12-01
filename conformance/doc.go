// Package conformance runs the conformance suite in cases/ against the Go
// runtime: each case's pipeline, simulated against its script, must write
// exactly the lines of its expected.jsonl, key order included, the last of
// which is the run's final status and the virtual time it took.
//
// The cases are written by hand from docs/format.md and never change to
// match the engine. When the runtime and a case disagree, the difference is
// settled in docs/format.md first.
//
// The package holds only the runner and its tests; nothing imports it.
package conformance
