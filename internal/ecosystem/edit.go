package ecosystem

import "prison/internal/config"

type ProposeOptions struct {
	SkipDocs bool
}

// ProposeProjectConfig returns the proposed `prison.toml` content and whether
// any changes are made. Existing comments and unrelated keys are preserved.
func ProposeProjectConfig(
	existing []byte, detection *Detection, options ProposeOptions,
) (proposed []byte, changed bool, err error) {
	if detection == nil {
		return existing, false, nil
	}
	egressHosts := proposedEgressHosts(detection, options.SkipDocs)
	if len(detection.Shadow) == 0 && len(detection.SetupCommands) == 0 &&
		len(detection.CheckpointIgnore) == 0 && len(egressHosts) == 0 {
		return existing, false, nil
	}
	return config.ApplyProjectPatch(existing, config.ProjectPatch{
		AddShadow:        detection.Shadow,
		AddSetupCommands: detection.SetupCommands,
		AddIgnore:        detection.CheckpointIgnore,
		AddEgressHosts:   egressHosts,
	})
}

func proposedEgressHosts(detection *Detection, skipDocs bool) []string {
	hosts := append([]string(nil), detection.EgressHosts...)
	if !skipDocs {
		hosts = append(hosts, detection.EgressDocs...)
	}
	return hosts
}
