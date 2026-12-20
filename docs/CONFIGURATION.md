# Configuration

Prison reads two configuration files and two allowlist files, and all are
optional. There are also a number of environment variables used for
configuration.

## Configuration files

`~/.prison/config.toml` is is a global configuration file that all Prison
projects follow.

The local per-project version is just a `prison.toml` file placed at the root
directory of the project.

Those files and all the keys are optional. The `.prison` directory is
automatically created on the first `prison up`.

The global config accepts:

```toml
[prison]
inmates = ["claude-code"] # Which tools should be included in every box

[checkpoint]
pager = "less -R"        # The program used for long diffs
diff_tool = "delta"      # Custom diff renderer
auto = true              # Automatically record checkpoints before/after Inmate sessions
max_auto = 20            # Maximum automatic checkpoints kept per project (0 for unlimited)
gitignore = true         # Follow .gitignore and .git/info/exclude rules

[inmates.claude-code]
marketplaces = ["owner/repo"]
plugins = ["ponytail@repo"]

[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app/mcp"
secret = "linear-token"
```

While the local config accepts:

```toml
[prison]
inmates = ["claude-code"] # The inmates that are installed in the Prison box

[box]
cpus = 4             # The number of CPUs to use
memory = "8G"        # The amount of memory to use
workspace = "mount"  # "mount" for a host mount, or "hostless" for a guest disk
disk = "64G"         # Sparse ext4 workspace disk size in hostless mode
ports = [8888, 4321] # A list of ports to publish
sudo = true          # Whether or not root access inside the box will be allowed (default: false); this is required in order to use `sudo` in `[setup] commands` or `apt install` inside the box
shadow = [".venv"]   # Files and folder that will be kept out of the Prison box's worktree

[setup]
# These commands will run in the box right after it's created
commands = [
  "sudo apt-get update",
  "sudo apt-get -y install python3.11",
  "sudo apt-get -y install python3.11-venv",
  "python3.11 -m venv .venv",
]

[checkpoint]
auto = true       # Automatically record checkpoints before/after Inmate sessions
max_auto = 20     # Maximum automatic checkpoints kept per project (0 for unlimited)
gitignore = true  # Follow .gitignore and .git/info/exclude rules
# These files will be ignored by Prison's checkpoints
ignore = [
  "*.log",
  "data/"
]

[egress]
# Processes inside Prison can reach these hosts, IPs, or CIDRs
hosts = [
  "api.example.com",             # TCP on ports 80 and 443
  "example.org:8081",            # TCP on port 8081
  "example.net:*",               # TCP on every port
  "time.cloudflare.com:123/udp", # UDP on port 123
  "quic.example.com:443/any",    # TCP and UDP on port 443
  "10.0.0.0/24:53/udp",          # IPv4 CIDR over UDP port 53
  "[2001:db8::/32]:443/any",     # IPv6 CIDR over TCP and UDP
]

[secrets]
# These define the credentials in the secrets manager that is needed by the box
require = [
  "umls-api-key" # The name is defined through `prison secret`
]

[environment]
PYTHON_VERSION = "3.11" # The environment variables the box will start with

[inmates.claude-code]
marketplaces = ["owner/repo"]
plugins = ["ponytail@repo"]

[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app/mcp"
secret = "linear-token"
```

A local `prison.toml` will not work until it's trusted with `prison trust`.
Any changes made to that file afterwards will need `prison trust` again. To
trust without a prompt, use the `--yes` flag. If the broker is already running,
`prison trust` will immediately push the updated profile and egress allowlist to
it.

#### `[prison]`

##### `inmates`

This determines the tools that are included with a box. By default, it is empty.
The local version outranks the global version in `~/.prison/config.toml`. Tools
named in this key in the local set is not unioned with the global set.

Use `[prison] inmates = []` to not use the Inmates defined by the global set.

To pin an Inmate to a specific version (for Inmates that declare `version_arg`
under `[image]` in their `inmate.toml`), you can do:

```toml
[prison]
inmates = ["claude-code:1.0.50", "opencode:0.2.3"]
```

An Inmate can also list channel names under `[image] moving_tags` in its
`inmate.toml` (e.g., `latest`, `stable`).

To update an unpinned Inmate and refresh a moving tag, run:

<pre>
prison inmate update <b><i>inmate_name</i></b>
</pre>

To apply the update to all Inmates defined in the project:

<pre>
prison inmate update --all
</pre>

To re-sync host configuration files and `~/.prison/defaults/<inmate>/` for the
project's Inmates into the box:

<pre>
prison inmate sync <b><i>inmate_name</i></b>
</pre>

To sync all Inmates defined in the project:

<pre>
prison inmate sync --all
</pre>

Host configuration and global defaults are seeded once per Inmate per project
on the first `prison up`. Later host updates can be pulled explicitly with
`prison inmate sync`.

