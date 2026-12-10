package format

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/d3vn0mi/sekaisen/schema"
)

// ErrBriefOutside is what a brief reader returns, or wraps, for a brief that
// leads out of the pipeline's folder once links are followed. The loader
// reports it as "resolves outside the pipeline's folder"; any other error
// from the reader is "cannot be read".
var ErrBriefOutside = errors.New("brief resolves outside the pipeline's folder")

// Stage types the format keeps for a later version.
var reservedTypes = []string{"subpipeline", "parallel"}

// Names a placeholder reads as engine values, so no stage may use them.
var reservedStageIDs = []string{"run", "stage", "inputs"}

// supervisedStageID is reserved only in a definition that declares a
// supervisor: only there do the handoff placeholders read the hand-off, so
// a definition without one may still name a stage handoff.
const supervisedStageID = "handoff"

var reservedOutcomes = []string{"on_timeout", "on_exhausted", "on_cancel", "next"}

// Load reads and normalises the pipeline file at path and the briefs its
// agent stages name. Problems are returned in Loaded.Problems, all at once,
// not as an error; a file that does not parse or fails the schema yields an
// empty definition. The error is set only when the file itself cannot be
// read.
//
// A brief must stay inside the pipeline's folder: an absolute path or one
// that climbs out with ".." is refused before anything is read, and links
// are followed before the folder test, so a link cannot lead a brief out of
// the folder. The folder itself may sit under a link.
func Load(path string) (*Loaded, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs) //nolint:gosec // the caller names the pipeline file to load
	if err != nil {
		return nil, err
	}
	read, done := FolderReader(filepath.Dir(abs))
	defer done()
	return LoadBytes(abs, data, read)
}

// FolderReader returns the brief reader Load uses, for a caller of
// LoadBytes whose pipeline's briefs sit in the folder dir: it follows every
// link in a brief's path, returns ErrBriefOutside for a brief that then
// lies outside dir's own resolved path, and reads through an os.Root at
// that path, so a link swapped in after the test cannot lead the read out
// either. Joining dir and the path and reading the result would follow
// such a link out of the folder. A brief that is not a regular file, such
// as a named pipe, is an error. Call done once the load is over.
func FolderReader(dir string) (read func(rel string) ([]byte, error), done func()) {
	f := &folder{dir: dir}
	return f.read, f.close
}

// LoadBytes is Load for a file already read: data is the file at path, and
// readBrief returns a brief's bytes given its path as the file writes it.
// The loader calls readBrief only for a relative path that stays inside the
// pipeline's folder as written; a reader that follows links must refuse one
// that leads out with ErrBriefOutside. FolderReader is such a reader for a
// folder on the file system. A nil readBrief reads no brief, so
// every brief is a problem. The error is set only when path cannot be made
// absolute.
func LoadBytes(path string, data []byte, readBrief func(rel string) ([]byte, error)) (*Loaded, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	l := &Loaded{
		File:       abs,
		Dir:        filepath.Dir(abs),
		Briefs:     map[string]string{},
		Problems:   []string{},
		Source:     slices.Clone(data),
		BriefBytes: map[string][]byte{},
	}
	sum := sha256.Sum256(data)
	l.Hash = hex.EncodeToString(sum[:])

	parsed, err := DecodeYAML(data)
	if err != nil {
		l.Problems = append(l.Problems, "yaml: "+strings.TrimPrefix(err.Error(), "yaml: "))
		l.Def = emptyDefinition(nil)
		return l, nil
	}
	top, ok := parsed.(*Object)
	if !ok {
		l.Problems = append(l.Problems, ": must be object")
		l.Def = emptyDefinition(nil)
		return l, nil
	}
	doc, ext := splitExtensions(top)

	structural, err := schemaProblems(doc)
	if err != nil {
		structural = []string{"schema: " + err.Error()}
	}
	if len(structural) > 0 {
		l.Problems = append(l.Problems, structural...)
		l.Def = emptyDefinition(doc)
		return l, nil
	}

	def, problems := normalize(doc, ext, checkSchema)
	l.Def = def
	l.Problems = append(l.Problems, problems...)

	h := sha256.New()
	h.Write(data)
	for _, rel := range referencedBriefs(def) {
		if filepath.IsAbs(rel) || !isInside(l.Dir, filepath.Join(l.Dir, rel)) {
			l.Problems = append(l.Problems, fmt.Sprintf("brief %s: must be inside the pipeline's folder", rel))
			continue
		}
		text, err := readWith(readBrief, rel)
		if errors.Is(err, ErrBriefOutside) {
			l.Problems = append(l.Problems, fmt.Sprintf("brief %s: resolves outside the pipeline's folder", rel))
			continue
		}
		if err != nil {
			l.Problems = append(l.Problems, fmt.Sprintf("brief %s: cannot be read", rel))
			continue
		}
		l.Briefs[rel] = decodeUTF8(text)
		l.BriefBytes[rel] = slices.Clone(text)
		h.Write([]byte("\x00" + rel + "\x00"))
		h.Write(text)
	}
	l.Hash = hex.EncodeToString(h.Sum(nil))
	return l, nil
}

