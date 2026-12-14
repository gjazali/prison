//go:build !linux && !darwin

package prison

import "embed"

var KernelAssets embed.FS