To inspect the global defaults directory (`~/.prison/defaults/<inmate>/`) whose
files are copied into every new box:

<pre>
prison inmate defaults <b><i>inmate_name</i></b>
</pre>

#### `[inmates.<name>]` (global and project)

This contains the plugins (and optional marketplaces) that will be installed
inside the box for an Inmate whose manifest defines `[plugins]` (like
`claude-code` or `opencode`):

```toml
[inmates.claude-code]
marketplaces = ["owner/repo"]
plugins = ["ponytail@repo"]

[inmates.opencode]
plugins = ["opencode-awesome"]
```

Global and per-project lists are unioned (global first).

CLI-based install commands run inside the box on `prison up` (after `[setup]
commands`) and on `prison setup`, and will be cached until the list changes or
`prison setup --force`.

#### `[[mcp.servers]]` (global and project)

This contains the configuration for box-safe MCP servers, the content of which
will be put into every enabled Inmate's native configuration (`.claude.json`,
`config/mcp_config.json`, `mcp.json`, `settings/mcp.json`, `mcp-config.json`,
`opencode.json`, `config.toml`) while preserving manually configured in-box
servers:

```toml
[[mcp.servers]]
name = "linear"
url = "https://mcp.linear.app/mcp"
transport = "http"             # "http" (default) or "sse"
secret = "linear-token"        # Prison vault `route` secret (recommended with `--intercept`)
headers = { "X-Team" = "core" }
inmates = ["claude-code"]      # optional; omit to target all enabled inmates

[[mcp.servers]]
name = "docs"
command = "npx"
args = ["-y", "@modelcontextprotocol/server-everything"]
env = { "LOG_LEVEL" = "info" }
secrets = ["docs-api"]         # optional; required Prison vault secrets
```

Things to note:

- Remote servers must use `https://` or an internal
  `http://<secret>.route.prison.internal/...` broker route.
- Prison will automatically add active remote HTTPS hosts to the project's
  egress allowlist.
- Credential headers (`Authorization`, `X-Api-Key`, etc.) cannot be set in
  `headers` when `secret` is specified. In that case, you would use a `route
  --intercept` secret in the vault.
- A project entry with the same `name` will replace a global entry. Set
  `enabled = false` in `prison.toml` to disable a globally defined server for a
  single project.

#### `[box]`

##### `cpus`

This is a number from 1 to 32, with the default being 4.

#### `memory`

This is a number with no leading zero followed by `M` or `G`, with the default
being `8G`.

##### `workspace`

This selects how Prison handles `/workspace`. The default is `"mount"`, which
shares the project directory with the box.

Set `"hostless"` to attach a dedicated sparse `ext4` disk inside the box.
Prison will copy the project directory into the disk on the first `prison up`.

Note that hostless mode will disable host checkpoints, default published ports,
and global MCP server inheritance. Use `--port` and `--allow-global-mcp` to
enable the respective features back.

##### `disk`

This sets the virtual size of the sparse `ext4` workspace disk in hostless
mode. It accepts a number with no leading zero followed by `M` or `G`, from
`64M` to `16384G`. The default is `64G`.

Increasing `disk` will resizes the filesystem on the next boot. Note that
existing workspace disks can't shrink.

##### `sudo`

This determines whether or not `sudo` privilege is granted inside the box, with
the default being `false`.

This must be `true` for commands under `[setup] commands` to run with `sudo`.

##### `ports`

This publises a guest port to `127.0.0.1` on the host machine. The default
publised ports are `3000`, `5173`, `8000`, and `8080`. Entries are between `1`
and `65535`. These guest ports are published on a block of four consecutive host
ports between `PRISON_PORT_BASE` and `PRISON_PORT_LIMIT`.

To have no ports published, use `[box] ports = []`.

Hostless mode doesn't publish ports by default. Pass `--port` to `prison up`
and set `[box] ports` in `prison.toml` to publish ports in hostless mode.

##### `shadow`

This lists directories (project-relative) that is not mounted from the project
worktree to the box worktree. Use this to list build outputs and dependencies,
e.g., `node_modules`, `.venv`, etc.

Paths in here cannot be absolute or use `..`. The `.git` directory cannot be
included here since Prison already mounts over a part of it.

### `[setup]`

##### `commands`

These are commands that run in order in the box after creation. You can run
`prison ecosystem init` to detect your project's ecosystems and have Prison
propose `[box] shadow`, `[setup] commands`, `[checkpoint] ignore`, and
`[egress] hosts` entries for `prison.toml`.

These commands will only run once per box. Use `prison setup --force` if you
ever need to re-run them. They also get re-run after a `prison rm` or
`prison up --recreate`. For installs that failed partway through, use
`prison setup`.

#### `[checkpoint]`

