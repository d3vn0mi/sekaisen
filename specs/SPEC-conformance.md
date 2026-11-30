# Spec: conformance — V1

Solution status: mandatory

Part of [the Go port](SPEC-go-port.md). Build step 2, and its gate. Ports
`test/conformance.test.ts`.

## Objective

Run every case of [the conformance suite](../conformance/README.md) against the Go runtime and
compare what it writes with `expected.jsonl`, line by line, exactly as the README's contract says.
The cases are data and stay unchanged: a disagreement between Go and a case is settled in
[`docs/format.md`](../docs/format.md) first, never by editing an expected log to match the code.

## Interface

The package holds the runner and its tests; nothing outside it imports them.

```go
// runCase loads dir/pipeline.yaml, parses dir/script.yaml, simulates, and returns the log lines
// and the final status line, each as the JSON the contract describes.
func runCase(ctx context.Context, dir string) ([][]byte, error)

// sameLine reports how got differs from want: key names, key order, values (numbers by value,
// strings exactly), and nothing about whitespace between tokens. Empty when they agree.
func sameLine(got, want []byte) string
```

## Behaviour

- **The case list is pinned.** A test reads `conformance/cases/`, keeps the folders, sorts them,
  and requires exactly `cancel`, `cancel-at-gate`, `continuation`, `fix-loop-cap`,
  `gate-timeout`, `happy`, `lost-retry`, `poll-gate`, `usage-pause`, so a missing folder cannot pass
  as 8 of 8. A new case means a new name here.
- **Each case** is a parallel subtest. It loads the pipeline with `format.Load` and requires no
  problems, parses the script with `simulate.ParseScript`, runs `simulate.Simulate` with the
  default options and requires no simulation problems.
- **Actual lines** are the `LogLine`s as marshalled by `simulate`, then
  `{"status":<status>,"elapsed_ms":<ms>}` with keys in that order. Nothing passes through a Go map.
- **Expected lines** are the lines of `expected.jsonl` that are not blank after trimming, as the
  reference's test reads them.
- **Comparison** walks both lines with `json.Decoder.Token` and compares the token streams: the
  same keys in the same order, the same values. Key order is part of the contract (the README's
  "The contract", and the reference's test checks `Object.keys` order), so an `outcome: null`, a
  missing key or `actor` written before `event` fails. The line counts must match.
- **A failure** names the case and the first line that differs, shows both lines, and ends with:
  `settle the difference in docs/format.md; never edit expected.jsonl to match the engine`.
- **A tripwire.** The test pins the SHA-256 of every file under each case. An edited case fails
  until the table in the test changes with it, so a changed case shows in review as a test change
  and an `Ask first` item.

## Success Criteria

- `go test -race ./conformance/...` passes all 9 cases, with no skip.
- The comparator's own tests fail on: keys in another order, `outcome` present as null, an extra
  or missing key, a changed value, one line more or fewer; and pass on whitespace differences.
- The suite finishes well inside the task-end budget of [`CONSTRAINTS.md`](../CONSTRAINTS.md).
- `conformance` imports `simulate` and `format` from the module, nothing else.

## Out of Scope (Deferred)

Running another runtime's binary against the cases (the README describes the procedure for that).
Moving the README's "Running a case" from the TypeScript engine to Go (step 7).
