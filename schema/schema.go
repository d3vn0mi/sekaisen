// Package schema embeds the JSON Schema that defines pipeline format 1.
package schema

import _ "embed"

//go:embed format-1.json
var format1 []byte

// Format1 returns a copy of the format 1 schema document.
func Format1() []byte {
	return append([]byte(nil), format1...)
}
