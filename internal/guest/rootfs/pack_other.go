//go:build !linux

package rootfs

import (
	"fmt"
	"io"
)

func Run(arguments []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "prison-guest: pack-rootfs is only supported on Linux")
	return 2
}