func readWith(readBrief func(string) ([]byte, error), rel string) ([]byte, error) {
	if readBrief == nil {
		return nil, fs.ErrNotExist
	}
	return readBrief(rel)
}

// folder reads briefs below one pipeline folder on the file system.
type folder struct {
	dir     string
	once    sync.Once
	realDir string
	root    *os.Root
	err     error
}

// read follows every link in the brief's path first, then requires the
// result to lie inside the folder's own resolved path. The file is read
// through an os.Root at that folder, so a link swapped in after the test
// still cannot lead the read outside.
func (f *folder) read(rel string) ([]byte, error) {
	f.once.Do(func() {
		if f.realDir, f.err = filepath.EvalSymlinks(f.dir); f.err == nil {
			f.root, f.err = os.OpenRoot(f.realDir)
		}
	})
	if f.err != nil {
		return nil, f.err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(f.dir, rel))
	if err != nil {
		return nil, err
	}
	if !isInside(f.realDir, resolved) {
		return nil, ErrBriefOutside
	}
	inner, err := filepath.Rel(f.realDir, resolved)
	if err != nil {
		return nil, err
	}
	// The file is opened once and checked through the open handle, so the
	// check and the read see the same file. Opening does not block
	// (openBriefFlags), so a named pipe swapped in cannot hold the load
	// up, and anything but a regular file is refused before it is read.
	file, err := f.root.OpenFile(inner, openBriefFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Only read from; closing it cannot lose data.
		_ = file.Close()
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("brief %s: %w", rel, errNotRegular)
	}
	return io.ReadAll(file)
}

// errNotRegular is what the folder reader returns for a brief that is not a
// regular file.
var errNotRegular = errors.New("not a regular file")

func (f *folder) close() {
	if f.root != nil {
		// Only a read was made through the root; closing it cannot lose data.
		_ = f.root.Close()
	}
}

// isInside reports whether target is dir or lies below it.
func isInside(dir, target string) bool {
	rel, err := filepath.Rel(dir, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// referencedBriefs lists the briefs the agent stages name, each once, in
// UTF-16 code unit order, the order the reference implementation sorts them
// in and so the order of their problems and of the hash.
func referencedBriefs(def *Definition) []string {
	var out []string
	for _, st := range def.Stages.All() {
		if a, ok := st.(*AgentStage); ok && !slices.Contains(out, a.Brief) {
			out = append(out, a.Brief)
		}
	}
	slices.SortFunc(out, compareUTF16)
	return out
}

// compareUTF16 orders strings by their UTF-16 code units, as JavaScript
// compares strings.
func compareUTF16(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

// decodeUTF8 turns brief bytes into text as the reference implementation
// does: each maximal invalid subsequence becomes one U+FFFD, following the
// WHATWG UTF-8 decoder. A byte order mark is kept.
func decodeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + 8)
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r != utf8.RuneError || size > 1 {
			sb.WriteRune(r)
			i += size
			continue
		}
		sb.WriteRune(utf8.RuneError)
		i += invalidPrefix(b[i:])
	}
	return sb.String()
}

// invalidPrefix is the length of the maximal subpart of a well-formed
// sequence at the start of b, which is not itself well formed: the bytes
// one U+FFFD stands for. It is at least 1.
func invalidPrefix(b []byte) int {
	lo, hi, need := byte(0x80), byte(0xBF), 0
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c >= 0xE0 && c <= 0xEF:
		need = 2
		switch c {
		case 0xE0:
			lo = 0xA0
		case 0xED:
			hi = 0x9F
		}
	case c >= 0xF0 && c <= 0xF4:
		need = 3
		switch c {
		case 0xF0:
			lo = 0x90
		case 0xF4:
			hi = 0x8F
		}
	default:
		return 1
	}
	n := 1
	for ; n <= need && n < len(b); n++ {
		if b[n] < lo || b[n] > hi {
			break
		}
		lo, hi = 0x80, 0xBF
	}
	return n
}

