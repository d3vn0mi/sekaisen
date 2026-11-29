//go:build !unix

package format

import "os"

// openBriefFlags opens a brief for reading; without unix named pipes there
// is nothing an open could wait on.
const openBriefFlags = os.O_RDONLY
