package plugin

import (
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
)

func Describe(inmate *Inmate, w io.Writer) {
	field(w, "name", inmate.Name)
	describeAliases(w, inmate.Inmate.Aliases)
	if inmate.Problem != nil {
		field(w, "origin", describeOrigin(inmate))
		field(w, "problem", inmate.Problem.Error())
		return
	}
	field(w, "summary", inmate.Inmate.Description)
	field(w, "origin", describeOrigin(inmate))
	field(w, "approved", yesOrNo(inmate.Trusted))
	if inmate.Image.Foundation != "" {
		field(w, "foundation", inmate.Image.Foundation)
	}
	field(w, "dockerfile", inmate.Image.Dockerfile)
	if inmate.Image.VersionArg != "" {
		field(w, "version arg", inmate.Image.VersionArg)
	}
	if len(inmate.Image.MovingTags) > 0 {
		field(w, "moving tags", strings.Join(inmate.Image.MovingTags, ", "))
	}
	field(w, "command", inmate.Command.Run)
	if inmate.Command.Unsafe != "" {
		field(w, "unsafe", inmate.Command.Unsafe)
	}
	describeAuth(inmate.Auth, w)
	for _, guestPath := range inmate.Persist.Paths {
		field(w, "persist", guestPath)
	}
	for _, assignment := range inmate.EnvironmentAssignments() {
		field(w, "environment", assignment)
	}
	for _, host := range inmate.Egress.Hosts {
		field(w, "egress", host)
	}
	describeHostSummary(w, &inmate.Manifest)
	if inmate.Hooks.BoxCommand != "" {
		field(w, "box", inmate.Hooks.BoxCommand)
	}
	describePlugins(w, inmate.Plugins, true)
	describeMCP(w, inmate.MCP)
}

func approvalDescription(manifest *Manifest, fsys fs.FS) (string, error) {
	files, err := TreeFiles(fsys)
	if err != nil {
		return "", err
	}
	text := &strings.Builder{}
	field(text, "inmate", manifest.Inmate.Name)
	describeAliases(text, manifest.Inmate.Aliases)
	field(text, "summary", manifest.Inmate.Description)
	field(text, "command", manifest.Command.Run)
	describeApprovalAuth(manifest.Auth, text)
	if len(manifest.Egress.Hosts) > 0 {
		field(text, "egress", "adds "+strings.Join(manifest.Egress.Hosts, ", "))
	}
	if len(manifest.Persist.Paths) > 0 {
		field(text, "persists", strings.Join(manifest.Persist.Paths, ", "))
	}
	describeHostSummary(text, manifest)
	describePlugins(text, manifest.Plugins, false)
	describeMCP(text, manifest.MCP)
	fmt.Fprintf(text, "\nfiles\n")
	for _, name := range files {
		fmt.Fprintf(text, "  %q\n", name)
	}
	fmt.Fprintf(text, "\nThe Dockerfile is built as root in the box. "+
		"No inmate code runs on the host.\n")
	return text.String(), nil
}

func describeAliases(w io.Writer, aliases []string) {
	for _, alias := range aliases {
		field(w, "alias", alias)
	}
}

func describeAuth(auth *AuthTable, w io.Writer) {
	if auth == nil {
		return
	}
	if auth.Upstream != "" {
		field(w, "upstream", auth.Upstream+auth.PathPrefix)
	}
	describeAuthInterceptAndStub(auth, w)
	if auth.BaseURLVariable != "" {
		field(w, "base url", auth.BaseURLVariable)
	}
	if auth.TokenVariable != "" {
		field(w, "token", auth.TokenVariable)
	}
	for _, credential := range auth.Credentials {
		detail := fmt.Sprintf("%s in %s%s%s",
			credential.Variable, credential.Header,
			describePrefix(credential.Prefix),
			credentialExchangeNote(credential, "oauth via ", "exchanged via "))
		field(w, "credential", detail)
	}
	describeInBoxHosts(auth, w, "")
}