##### `pager` (global)

Diffs that are longer than the terminal will be piped to the pager defined here.
It falls back to `$PAGER`, then `less -R` if `less` is installed on the host.

To disable paging entirely, set `[checkpoint] pager = ""`. Without a pager, the
diff is not generated in full with per-file and per-page caps. To keep the
outputs full, use `prison checkpoint diff --full`.

##### `diff_tool` (global)

This names a renderer, such as `delta`, `diff-so-fancy`, and `bat`, which Prison
will use to display diffs. (Make sure these tools are in your `$PATH`.)

Prison does not page the output when these tools are used since they often
include their own pager.

This also sets the diff renderer for `prison trust`.

##### `ignore`

This lists the patterns that are left out of checkpoints.

Without a slash, a pattern will match any entry at any depth. E.g., `*.log` will
match `.log` files anywhere in the worktree. A leading slash will anchor the
pattern to the project root directory. A trailing slash restricts a pattern to
directories. Patterns cannot be absolute or use `..`, and cannot use wildcards
crossing a slash.

The built-in list already covers `.git`.

Directories under `[box] shadow` is included in `[checkpoint] ignore` by
default.

##### `auto` (global and project)

Controls whether Prison automatically records checkpoints before and after
interactive Inmate sessions (`prison <inmate_name>`) whenever the worktree or
local Git refs changed. Defaults to `true`. Project settings override the global
file.

##### `max_auto` (global and project)

Sets the maximum number of automatic checkpoints kept per project (`0` to
`10000`, default `20`; `0` disables automatic rotation). Manual checkpoints (and
any automatic checkpoint renamed with `prison checkpoint rename`) are never
removed by automatic rotation.

##### `gitignore` (global and project)

Controls whether checkpoints respect `.gitignore` files and `.git/info/exclude`.
Defaults to `true`. Set to `false` to include gitignored files (unless excluded
by `ignore` or `[box] shadow`).

#### `[egress]`

##### `hosts`

This lists the hostnames, IP addresses, and CIDR ranges that the box can
reach. This list is unioned with the built-in allowlist or the global
allowlist. Only through the broker can the box reach an Inmate's API
upstream. To let the box connect to the upstream directly, add the upstream
to this list.

Each entry accepts an optional `:port` or `:*` suffix and an optional `/tcp`,
`/udp`, or `/any` protocol suffix. Bare entries allow TCP on ports `80` and
`443`. Entries with `/udp` or `/any` must include `:port` or `:*`. Wrap IPv6
addresses and IPv6 CIDRs in `[` and `]`.

| Pattern                     | Covers                                       |
| --------------------------- | -------------------------------------------- |
| `example.com`               | TCP on ports `80` and `443`                  |
| `*.example.com`             | TCP to the domain and any subdomain          |
| `example.com:8443`          | TCP on port `8443`                           |
| `example.com:*`             | TCP on every port                            |
| `time.cloudflare.com:123/udp` | UDP on port `123`                          |
| `quic.example.com:443/any`  | TCP and UDP on port `443`                    |
| `10.0.0.0/24:53/udp`        | IPv4 CIDR over UDP on port `53`              |
| `[2001:db8::/32]:443/any`   | IPv6 CIDR over TCP and UDP on port `443`     |

Entries cannot contain schemes, paths, `@`, spaces, or tabs. A wildcard is
valid only as a leading `*.` on a hostname or a trailing `:*` port. And ports
must stay in the range `1` to `65535`.

The broker will always reject host loopback (`127.0.0.0/8`, `::1`), link-local
(`169.254.0.0/16`, `fe80::/10`), and unspecified (`0.0.0.0`, `::`) addresses,
even if a broader CIDR rule matches them. The broker will also block UDP on
hosts and ports that use TLS interception.

#### `[environment]`

In here, the keys are the variable names. Names can consist of letters, digits,
and underscores. They can start with either a letter or an underscore. The
values can be texts, numbers, or booleans; and they can't carry a tab or a
newline.

