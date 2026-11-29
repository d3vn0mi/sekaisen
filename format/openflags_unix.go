//go:build unix

package format

import (
	"os"
	"syscall"
)

// openBriefFlags opens a brief without waiting: opening a named pipe for
// reading would otherwise block until a writer comes. A regular file reads
// as usual.
const openBriefFlags = os.O_RDONLY | syscall.O_NONBLOCK