func describeApprovalAuth(auth *AuthTable, w io.Writer) {
	if auth == nil {
		return
	}
	variables := make([]string, 0, len(auth.Credentials))
	for _, credential := range auth.Credentials {
		label := credential.Variable +
			credentialExchangeNote(credential, "oauth: ", "exchange: ")
		variables = append(variables, label)
	}
	if auth.Upstream != "" {
		field(w, "upstream", fmt.Sprintf("%s, credential from %s",
			auth.Upstream, strings.Join(variables, ", ")))
	} else {
		field(w, "credentials", strings.Join(variables, ", "))
	}
	describeAuthInterceptAndStub(auth, w)
	describeInBoxHosts(auth, w, "adds ")
}

func describeAuthInterceptAndStub(auth *AuthTable, w io.Writer) {
	if hosts := describeInterceptHosts(auth); len(hosts) > 0 {
		field(w, "intercept", strings.Join(hosts, ", "))
	}
	if auth.PlaceholderTokenURL != "" {
		field(w, "oauth stub", auth.PlaceholderTokenURL)
	}
}

func describeInBoxHosts(auth *AuthTable, w io.Writer, prefix string) {
	if auth.InBox != nil && len(auth.InBox.Hosts) > 0 {
		field(w, "in-box", prefix+strings.Join(auth.InBox.Hosts, ", "))
	}
}

func credentialExchangeNote(
	credential Credential, oauthPrefix, exchangePrefix string,
) string {
	if credential.TokenURL != "" {
		return fmt.Sprintf(" (%s%s)", oauthPrefix, credential.TokenURL)
	}
	if credential.ExchangeURL != "" {
		return fmt.Sprintf(" (%s%s)", exchangePrefix, credential.ExchangeURL)
	}
	return ""
}

func describeHostSummary(w io.Writer, manifest *Manifest) {
	for _, line := range hostSummary(manifest) {
		field(w, "host", line)
	}
}

func describePlugins(
	w io.Writer, plugins *PluginsTable, includeMarketplace bool,
) {
	if plugins == nil {
		return
	}
	if includeMarketplace && plugins.MarketplaceCommand != "" {
		field(w, "marketplace", plugins.MarketplaceCommand)
	}
	if plugins.InstallCommand != "" {
		field(w, "plugins", plugins.InstallCommand)
	} else if plugins.JSONFile != "" {
		field(w, "plugins",
			fmt.Sprintf("%s (%s)", plugins.JSONFile, plugins.JSONPath))
	}
}

func describeMCP(w io.Writer, mcp *MCPTable) {
	if mcp == nil {
		return
	}
	field(w, "mcp", fmt.Sprintf("%s (%s, %s)", mcp.File, mcp.Key, mcp.Format))
}

func describeInterceptHosts(auth *AuthTable) []string {
	var hosts []string
	if auth.Intercept && auth.Upstream != "" {
		hosts = append(hosts, auth.Upstream)
	}
	hosts = append(hosts, auth.InterceptHosts...)
	return hosts
}

func describePrefix(prefix string) string {
	if prefix == "" {
		return ""
	}
	return fmt.Sprintf(" behind %q", prefix)
}

func describeOrigin(inmate *Inmate) string {
	if inmate.Bundled {
		return "bundled with prison"
	}
	origin := &strings.Builder{}
	fmt.Fprintf(origin, "installed at %s", inmate.Dir)
	url, ref := inmate.Origin()
	if url != "" {
		fmt.Fprintf(origin, ", from %s", url)
	}
	if ref != "" {
		fmt.Fprintf(origin, " at %s", ref)
	}
	return origin.String()
}

func hostSummary(manifest *Manifest) []string {
	host := manifest.Host
	var lines []string
	if len(host.Copy) > 0 {
		lines = append(lines, fmt.Sprintf("copies %s from %s",
			strings.Join(host.Copy, ", "), host.Root))
	}
	var edited []string
	for _, operation := range host.JSON {
		if !slices.Contains(edited, operation.To) {
			edited = append(edited, operation.To)
		}
	}
	if len(edited) > 0 {
		lines = append(lines, "edits "+strings.Join(edited, ", "))
	}
	var read []string
	for _, source := range host.Environment {
		read = append(read, fmt.Sprintf(
			"%s from %s of %s", source.Name, source.Path, source.From))
	}
	slices.Sort(read)
	if len(read) > 0 {
		lines = append(lines, "reads "+strings.Join(read, ", "))
	}
	return lines
}

func field(out io.Writer, key, value string) {
	fmt.Fprintf(out, "%-11s %s\n", key, value)
}

func yesOrNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
