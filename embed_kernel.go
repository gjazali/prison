//go:build linux || darwin

package prison

import "embed"

//go:embed images/kernel
var KernelAssets embed.FS
