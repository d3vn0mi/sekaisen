# Constraints

Last reviewed: 2026-12-07 by @d3vn0mi

The quality bar for sekaisen's Go code. Read it before writing code, and do not weaken it to make
a change pass; a change to this file is reviewed like any other change.

## Floor (always enforced)

- No new suppression without a reason on the same line: `//nolint` must name the linter and say
  why (`//nolint:gosec // the path is the pipeline's own folder`).
- No unimplemented stubs: `panic("not implemented")`, `// TODO` standing in for behaviour, an
  ignored error (`_ = f()` on a call that returns one, outside tests and with no comment).
- No skipped or deleted test without a reason in the commit message; `t.Skip` only for a missing
  external dependency (no Docker for the Postgres tests), never to get to green.
- No edited expected log in `conformance/cases/`; a case changes only after `docs/format.md` does.
- No frozen golden edited to match the code. `testdata/ts-golden/` and `testdata/ts-golden-src/`
  stay as recorded (`testdata/README.md`); a Go behaviour that differs from a golden is a named
  exception in the test that compares it, with its reason and the decision or pull request that
  allowed it. A golden changes only with the owner's approval, given in the pull request, and the
  commit message says why.
- No secrets in source, test data or fixtures.
- No AI or tool attribution in commits, pull requests, docs or comments.

## Enforced with numbers

| Dimension | Rule | Checked by | Runs at |
|-----------|------|-----------|---------|
| Format | No file needs formatting | `test -z "$(gofmt -l .)"` | every edit |
| Vet | Zero findings | `go vet ./...` | every edit |
| Lint | Zero findings from `.golangci.yml` | `golangci-lint run` | task end, CI |
| Tests | All pass under the race detector | `go test -race ./...` | task end, CI |
| Parity | Every frozen golden in `testdata/ts-golden/` reproduces, and the trees match their manifest | `go test ./...` (the golden tests and `internal/frozen`) | task end, CI |
| Conformance | 13/13 cases | `go test -race ./conformance/...` | task end, CI |
| Fuzz | No crash in 30 s per target | `go test ./format -run '^$' -fuzz '^FuzzLoad$' -fuzztime 30s`, `go test ./guard -run '^$' -fuzz '^FuzzParse$' -fuzztime 30s` | CI |
| Generated code | Up to date | `go generate ./... && git diff --exit-code` | CI |
| Coverage | Changed lines at least 80% covered | `go test -coverprofile=cover.out ./...` + `git diff -U0 <base>...HEAD -- '*.go' \| go run ./internal/covergate -profile cover.out -min 80` | CI |
| Dependencies | No known vulnerability reachable from the code | `go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...` | CI |

A check that fails while work is in progress blocks: the change is not handed back until it passes.
Task-end checks should finish within about 90 seconds; the Postgres and fuzz checks may run longer
in CI.

## Measured, not yet enforced

| Metric | Today | Direction |
|--------|-------|-----------|
| Package coverage | checks, diag, host, render, schema, scheduler, internal/jstext, internal/storedsn, internal/token, internal/fakeharness, store/memstore 100%; internal/brief 99.3%; internal/limits 99.1%; cli 97.0% (as measured on the default branch too); completion 98.4%; conformance 97.9%; format 97.1%; internal/fields 97.1%; store/storetest 96.8%; store/pgstore 96.0% (one timing-dependent statement; 96.2% on some runs, on the default branch too); simulate 95.1%; adapter/openclaw/internal/liveprobe/probe 95.0%; guard 94.8%; completion/mcpserver 94.5%; adapter/openclaw 93.2%; internal/covergate 91.4%; store/sqlitestore 91.7%; engine 91.3%; internal/pgdsn 90.0%; cmd/sekaisen-mcp 85.2% (its password check moved to internal/pgdsn); adapter/openclaw/internal/liveprobe 75.0%; cmd/sekaisen 71.4% (`main` itself, which exits, is not run in process); adapter, internal/docs and internal/frozen hold tests and types only, no statements | must not fall |

## Exceptions

| ID | Rule | Path | Reason | Owner | Expires |
|----|------|------|--------|-------|---------|
| — | | | | | |
