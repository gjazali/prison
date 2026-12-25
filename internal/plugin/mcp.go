package plugin

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/BurntSushi/toml"

	"prison/internal/config"
)

type mcpRemoteTypeMode int

const (
	mcpRemoteTypeOmit mcpRemoteTypeMode = iota
	mcpRemoteTypeSSEOnly
	mcpRemoteTypeEffective
	mcpRemoteTypeFixedRemote
)

type mcpDialect struct {
	defaultKey      string
	remoteTypeMode  mcpRemoteTypeMode
	localType       string
	headersKey      string
	envKey          string
	combinedCommand bool
	includeAllTools bool
	includeEnabled  bool
	isTOML          bool
}

var mcpDialects = map[string]mcpDialect{
	MCPFormatStandard: {
		defaultKey:     "mcpServers",
		remoteTypeMode: mcpRemoteTypeSSEOnly,
		headersKey:     "headers",
		envKey:         "env",
	},
	MCPFormatClaude: {
		defaultKey:     "mcpServers",
		remoteTypeMode: mcpRemoteTypeEffective,
		localType:      "stdio",
		headersKey:     "headers",
		envKey:         "env",
	},
	MCPFormatCopilot: {
		defaultKey:      "mcpServers",
		remoteTypeMode:  mcpRemoteTypeEffective,
		localType:       "local",
		headersKey:      "headers",
		envKey:          "env",
		includeAllTools: true,
	},
	MCPFormatOpenCode: {
		defaultKey:      "mcp",
		remoteTypeMode:  mcpRemoteTypeFixedRemote,
		localType:       "local",
		headersKey:      "headers",
		envKey:          "environment",
		combinedCommand: true,
		includeEnabled:  true,
	},
	MCPFormatCodexTOML: {
		defaultKey:     "mcp_servers",
		remoteTypeMode: mcpRemoteTypeOmit,
		headersKey:     "http_headers",
		envKey:         "env",
		isTOML:         true,
	},
}

func defaultMCPKey(format string) string {
	if dialect, ok := mcpDialects[format]; ok {
		return dialect.defaultKey
	}
	return "mcpServers"
}

func mcpDialectFor(format string) mcpDialect {
	if dialect, ok := mcpDialects[format]; ok {
		return dialect
	}
	return mcpDialects[MCPFormatStandard]
}

// ReconcileMCP writes managed `[[mcp.servers]]` entries to the inmate MCP
// configuration file. It removes stale entries from `previouslyManaged` and
// keeps manual servers.
func ReconcileMCP(
	inmate *Inmate, persistedHome string,
	servers []config.MCPServer, previouslyManaged []string,
) ([]string, error) {
	if inmate == nil || inmate.MCP == nil {
		return nil, nil
	}
	var applicable []config.MCPServer
	for _, server := range servers {
		if server.IsEnabled() &&
			server.AppliesTo(inmate.Name, inmate.Inmate.Aliases) {
			applicable = append(applicable, server)
		}
	}
	if len(applicable) == 0 && len(previouslyManaged) == 0 {
		return nil, nil
	}
	destination, err := openPersistedRoot(persistedHome)
	if err != nil {
		return nil, err
	}
	defer destination.Close()

	spec := inmate.MCP
	name := filepath.FromSlash(spec.File)
	dialect := mcpDialectFor(spec.Format)
	if dialect.isTOML {
		return reconcileMCPDocument(
			destination, name, spec.Key, dialect, applicable, previouslyManaged,
			readTOMLObject, writeTOMLObject)
	}
	loadJSON := func(
		root *os.Root, path string,
	) (map[string]any, bool, error) {
		document, found, err := readJSONObject(root, path)
		if err != nil {
			return nil, false, fmt.Errorf("cannot update %s: %w", spec.File, err)
		}
		return document, found, nil
	}
	return reconcileMCPDocument(
		destination, name, spec.Key, dialect, applicable, previouslyManaged,
		loadJSON, writeJSONObject)
}

func reconcileMCPDocument(
	destination *os.Root, name, dottedKey string, dialect mcpDialect,
	applicable []config.MCPServer, previouslyManaged []string,
	load func(*os.Root, string) (map[string]any, bool, error),
	save func(*os.Root, string, map[string]any) error,
) ([]string, error) {
	document, found, err := load(destination, name)
	if err != nil {
		return nil, err
	}
	if !found && len(applicable) == 0 {
		return nil, nil
	}

	serversMap := ensureObjectAtPath(document, dottedKey)
	for _, oldName := range previouslyManaged {
		delete(serversMap, oldName)
	}
	managed := make([]string, 0, len(applicable))
	for _, server := range applicable {
		serversMap[server.Name] = renderMCPEntry(dialect, server)
		managed = append(managed, server.Name)
	}
	if len(serversMap) == 0 {
		removeDotted(document, dottedKey)
	}

	if err := save(destination, name, document); err != nil {
		return nil, err
	}
	if len(managed) == 0 {
		return nil, nil
	}
	return managed, nil
}

func readTOMLObject(
	destination *os.Root, name string,
) (map[string]any, bool, error) {
	data, found, err := readRegularFile(destination, name, name)
	if err != nil {
		return nil, false, err
	}
	document := map[string]any{}
	if !found {
		return document, false, nil
	}
	if len(data) > 0 {
		if _, err := toml.Decode(string(data), &document); err != nil {
			return nil, false, fmt.Errorf("%s is not valid TOML: %w", name, err)
		}
	}
	return document, true, nil
}

func writeTOMLObject(
	destination *os.Root, name string, document map[string]any,
) error {
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(document); err != nil {
		return fmt.Errorf("cannot encode %s: %w", name, err)
	}
	return writeInside(destination, name, encoded.Bytes(), 0o600)
}

func renderMCPEntry(
	dialect mcpDialect, server config.MCPServer,
) map[string]any {
	entry := map[string]any{}
	if dialect.includeAllTools {
		entry["tools"] = []string{"*"}
	}
	if dialect.includeEnabled {
		entry["enabled"] = true
	}
	if server.IsRemote() {
		switch dialect.remoteTypeMode {
		case mcpRemoteTypeSSEOnly:
			if server.Transport == config.MCPTransportSSE {
				entry["type"] = config.MCPTransportSSE
			}
		case mcpRemoteTypeEffective:
			entry["type"] = server.EffectiveTransport()
		case mcpRemoteTypeFixedRemote:
			entry["type"] = "remote"
		}
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry[dialect.headersKey] = maps.Clone(server.Headers)
		}
		return entry
	}
	if dialect.localType != "" {
		entry["type"] = dialect.localType
	}
	if dialect.combinedCommand {
		command := make([]string, 0, 1+len(server.Args))
		command = append(command, server.Command)
		command = append(command, server.Args...)
		entry["command"] = command
	} else {
		entry["command"] = server.Command
		if len(server.Args) > 0 {
			entry["args"] = slices.Clone(server.Args)
		}
	}
	if len(server.Env) > 0 {
		entry[dialect.envKey] = maps.Clone(server.Env)
	}
	return entry
}
