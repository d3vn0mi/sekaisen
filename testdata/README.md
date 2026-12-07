# Frozen test data

`ts-golden/` and `ts-golden-src/` are the parity record of the Go packages. They are **frozen**: no
file in either tree changes, and the test in `internal/frozen` fails when one does.

- `ts-golden-src/` holds the hand-written inputs: broken definitions with neutral roles and `demo.`
  host names, broken simulation scripts, and the input tables. `briefs-escape/briefs/link.md` is a
  symbolic link out of its pipeline's folder; a checkout without symbolic links turns it into a plain
  file, and the guard reports it.
- `ts-golden/` holds what the TypeScript reference build said about every conformance pipeline,
  every pipeline fixture and every definition in `ts-golden-src/`, how it simulated every case and
  fixture script, and what it answered for the broken scripts, reset phrases and JSON texts. The Go
  tests compare their output with these files word for word.

The tests run from a git clone. The Go module zip, which the module cache holds, drops the
symbolic link, so `internal/frozen` fails there ("in the manifest but not in the tree").
`internal/docs` lists the tracked files with `git ls-files`, so it fails outside a clone. Both fail
rather than skip, by design.

`ts-golden/README.md` is generator output like the rest of its tree, and is frozen with it. It
describes the tree at the freeze tag: its "regenerate" instructions and its `src/` paths refer to
that commit, not to this one.

## The freeze

The goldens were last written by `scripts/ts-golden.mjs`, which exists only at the freeze tag
`ts-golden-final` (commit `5420da4`), the last commit with the TypeScript tree.

Before the TypeScript tree was removed, the goldens were regenerated once at that commit in a
scratch worktree and compared with the committed trees. The result was clean: the generator
rewrote all 487 files of `ts-golden/` and none differed. The run used Node v25.9.0 (npm 11.12.1,
V8 14.1.146.11-node.25, ICU 78.2, time-zone database 2026a). The Node
version that first wrote the goldens was not recorded.

## Regenerating by hand

Nothing in this tree regenerates the goldens. To check them against the reference again:

```sh
git worktree add <dir> ts-golden-final
cd <dir>
npm ci && npm run build && node scripts/ts-golden.mjs
diff -r <dir>/testdata/ts-golden <this checkout>/testdata/ts-golden
diff -r <dir>/testdata/ts-golden-src <this checkout>/testdata/ts-golden-src
```

Three kinds of row depend on the Node version: V8 writes the text after `invalid pattern: ` and
parses the ISO rows of `resets.json`, and ICU holds the time-zone data the zone rows read. A
difference there is recorded, not committed.

## The manifest

`ts-golden.sha256` lists every regular file and symbolic link under both trees, one line each,
`<sha256>  <path from the repository root>`, sorted by path as bytes. A symbolic link is hashed by
its target text and never followed. It was written once, from the repository root, by:

```sh
LC_ALL=C find testdata/ts-golden testdata/ts-golden-src \( -type f -o -type l \) -print |
  LC_ALL=C sort | while IFS= read -r f; do
    if [ -L "$f" ]; then h=$(printf %s "$(readlink "$f")" | sha256sum)
    else h=$(sha256sum < "$f"); fi
    printf '%s  %s\n' "${h%% *}" "$f"
  done > testdata/ts-golden.sha256
```

The test in `internal/frozen` walks both trees, hashes each entry the same way and compares the result
with the manifest: a changed file, a file not in the manifest and a manifest line with no file each
fail, naming the path, and so does a malformed or unsorted line. A constant in that test pins the
SHA-256 of the manifest itself,
`31aae6a21910b7e400fbff4402e75b565c88262933029724ca31430ce5d09626`. The test has no write mode.

## The rule

A frozen golden is never edited to match the code. A Go behaviour that differs from a golden is a
named exception in the test that compares it, with its reason and the decision or pull request that
allowed it. A golden changes only with the owner's approval, given in the pull request, and the
commit message says why. Such a change moves three things in one diff: the golden, its manifest
line and the pinned digest.

## Author

**d3vn0mi**, [github.com/d3vn0mi](https://github.com/d3vn0mi)