// compiledFormat is the format schema, compiled once: the document schema
// with stages checked by id only, and one schema per stage type.
type compiledFormat struct {
	top    *CompiledSchema
	stages map[string]*CompiledSchema
}

var formatSchemas = sync.OnceValues(func() (*compiledFormat, error) {
	v, err := DecodeYAML(schema.Format1())
	if err != nil {
		return nil, err
	}
	full, ok := v.(*Object)
	if !ok {
		return nil, errors.New("the format schema is not an object")
	}
	// Stages are validated one by one, for problems that name the stage;
	// the document schema still checks their ids.
	properties, _ := full.at("properties").(*Object)
	stagesShape := NewObject()
	if s, ok := properties.at("stages").(*Object); ok {
		for k, v := range s.All() {
			if k != "additionalProperties" {
				stagesShape.Set(k, v)
			}
		}
	}
	props := NewObject()
	for k, v := range properties.All() {
		props.Set(k, v)
	}
	props.Set("stages", stagesShape)
	topSchema := NewObject()
	for k, v := range full.All() {
		topSchema.Set(k, v)
	}
	topSchema.Set("properties", props)

	c := &compiledFormat{stages: map[string]*CompiledSchema{}}
	if c.top, err = CompileSchema(topSchema); err != nil {
		return nil, err
	}
	for t, kind := range stageKinds {
		wrapper := NewObject()
		wrapper.Set("$ref", refPrefix+kind.def)
		wrapper.Set("$defs", full.at("$defs"))
		if c.stages[t], err = CompileSchema(wrapper); err != nil {
			return nil, err
		}
	}
	return c, nil
})

// schemaProblems checks a document against the format schema and the rules
// the schema cannot say, one problem per violation, stages named. The error
// is set when a validation cannot finish; the loader then reports that alone.
func schemaProblems(doc *Object) ([]string, error) {
	c, err := formatSchemas()
	if err != nil {
		return nil, err
	}
	problems, err := c.top.Validate(doc, "")
	if err != nil {
		return nil, err
	}
	stages, _ := doc.at("stages").(*Object)
	supervised := doc.Has("supervisor")
	for id, v := range stages.All() {
		where := "/stages/" + id
		if slices.Contains(reservedStageIDs, id) || (supervised && id == supervisedStageID) {
			problems = append(problems, fmt.Sprintf("stage id %s is reserved", id))
		}
		stage, ok := v.(*Object)
		if !ok {
			problems = append(problems, where+": must be object")
			continue
		}
		t, given := stage.Get("type")
		name, isString := t.(string)
		if isString && slices.Contains(reservedTypes, name) {
			problems = append(problems, fmt.Sprintf("stage %s: type %s is reserved for a later format", id, name))
			continue
		}
		compiled, known := c.stages[name]
		if !isString || !known {
			text := "undefined"
			if given {
				text = jsonText(t)
			}
			problems = append(problems, fmt.Sprintf("stage %s: unknown type %s", id, text))
			continue
		}
		found, err := compiled.Validate(stage, where)
		if err != nil {
			return nil, err
		}
		problems = append(problems, found...)
		problems = append(problems, stageRules(id, stage)...)
	}
	return problems, nil
}

// stageRules are the rules the schema cannot say: reserved outcome names,
// gate kinds and wait kinds. A key written with a null value counts as
// present, as in the reference implementation.
func stageRules(id string, stage *Object) []string {
	var out []string
	outcomes, hasOutcomes := stage.at("outcomes").(*Object)
	for name := range outcomes.All() {
		if slices.Contains(reservedOutcomes, name) {
			out = append(out, fmt.Sprintf("stage %s: outcome name %s is reserved", id, name))
		}
	}
	t, _ := stage.at("type").(string)
	if t == "gate" {
		who, poll := stage.Has("who"), stage.Has("poll")
		switch {
		case who && poll:
			out = append(out, fmt.Sprintf("stage %s: a gate has either who: operator or poll, not both", id))
		case !who && !poll:
			out = append(out, fmt.Sprintf("stage %s: a gate needs who: operator or poll", id))
		}
		if poll && hasOutcomes && outcomes.Len() != 1 {
			out = append(out, fmt.Sprintf("stage %s: a poll gate declares exactly one outcome", id))
		}
	}
	if t == "wait" && stage.Has("for") == stage.Has("until") {
		out = append(out, fmt.Sprintf("stage %s: a wait has either for or until", id))
	}
	return out
}
