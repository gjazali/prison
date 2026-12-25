package config

var globalSchema = schemaFromStruct(Global{})

// GlobalPrison is the global `[prison]` table.
type GlobalPrison = PrisonConfig

// GlobalCheckpoint holds global checkpoint settings. A nil field means that
// the key is absent. An empty string turns pager or diff_tool off.
type GlobalCheckpoint struct {
	Pager     *string `toml:"pager"`
	DiffTool  *string `toml:"diff_tool"`
	Auto      *bool   `toml:"auto"`
	MaxAuto   *int    `toml:"max_auto"`
	Gitignore *bool   `toml:"gitignore"`
}

type Global struct {
	Prison     GlobalPrison            `toml:"prison"`
	Checkpoint GlobalCheckpoint        `toml:"checkpoint"`
	Inmates    map[string]InmateConfig `toml:"inmates"`
	MCP        MCPConfig               `toml:"mcp"`
}

// LoadGlobal returns an empty Global when the file is missing.
func LoadGlobal(path string) (*Global, error) {
	global := &Global{}
	found, err := decodeFile(path, global, globalSchema)
	if err != nil {
		return nil, err
	}
	if !found {
		return global, nil
	}
	if err := global.validate(); err != nil {
		return nil, unusable(path, err)
	}
	return global, nil
}

func (global *Global) validate() error {
	if err := validateSharedSections(
		global.Prison, global.Checkpoint.MaxAuto, global.Inmates, global.MCP,
	); err != nil {
		return err
	}
	if global.Checkpoint.Pager != nil {
		err := requireSingleLine("checkpoint.pager", *global.Checkpoint.Pager)
		if err != nil {
			return err
		}
	}
	if global.Checkpoint.DiffTool != nil {
		err := requireSingleLine(
			"checkpoint.diff_tool", *global.Checkpoint.DiffTool)
		if err != nil {
			return err
		}
	}
	return nil
}
