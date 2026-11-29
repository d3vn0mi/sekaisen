// Package raw holds the pipeline document's shapes as the format 1 schema
// describes them, generated from schema/format-1.json. The loader decodes a
// stage into these before it normalises it.
package raw

//go:generate go run github.com/atombender/go-jsonschema@v0.24.1 --only-models --tags json --capitalization ID -p raw -o raw_gen.go ../../../schema/format-1.json
