package cli

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// optionKind is how an option takes its value.
type optionKind int

const (
	boolOption   optionKind = iota // --name, never with a value
	stringOption                   // --name value or --name=value; the last one given wins
	listOption                     // a string option that keeps every value, in order
)

// optionSet names a command's options, each without its leading dashes.
type optionSet map[string]optionKind

// parsedArgs is a command line split into its options and positionals.
type parsedArgs struct {
	flags       map[string]bool
	values      map[string]string
	lists       map[string][]string
	positionals []string
}

// flag reports whether the boolean option name was given.
func (p parsedArgs) flag(name string) bool { return p.flags[name] }

// lookup returns the string option name's value and whether it was given.
func (p parsedArgs) lookup(name string) (string, bool) {
	v, ok := p.values[name]
	return v, ok
}

// value is the string option name's value, empty when it was not given.
func (p parsedArgs) value(name string) string { return p.values[name] }

// list is every value of the list option name, nil when none was given.
func (p parsedArgs) list(name string) []string { return p.lists[name] }

// parseArgs reads args as Node.js's util.parseArgs does in strict mode with
// positionals allowed, which the reference implementation's commands use:
// options may come before, between or after positionals; "--" ends them; a
// bare "-" is a positional; there are no short options. Go's flag package
// stops at the first positional and accepts single-dash long names, so it
// cannot read the same command lines. The first argument that breaks a rule
// is the error.
func parseArgs(args []string, opts optionSet) (parsedArgs, error) {
	p := parsedArgs{flags: map[string]bool{}, values: map[string]string{}, lists: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			p.positionals = append(p.positionals, args[i+1:]...)
			return p, nil
		case strings.HasPrefix(arg, "--"):
			name, value, inline := strings.Cut(arg[2:], "=")
			if name == "" {
				// "--=x" is an option named "=x", which Node.js reads the same way
				// (a single "=" only: "--=a=b" is its option "--" with the value "a=b").
				name, value, inline = arg[2:], "", false
			}
			kind, known := opts[name]
			if !known {
				return p, errors.New("unknown option --" + name)
			}
			if kind == boolOption {
				if inline {
					return p, errors.New("option --" + name + " takes no value")
				}
				p.flags[name] = true
				continue
			}
			if !inline {
				if i+1 == len(args) {
					return p, errors.New("option --" + name + " needs a value")
				}
				i++
				value = args[i]
				if optionLike(value) {
					return p, errors.New("option --" + name + " needs a value; to give one that starts with a dash, write --" + name + "=-x")
				}
			}
			if kind == listOption {
				p.lists[name] = append(p.lists[name], value)
			} else {
				p.values[name] = value
			}
		case optionLike(arg):
			// -x, and -ab, which would be -a and -b: no command has a short
			// option, so the first letter is unknown.
			_, size := utf8.DecodeRuneInString(arg[1:])
			return p, errors.New("unknown option -" + arg[1:1+size])
		default:
			p.positionals = append(p.positionals, arg)
		}
	}
	return p, nil
}

// optionLike reports whether s reads as an option rather than a value: it
// starts with a dash and is longer than one character.
func optionLike(s string) bool {
	return len(s) > 1 && s[0] == '-'
}