For the names, `PRISON_*` cannot be used. The trust store variables
`SSL_CERT_FILE`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`,
`CURL_CA_BUNDLE`, and `GIT_SSL_CAINFO` also cannot be used.

An Inmate can also declare its own `[environment]`, and when a name clashes with
the one there, this table wins.

#### `[secrets]`

##### `require`

This name the secrets that the project will need to work. The names are defined
when creating the secrets with `prison secret add <secret-name>`.

The secrets listed here still needs to be granted with
`prison secret grant <secret-name>`.

## Allowlist Files

`~/.prison/egress-allow` is a global allowlist file containing the hostnames
that a box can reach. When it's empty or absent, Prison falls back to the
built-in registries and source hosts. The presence of any rule this file
invalidates the built-in set.

The per-project version sits in `~/.prison/projects/<id>/egress-allow`. When the
global allowlist is empty or absent, the local config is unioned with the
built-in set. If a global allowlist is present, then the local config will be
unioned with it. The patterns in this file follows the rule of `[egress]`
[above](#egress).

### Managing egress during a session

Use `prison egress` to inspect or update allowed hosts live without restarting a
running box:

```
prison egress list
prison egress add api.example.com '*.docs.rs'
prison egress add --temp --ttl 30m downloads.example.org
prison egress add --local internal.example.net:8443
prison egress rm api.example.com
```

- By default, `prison egress add` appends to `[egress] hosts` in `prison.toml`,
  updates trust when `prison.toml` has no untrusted edits, and pushes the update
  live to the running broker and box.
- Pass `--temp` (and optionally `--ttl <duration>`) to allow hosts only in
  memory on the running broker without modifying `prison.toml`. Temporary rules
  are cleared when the box is stopped (`prison down` / `prison rm`) or when the
  broker restarts.
- Pass `--local` to write to `~/.prison/projects/<id>/egress-allow` instead of
  `prison.toml`.
- Full URLs (such as `https://docs.rs/tokio`) are normalized to host patterns.
- Pass `--box <box-or-id>` to target a project from outside its directory.

## Environment variables

These outrank all the config files. They are useful for one-off runs, like:

```
PRISON_MEMORY=16G prison up
```

Below is a list of all the available environment variables that overrides the
config files:

| Variable            | Overrides                       | Default                            |
| ------------------- | ------------------------------- | ---------------------------------- |
| `PRISON_INMATES`    | `inmates` in both files         | nothing                            |
| `PRISON_PAGER`      | `checkpoint.pager`              | `$PAGER` and `less`, in that order |
| `PRISON_DIFF_TOOL`  | `checkpoint.diff_tool`          | Prison's own diff tool             |
| `PRISON_CPUS`       | `box.cpus`                      | `4`                                |
| `PRISON_MEMORY`     | `box.memory`                    | `8G`                               |
| `PRISON_WORKSPACE`  | `box.workspace`                 | `mount`                            |
| `PRISON_DISK`       | `box.disk`                      | `64G`                              |
| `PRISON_SUDO`       | `box.sudo`, on only when `1`    | off (`0`)                          |
| `PRISON_PORTS`      | `box.ports`                     | `3000`, `5173`, `8000`, and `8080` |
| `PRISON_IMAGE`      | the resolved image              | resolved                           |
| `PRISON_FOUNDATION` | the image the base is built on  | per the manifest                   |

`PRISON_INMATES` and `PRISON_PORTS` are space-separated.

For `PRISON_FOUNDATION`, it overrides the `[image] foundation` value set by the
Inmates (if they're defined, that is; it's an optional key for them). This can
be something like `node:24-bookworm` and `debian:bookworm-slim`. This key exists
for runtimes that cannot be installed into the default image. When two Inmates
in the same project have a different `[image] foundation` values, the box will
refuse to build itself. Using this environment variable is a way to circumvent
that by forcefully equalizing the image used by both Inmates.

`PRISON_IMAGE` outranks everything and names the finished image. With this, the
`[image] foundation` and `PRISON_FOUNDATION` is not consulted. When you create
a box with this and that box lacks an Inmate's command, you will get a refusal.

The list of variables below have no config file equivalent. They are used to
tell Prison where to put things on the host machine:

| Variable             | Sets                              | Default                |
| -------------------- | --------------------------------- | ---------------------- |
| `PRISON_ROOT`        | the state root                    | `~/.prison`            |
| `PRISON_BOX`         | default `--box` target            | none                   |
| `PRISON_ECOSYSTEMS`  | local ecosystem catalog directory | `~/.prison/ecosystems` |
| `PRISON_DOMAIN`      | the suffix box hostnames get      | `prison`               |
| `PRISON_NETWORK`     | the network boxes attach to       | `prison`               |
| `PRISON_BROKER_PORT` | the port the broker binds         | `8787`                 |
| `PRISON_PORT_BASE`   | first host port used to publish   | `40000`                |
| `PRISON_PORT_LIMIT`  | last host port used to publish    | `40100`                |

`PRISON_PORT_BASE` and `PRISON_PORT_LIMIT` defines the range of ports on the
host machine that is mapped to the guest ports defined in `PRISON_PORTS`. The
host ports are mapped in order according to availability.

## See which configuration is used

Use `prison status` to see what's configurations are resolved for the current
project:

```
project  /Users/you/projects/example
box      example-4d4e34b88286.prison
state    /Users/you/.prison/projects/4d4e34b88286
network  prison
sudo     no
inmates  claude-code
secrets  none
status   absent
```

## Healthcheck

Use `prison doctor` to print out a healthcheck of Prison in its current
configuration.
