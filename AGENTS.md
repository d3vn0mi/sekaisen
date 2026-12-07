# Working on sekaisen

sekaisen is a Go module. The port from TypeScript is done: the TypeScript build was removed and is
kept at the tag `ts-reference`. The specs in [`specs/`](specs) are the record of how each package
was designed; [`CONTRIBUTING.md`](CONTRIBUTING.md) has the set-up and the commands.

Read [`CONSTRAINTS.md`](CONSTRAINTS.md) before writing code. Do not weaken it to make a change pass.

The contract does not change: [`docs/format.md`](docs/format.md), the format-1 schema and
[`conformance/`](conformance). A conformance case changes only after the format reference does.

The goldens in `testdata/ts-golden/` and `testdata/ts-golden-src/` are frozen
([`testdata/README.md`](testdata/README.md)). Never edit one to match the code: a Go behaviour that
differs is a named exception in the test that compares it, and a golden changes only with the
owner's approval.
