package state

import "time"

const (
	WorkspaceModeMount    = "mount"
	WorkspaceModeHostless = "hostless"
)

// ProjectRecord is the contents of `project.json`.
type ProjectRecord struct {
	Path                   string              `json:"path"`
	Slug                   string              `json:"slug,omitempty"`
	Source                 string              `json:"source,omitempty"`
	WorkspaceMode          string              `json:"workspace_mode,omitempty"`
	Seeded                 bool                `json:"seeded,omitempty"`
	AllowGlobalMCP         bool                `json:"allow_global_mcp,omitempty"`
	Created                time.Time           `json:"created"`
	TrustedConfigSHA256    string              `json:"trusted_config_sha256,omitempty"`
	PortBlock              int                 `json:"port_block,omitempty"`
	PortBlockSize          int                 `json:"port_block_size,omitempty"`
	SetupSignature         string              `json:"setup_signature,omitempty"`
	InmatePluginsSignature string              `json:"inmate_plugins_signature,omitempty"`
	SeededInmates          []string            `json:"seeded_inmates,omitempty"`
	ManagedPlugins         map[string][]string `json:"managed_plugins,omitempty"`
	ManagedMCP             map[string][]string `json:"managed_mcp,omitempty"`
	Box                    *BoxShape           `json:"box,omitempty"`
}

func (r *ProjectRecord) IsHostlessMode() bool {
	return r != nil && r.WorkspaceMode == WorkspaceModeHostless
}

func (r *ProjectRecord) IsHostlessProject() bool {
	return r != nil && r.Path == "" && r.IsHostlessMode()
}

// ClaimedPortBlockSize returns the recorded port block size or infers it from
// contiguous `Box.Ports`. It returns 0 when the size is unknown.
func (r *ProjectRecord) ClaimedPortBlockSize() int {
	if r == nil || r.PortBlock == 0 {
		return 0
	}
	if r.PortBlockSize > 0 {
		return r.PortBlockSize
	}
	if r.Box != nil && len(r.Box.Ports) > 0 &&
		portsMatchContiguousBlock(r.Box.Ports, r.PortBlock) {
		return len(r.Box.Ports)
	}
	return 0
}

func portsMatchContiguousBlock(ports [][2]int, base int) bool {
	for index, pair := range ports {
		if pair[0] != base+index {
			return false
		}
	}
	return true
}

// BoxShape records the values that a box was created with. Each port pair
// holds a host port and then a guest port.
type BoxShape struct {
	Image     string   `json:"image"`
	CPUs      int      `json:"cpus"`
	Memory    string   `json:"memory"`
	Sudo      bool     `json:"sudo"`
	Network   string   `json:"network"`
	Workspace string   `json:"workspace,omitempty"`
	Disk      string   `json:"disk,omitempty"`
	Shadow    []string `json:"shadow,omitempty"`
	Ports     [][2]int `json:"ports,omitempty"`
	Inmates   []string `json:"inmates,omitempty"`
}

// Profile is the contents of `profile.json`, which the broker reads.
type Profile struct {
	Inmates []InmateRoute `json:"inmates"`
	Egress  []string      `json:"egress"`
	Written time.Time     `json:"written"`
}

type InmateRoute struct {
	Name                string           `json:"name"`
	Upstream            string           `json:"upstream,omitempty"`
	Intercept           bool             `json:"intercept,omitempty"`
	InterceptHosts      []string         `json:"intercept_hosts,omitempty"`
	PlaceholderTokenURL string           `json:"placeholder_token_url,omitempty"`
	PathPrefix          string           `json:"path_prefix,omitempty"`
	Credentials         []CredentialSpec `json:"credentials,omitempty"`
}

type CredentialSpec struct {
	Variable    string `json:"variable"`
	Header      string `json:"header"`
	Prefix      string `json:"prefix,omitempty"`
	TokenURL    string `json:"token_url,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	ExchangeURL string `json:"exchange_url,omitempty"`
}
