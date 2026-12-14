package firecracker

import "prison/internal/isolator/ocilayout"

func readImageConfig(layout string) (ocilayout.ImageConfig, error) {
	return ocilayout.ReadImageConfig(layout)
}
