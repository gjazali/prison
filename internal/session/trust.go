package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"prison/internal/atomicfile"
	"prison/internal/config"
	"prison/internal/plugin"
	"prison/internal/state"
)

const trustedConfigCopyMode = 0o600

func IsTrustedContent(record *state.ProjectRecord, content []byte) bool {
	if record == nil || record.TrustedConfigSHA256 == "" {
		return false
	}
	sum := sha256.Sum256(content)
	return record.TrustedConfigSHA256 == hex.EncodeToString(sum[:])
}

func (s *Session) TrustConfiguration(
	ctx context.Context, content []byte,
) (bool, error) {
	parsed, inmateNames, inmates, err := s.parseProjectConfiguration(content)
	if err != nil {
		return false, err
	}
	var record state.ProjectRecord
	if s.Record != nil {
		record = *s.Record
	} else {
		record = state.ProjectRecord{
			Path:    s.Directory,
			Created: time.Now(),
		}
	}
	digest := sha256.Sum256(content)
	hashHex := hex.EncodeToString(digest[:])
	record.TrustedConfigSHA256 = hashHex
	if err := s.Project.SaveRecord(&record); err != nil {
		return false, err
	}
	trustedCopyPath := s.Project.TrustedConfigCopy()
	if err := atomicfile.Write(
		trustedCopyPath, content, trustedConfigCopyMode); err != nil {
		return false, err
	}
	s.Record = &record
	s.ConfigPresent = true
	s.ConfigTrusted = true
	s.ConfigContent = content
	s.ConfigHash = hashHex
	s.Config = parsed
	s.InmateNames = inmateNames
	s.Inmates = inmates

	live, err := s.PushProfileIfAlive(ctx)
	if err != nil {
		s.Console().Warn(
			"cannot push updated profile to the running broker: %v", err)
		return false, nil
	}
	return live, nil
}

func (s *Session) PushProfileIfAlive(ctx context.Context) (bool, error) {
	client := s.BrokerControl()
	if client == nil {
		return false, nil
	}
	rpcCtx, cancel := context.WithTimeout(ctx, brokerReloadTimeout)
	defer cancel()
	if !client.Alive(rpcCtx) {
		return false, nil
	}
	if err := s.pushProfile(rpcCtx, client); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Session) syncConfigurationAndPush(
	ctx context.Context, content []byte,
) (bool, error) {
	parsed, inmateNames, inmates, err := s.parseProjectConfiguration(content)
	if err != nil {
		return false, err
	}
	s.Config = parsed
	s.InmateNames = inmateNames
	s.Inmates = inmates
	return s.PushProfileIfAlive(ctx)
}

func (s *Session) parseProjectConfiguration(
	content []byte,
) (*config.Project, []string, []*plugin.Inmate, error) {
	parsed, err := config.LoadProject(s.ConfigPath, content)
	if err != nil {
		return nil, nil, nil, err
	}
	inmateNames := config.ResolveInmates(s.Overrides, parsed, s.Global)
	inmates, err := s.Registry.Load(inmateNames)
	if err != nil {
		return nil, nil, nil, err
	}
	return parsed, inmateNames, inmates, nil
}
