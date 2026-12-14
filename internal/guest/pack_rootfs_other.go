//go:build !linux

package guest

import (
	"fmt"
	"io"
)

func runPackRootfs(arguments []string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "prison-guest: pack-rootfs is only supported on Linux")
	return 2
}
