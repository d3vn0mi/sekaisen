// Package checks runs the checks a pipeline definition gets before a run,
// over a loaded definition, and returns every finding.
//
// A finding's message is word for word what the reference implementation
// reports, and findings come in its order: check by check, and within a
// check in the order of the definition.
package checks

import (
	"context"

	"github.com/d3vn0mi/sekaisen/adapter"
	"github.com/d3vn0mi/sekaisen/diag"
	"github.com/d3vn0mi/sekaisen/format"
	"github.com/d3vn0mi/sekaisen/host"
)

// Options configure Run.
type Options struct {
	// Registry holds the host's checks, actions and facts; nil is an empty
	// registry.
	Registry *host.Registry
	// Capabilities are the harness's; nil when the harness is unknown.
	Capabilities *adapter.Capabilities
	// UnregisteredAs is how to report a check, action or fact the registry
	// lacks: diag.Warning reports a warning, and any other value reports an
	// error, diag.Info and the zero value included.
	UnregisteredAs diag.Severity
}

// Run checks a loaded definition. The load problems come first, as schema
// errors; a definition without stages gets nothing else. Then come the
// references, graph, termination, policy, timing and failure checks, and
// last each host check in registration order. A host check that returns an
// error stops Run, which returns that error and no findings; the only other
// error is the context's.
func Run(ctx context.Context, l *format.Loaded, o Options) ([]diag.Finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	findings := schemaFindings(l)
	if l.Def.Stages.Len() == 0 {
		return findings, nil
	}
	reg := o.Registry
	if reg == nil {
		reg = host.NewRegistry()
	}
	findings = append(findings, referenceFindings(l, reg, o.UnregisteredAs)...)
	findings = append(findings, graphFindings(l)...)
	findings = append(findings, terminationFindings(l)...)
	findings = append(findings, policyFindings(l, o.Capabilities)...)
	findings = append(findings, timingFindings(l, o.Capabilities)...)
	findings = append(findings, failureFindings(l)...)
	for _, check := range reg.HostChecks() {
		fs, err := check(ctx, l.Def, l)
		if err != nil {
			return nil, err
		}
		findings = append(findings, fs...)
	}
	return findings, nil
}
