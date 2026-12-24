package console

import (
	"os"
	"testing"
)

func TestTerminalSizeHandlesTypedNilFallback(t *testing.T) {
	var nilFile *os.File
	_, _, _ = TerminalSize(nilFile)
}
