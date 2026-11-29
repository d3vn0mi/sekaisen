# Working on sekaisen

sekaisen is moving from TypeScript to Go. The plan, module by module, is in
[`specs/SPEC-go-port.md`](specs/SPEC-go-port.md); each module has its own spec beside it.

Read [`CONSTRAINTS.md`](CONSTRAINTS.md) before writing code. Do not weaken it to make a change pass.

The contract does not change: [`docs/format.md`](docs/format.md), the format-1 schema and
[`conformance/`](conformance). A conformance case changes only after the format reference does.
