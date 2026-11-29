// Package format loads pipeline definitions.
package format

// Definition is the normalised pipeline definition. It is empty, never nil,
// when the file does not parse or fails the schema.
type Definition struct{}

// Loaded is a definition together with where it came from.
type Loaded struct {
	File     string            // absolute path
	Dir      string            // directory of File
	Def      *Definition       // empty, never nil, when the file does not load
	Hash     string            // hex SHA-256 of the file and its briefs
	Briefs   map[string]string // brief path as written -> text
	Problems []string
}
