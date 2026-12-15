package plugin

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"prison/internal/config"
)

// ReconcileMCP renders Prison-managed `[[mcp.servers]]` into the inmate's
// native MCP config file inside `persistedHome`, removing stale entries from
// `previouslyManaged` while preserving any manually added in-box MCP servers.
func ReconcileMCP(
	inmate *Inmate, persistedHome string,
	servers []config.MCPServer, previouslyManaged []string,
) ([]string, error) {
	if inmate == nil || inmate.MCP == nil {
		return nil, nil
	}
	var applicable []config.MCPServer
	for _, server := range servers {
		if server.IsEnabled() && server.AppliesTo(inmate.Name, inmate.Inmate.Aliases) {
			applicable = append(applicable, server)
		}
	}
	if len(applicable) == 0 && len(previouslyManaged) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(persistedHome, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", persistedHome, err)
	}
	destination, err := os.OpenRoot(persistedHome)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", persistedHome, err)
	}
	defer destination.Close()

	name := filepath.FromSlash(inmate.MCP.File)
	if inmate.MCP.Format == MCPFormatCodexTOML {
		return reconcileMCPTOML(destination, name, inmate.MCP.Key, applicable, previouslyManaged)
	}
	return reconcileMCPJSON(destination, name, inmate.MCP, applicable, previouslyManaged)
}

func reconcileMCPJSON(
	destination *os.Root, name string, spec *MCPTable,
	applicable []config.MCPServer, previouslyManaged []string,
) ([]string, error) {
	document, found, _, readNote := readJSONObject(destination.ReadFile, name)
	if !found && len(applicable) == 0 {
		return nil, nil
	}
	if !found && readNote != "" {
		return nil, fmt.Errorf("cannot update %s: %s", spec.File, readNote)
	}

	serversMap := ensureObjectAtPath(document, spec.Key)
	for _, oldName := range previouslyManaged {
		delete(serversMap, oldName)
	}
	managed := make([]string, 0, len(applicable))
	for _, server := range applicable {
		serversMap[server.Name] = renderMCPJSONEntry(spec.Format, server)
		managed = append(managed, server.Name)
	}
	if len(serversMap) == 0 {
		removeDotted(document, spec.Key)
	}

	if err := writeJSONObject(destination, name, document); err != nil {
		return nil, err
	}
	if len(managed) == 0 {
		return nil, nil
	}
	return managed, nil
}

func reconcileMCPTOML(
	destination *os.Root, name, dottedKey string,
	applicable []config.MCPServer, previouslyManaged []string,
) ([]string, error) {
	document := map[string]any{}
	data, err := destination.ReadFile(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("cannot read %s: %w", name, err)
	}
	if errors.Is(err, fs.ErrNotExist) && len(applicable) == 0 {
		return nil, nil
	}
	if len(data) > 0 {
		if _, err := toml.Decode(string(data), &document); err != nil {
			return nil, fmt.Errorf("%s is not valid TOML: %w", name, err)
		}
	}

	serversMap := ensureObjectAtPath(document, dottedKey)
	for _, oldName := range previouslyManaged {
		delete(serversMap, oldName)
	}
	managed := make([]string, 0, len(applicable))
	for _, server := range applicable {
		serversMap[server.Name] = renderMCPCodexEntry(server)
		managed = append(managed, server.Name)
	}
	if len(serversMap) == 0 {
		removeDotted(document, dottedKey)
	}

	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(document); err != nil {
		return nil, fmt.Errorf("cannot encode %s: %w", name, err)
	}
	if err := writeInside(destination, name, encoded.Bytes(), 0o600); err != nil {
		return nil, err
	}
	if len(managed) == 0 {
		return nil, nil
	}
	return managed, nil
}

func ensureObjectAtPath(document map[string]any, dotted string) map[string]any {
	segments := strings.Split(dotted, ".")
	current := document
	for _, segment := range segments {
		next, ok := current[segment].(map[string]any)
		if !ok {
			next = map[string]any{}
			current[segment] = next
		}
		current = next
	}
	return current
}

func renderMCPJSONEntry(format string, server config.MCPServer) map[string]any {
	switch format {
	case MCPFormatClaude:
		return renderMCPClaudeEntry(server)
	case MCPFormatCopilot:
		return renderMCPCopilotEntry(server)
	case MCPFormatOpenCode:
		return renderMCPOpenCodeEntry(server)
	default:
		return renderMCPStandardEntry(server)
	}
}

func renderMCPStandardEntry(server config.MCPServer) map[string]any {
	entry := map[string]any{}
	if server.IsRemote() {
		if server.Transport == config.MCPTransportSSE {
			entry["type"] = config.MCPTransportSSE
		}
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["headers"] = cloneStringMap(server.Headers)
		}
		return entry
	}
	entry["command"] = server.Command
	if len(server.Args) > 0 {
		entry["args"] = slices.Clone(server.Args)
	}
	if len(server.Env) > 0 {
		entry["env"] = cloneStringMap(server.Env)
	}
	return entry
}

func renderMCPClaudeEntry(server config.MCPServer) map[string]any {
	entry := map[string]any{}
	if server.IsRemote() {
		entry["type"] = server.EffectiveTransport()
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["headers"] = cloneStringMap(server.Headers)
		}
		return entry
	}
	entry["type"] = "stdio"
	entry["command"] = server.Command
	if len(server.Args) > 0 {
		entry["args"] = slices.Clone(server.Args)
	}
	if len(server.Env) > 0 {
		entry["env"] = cloneStringMap(server.Env)
	}
	return entry
}

func renderMCPCopilotEntry(server config.MCPServer) map[string]any {
	entry := map[string]any{
		"tools": []string{"*"},
	}
	if server.IsRemote() {
		entry["type"] = server.EffectiveTransport()
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["headers"] = cloneStringMap(server.Headers)
		}
		return entry
	}
	entry["type"] = "local"
	entry["command"] = server.Command
	if len(server.Args) > 0 {
		entry["args"] = slices.Clone(server.Args)
	}
	if len(server.Env) > 0 {
		entry["env"] = cloneStringMap(server.Env)
	}
	return entry
}

func renderMCPOpenCodeEntry(server config.MCPServer) map[string]any {
	entry := map[string]any{
		"enabled": true,
	}
	if server.IsRemote() {
		entry["type"] = "remote"
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["headers"] = cloneStringMap(server.Headers)
		}
		return entry
	}
	entry["type"] = "local"
	command := make([]string, 0, 1+len(server.Args))
	command = append(command, server.Command)
	command = append(command, server.Args...)
	entry["command"] = command
	if len(server.Env) > 0 {
		entry["environment"] = cloneStringMap(server.Env)
	}
	return entry
}

func renderMCPCodexEntry(server config.MCPServer) map[string]any {
	entry := map[string]any{}
	if server.IsRemote() {
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["http_headers"] = cloneStringMap(server.Headers)
		}
		return entry
	}
	entry["command"] = server.Command
	if len(server.Args) > 0 {
		entry["args"] = slices.Clone(server.Args)
	}
	if len(server.Env) > 0 {
		entry["env"] = cloneStringMap(server.Env)
	}
	return entry
}

func cloneStringMap(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	maps.Copy(out, values)
	return out
}
