# Prison

***Note:*** *Documentation on the architecture, and on Inmate writing, is in
progress and will be published soon.*

Easily run interactive sessions with any tools inside per-project micro-VMs, in
isolation from your machine.

There are plenty of use cases for Prison. The most notable one today (and the
original reason for Prison's development) is running AI-assisted interactive
coding tools without them having access to your entire computer's file system.

Prison makes doing that easier by automating all the work for micro-VM
maintenance, coding session management, file mounts, egress rules and
supervision, and even credentials handling.

A dedicated secrets manager in Prison protects your credentials, like your
signing keys and API keys, from the processes you chose to isolate inside it.
This way, your AI agents will be able to use them even though they can't read
their value directly.

This is done through a proxy system in Prison's networking architecture. See
[`docs/ARCHITECTURE.md`](https://github.com/gjazali/prison/blob/main/docs/ARCHITECTURE.md)
for more information on the architecture that enable the security of Prison.

Prison also has an ecosystem detector, which helps with installing the required
packages, executing setup commands, as well as determining the paths to ignore.
See [Prison Ecosystems](#prison-ecosystems) for more details.

When first-class integration is written for a specific tool to run in Prison,
that tool can be referred to as an **Inmate** (Claude Code is an example of an
inmate that is shipped with Prison). Prison uses Apple's
[`Virtualization.framework`](https://developer.apple.com/documentation/virtualization)
on macOS and Amazon's [Firecracker](https://firecracker-microvm.github.io/) on
Linux as the micro-VM back-end.

Inmates use a plugin system, so anyone can write their own and users can install
them easily.

The following Inmates are bundled with Prison:

- Claude Code: `prison claude-code` (alias: `prison claude`)
- Codex: `prison codex`
- Antigravity: `prison antigravity-cli` (alias: `prison agy`)
- Cursor: `prison cursor-cli` (aliases: `prison cursor-agent`, `prison agent`)
- GitHub Copilot: `prison copilot-cli` (alias: `prison copilot`)
- Kiro: `prison kiro-cli` (alias: `prison kiro`)
- OpenCode: `prison opencode`

## How Is Prison Different From Docker Sandboxes?

I started developing the proof-of-concept for Prison around August 2026 (with a
couple dozen Shell scripts stitched together). And back then, I was not aware
of Docker Sandboxes (which was released earlier), so Prison was developed
independently of it. The advantages of Prison, as of December 2026, roughly
boils down to these:

- Prison is fully open source under the
  [Apache 2.0 license](https://github.com/gjazali/prison/blob/main/LICENSE);
- it runs entirely locally without sign-ins and telemetry;
- it's generally tighter on security defaults (e.g., `sudo` disabled by
  default, `.git/hooks` and `.git/config` are mounted read-only, etc.);
- it has better portability for the local config, `prison.toml` (Prison's
  equivalent of `sbxenv.yaml`), as it is designed to live right inside the
  mounted project repository (Docker recommends keeping `sbxenv.yaml` containing
  hooks outside of writable mounted workspaces);
- it has a more granular secrets manager controls (security wise, it also
  issues per-host CAs restricted by critical X.509 `nameConstraints` over using
  just a single broad MITM root CA);
- clients inside Prison boxes work directly without proxy configuration (in
  other words, no proxy-awareness is needed); and
- it includes safety nets against destructive edits, history rewrites, and `git
  gc` in the form of checkpoints.

## Quick Start

### Installing Prison and Its Dependencies

You can install Prison with Homebrew (macOS on Apple Silicon and Linux on
`x86_64` or `arm64`):

```
brew install gjazali/tap/prison
```

On Debian-based Linux distributions (`amd64` and `arm64`), you can also install
Prison via APT:

```bash
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://apt.jazali.net/archive-keyring.gpg | sudo tee /etc/apt/keyrings/jazali.gpg >/dev/null
sudo tee /etc/apt/sources.list.d/jazali.sources >/dev/null <<'EOF'
Types: deb
URIs: https://apt.jazali.net
Suites: stable
Components: main
Signed-By: /etc/apt/keyrings/jazali.gpg
EOF
sudo apt-get update
sudo apt-get install -y prison
```

Or build it from source by cloning this repository:

```
git clone https://github.com/gjazali/prison.git ~/prison
cd ~/prison
make
sudo make install
```

#### macOS Dependencies

On Apple Silicon macOS, Prison uses the built-in `Virtualization.framework`
through its companion `prison-vz` helper (`virtiofs` for directory mounts and
`virtio-vsock` for broker and port forwarding). Building from source on macOS
requires Xcode Command Line Tools for `swiftc` and `codesign`.

Run `make kernel` before `make` to compile and embed the `arm64` guest Linux
kernel locally via Docker or Apple Container. ([Release
builds](https://github.com/gjazali/prison/releases) already embed the kernel.)

On the first `prison up` or `prison build`, Prison unpacks the kernel and
assembles its on-demand BuildKit builder initramfs under
`~/.prison/isolator/assets/`.

#### Linux Dependencies

On Linux, for Prison to work, the host machine will need:

- A CPU with KVM and access to `/dev/kvm` through the `kvm` group.
- [Firecracker](https://github.com/firecracker-microvm/firecracker/releases) on
  the `PATH`.
- A running [BuildKit](https://github.com/moby/buildkit) daemon. (Prison will
  find the rootless socket, the system socket, or the address in
  `BUILDKIT_HOST`.)
- `nfs-kernel-server` and `nftables` with `systemd`.

On Linux, `make` also builds the guest kernel, which may take a few minutes.

### Configuring a Project for Prison

A per-project configuration file by the name of `prison.toml` can be defined
to control Prison's behavior for that project specifically:

```toml
[prison]
inmates = ["claude-code"] # The inmates that are installed in the Prison box

[box]
sudo = true          # Whether or not root access inside the box will be allowed (default: false); this is required in order to use `sudo` in `[setup] commands` or `apt install` inside the box
ports = [8888, 4321] # A list of ports to publish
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
# These files will be ignored by Prison's checkpoints
ignore = [
  "*.log",
  "data/"
]

[egress]
# Processes inside Prison are allowed to access these hostnames
hosts = [
  "api.example.com",  # on port 80 and 443
  "example.org:8081", # on port 8081
  "example.net:*",    # on every port
]

[secrets]
# These define the credentials in the secrets manager that is needed by the box
require = [
  "umls-api-key" # The name is defined through `prison secret`
]

[environment]
PYTHON_VERSION = "3.11" # The environment variables the box will start with
```

Prison will run with its default behavior without this file. Every time this
file is updated, you will have to approve the edits by running:

```
prison trust
```

It's designed this way because the `prison.toml` is also mounted to the isolated
box, which means processes inside the box can change it. Prison will ignore
*everything* in `prison.toml` unless it's been trusted, even if the change is
just one value in one table.

Also note that every time you add to the `[prison] inmates` table, you'll need
to re-run `prison up` to update the list of inmates actually present in the box.
This is because the box image is determined by this set of enabled inmates.

To create or update `prison.toml` interactively instead of writing it by hand,
run:

```
prison config init
```

If you have an ecosystem catalog installed, it will also detect your project's
ecosystems automatically. (This is discussed in the next subsection.)

#### Prison Ecosystems

[Prison Ecosystems](https://github.com/gjazali/prison-ecosystems) is a catalog
of definitions that detect your project's languages and tooling and propose
`[box] shadow`, `[setup] commands`, `[checkpoint] ignore`, and `[egress] hosts`
entries automatically.

Inside a project directory, fetch the ecosystem catalog and then initialize:

```
prison ecosystem update prison ecosystem init
```

(Or, just let `prison config init` pick up the initialization.)

You can also inspect available ecosystems with `prison ecosystem list` or point
`prison ecosystem update` at your own Git repository or local catalog directory.

### Using Prison

To use Prison, enter the project directory you want Prison to isolate. And then,
run

```
prison up
```

to start the box. You can spawn a shell of the Prison box by using the command:

```
prison shell
```

To use an inmate inside the box, directly from the host
machine's terminal, run:

<pre>
prison <b><i>inmate_name</i></b>
</pre>

Find the valid Inmate names through:

```
prison inmate list
```

For each of these Inmates, you can get more details about them through:

<pre>
prison inmate show <b><i>inmate_name</i></b>
</pre>

If an Inmate requires authentication, initialize the secrets vault once and
store the Inmate's credential in it using `prison inmate auth set`:

```
prison secret init
prison inmate auth set claude-code --variable CLAUDE_CODE_OAUTH_TOKEN
prison up
prison claude
```

The snippet above sets the credentials for the `claude-code` Inmate (with
`claude` as its alias).

`CLAUDE_CODE_OAUTH_TOKEN` and `ANTHROPIC_API_KEY` are the credential names
listed by `prison inmate show claude-code`.

When you directly run:

```
prison inmate auth set
```

Prison will prompt you for the credential value interactively.

For an Inmate that only accepts one credential (such as `opencode`), you can
leave out `--variable`.

If you already have the key in a host environment variable, you can import it
with `--from-environment`:

```
prison inmate auth set claude-code --from-environment CLAUDE_CODE_OAUTH_TOKEN
```

When the host variable name matches one of the Inmate's accepted credentials,
`--variable` becomes optional. If the host variable has a different name,
then include both parameters:

```
prison inmate auth set claude-code --variable ANTHROPIC_API_KEY --from-environment WORK_ANTHROPIC_KEY
```

You can also pipe the credential on `stdin`.

The `unsafe-command` variant of `claude-code`
(`claude --dangerously-skip-permissions`) can be triggered through
`prison claude --yolo`.

#### Hostless Mode

To inspect untrusted code without putting its files on the host filesystem,
pass a source to `prison up`:

<pre>
prison up <b><i>git_repository_url</i></b>
prison up --unwrap <b><i>archive_file_download_link</i></b>
prison up <b><i>archive_file_path</i></b>
prison up <b><i>untrusted_directory_path</i></b>
prison up --empty --name <b><i>slug</i></b>
</pre>

With this, Prison will attach a sparse `ext4` disk at `/workspace` inside the
micro-VM and loads the source into that disk.

Prison saves downloaded and local files untouched inside `/workspace` by
default. Pass `--extract` to extract archives inside the box, or pass
`--unwrap` to extract an archive and unwrap a single top-level directory.

If you need to directly clone a local project, change into the project
directory and run:

<pre>
prison up --clone
</pre>

Hostless mode boxes will, by default, disable host checkpoints, default
published ports, and global MCP inheritance. Use `--port` or
`--allow-global-mcp` to enable them back.

From any working directory, you can target a hostless box using:

<pre>
prison shell --box <b><i>id</i></b>
prison claude --box <b><i>id</i></b>
prison verify --box <b><i>id</i></b>
</pre>

Other than it's project ID, the desired box can also be resolved by its full
name and its slug (given that it's unambiguous).

By design, there is no built-in command to move changes from a hostless box
back to a host project directory. (This is relevant if that box was created
using `--clone`.) But if for any reason, changes inside the box needs to be
brought over to the host, inside the host project directory, you can use:

<pre>
prison run 'git diff --binary' | git apply
</pre>

Or, to include new untracked files:

<pre>
prison run 'git add -N . && git diff --binary' | git apply
</pre>

To copy over individual files from inside the box, you can do something like:

<pre>
prison run 'cat <b><i>box_file_path</i></b>' > <b><i>host_file_path</i></b>
</pre>

And for directories:

<pre>
prison run 'tar -cf - <b><i>box_directory_path_1</i></b> <b><i>box_directory_path_2</i></b>' | tar -xf - -C <b><i>host_destination_path</i></b>
</pre>

### Managing Prison Boxes

You can list all the Prison boxes that are running through

```
prison list
```

and you can remove them by running

<pre>
prison rm <b><i>name</i></b>
</pre>

where `name` can be the full name listed by the `BOX` column from `prison list`
or simply its hash. This will destroy the particular box named in `name` but
its state directory will be kept underneath `~/.prison/`. To list the state
directories of Prison, run

```
prison list --state
```

To delete a state directory (alongside the Prison box, if hasn't been `rm`'d
independently yet), do

<pre>
prison rm --state <b><i>name</i></b>
</pre>

If you wish to only stop a box instead of destroying it, use the `down`
command:

<pre>
prison down <b><i>name</i></b>
</pre>

To reclaim disk space from superseded Prison images, the BuildKit image builder
cache, orphaned state directories (whose project folder no longer exists), and
unreferenced checkpoint blobs:

```
prison prune
```

Pass `--all` to also remove cached Prison images for projects that currently
have no box, `--dry-run` to preview what would be removed, or `--yes` to remove
orphaned state directories without prompting.

### Taking Checkpoints

Prison automatically records checkpoints on the current state of the worktree
before and after each Inmate session (whenever the worktree or local Git refs
changed). It will follow the contents of `.gitignore` by default.

Prison will keep up to 20 of those automatic checkpoints.

To manually save a checkpoint , simply do:

```
prison checkpoint take
```

The command `prison checkpoint` alone defaults to the `take` subcommand. You
can also include a label with the checkpoint using:

<pre>
prison checkpoint take --label <b><i>label</i></b>
</pre>

Listing all the checkpoints you've made is straightforward:

```
prison checkpoint list
```

To see what's changed in the worktree between the current state of the worktree
and a particular checkpoint, do:

<pre>
prison checkpoint diff <b><i>id</i></b>
prison checkpoint diff <b><i>from_id</i></b> <b><i>to_id</i></b> -- <b><i>path...</i></b>
</pre>

Drop the `id` part to compare the current worktree to the last checkpoint.
To go back to a checkpoint (or restore specific files from it), use the
`restore` subcommand:

<pre>
prison checkpoint restore <b><i>id</i></b>
prison checkpoint restore <b><i>id</i></b> <b><i>path...</i></b>
</pre>

To go back and forth by steps, do:

```
prison checkpoint back
prison checkpoint forward
```

To rename a checkpoint's label:

<pre>
prison checkpoint rename <b><i>id</i></b> <b><i>new_label</i></b>
</pre>

(Renaming an automatic checkpoint also promotes it to a manual checkpoint. This
means that will become permanent.)

And to forget a checkpoint, simply run:

<pre>
prison checkpoint remove <b><i>id</i></b>
</pre>

The `.git` directory is ignored by the checkpointing system by default.
Although, each checkpoint records `HEAD`, local Git refs (`refs/heads/*`,
`refs/tags/*`), and a host-side backup of the referenced commit objects in
order to protect against history rewrites or `git gc` inside the box.

To roll them back along with the, use the `--git` flag (and optionally
`--prune-refs` to delete branches or tags created after that checkpoint) to
`restore`, `back`, or `forward`:

<pre>
prison checkpoint restore <b><i>id</i></b> --git
prison checkpoint back --git
</pre>

### Using the Secrets Manager

The secrets manager exist so that processes inside Prison that needs credential
access can do their work without ever seeing the credentials themselves.

Most people would use the `route` mode with the `--intercept` flag, so your
project code doesn't have to change. Because Prison routes traffic
transparently, no proxy-awareness is needed by the client either
(proxy-awareness is like when Node.js needs `NODE_USE_ENV_PROXY=1` to be set
for proxies to work properly).

To use that mode specifically with your secrets, you can do something like

```
printf '%s' "$STRIPE_SECRET_KEY" | prison secret add stripe \
  --mode route \
  --upstream api.stripe.com \
  --path-prefix /v1/ \
  --header Authorization \
  --header-prefix 'Bearer ' \
  --intercept
```

which will pipe your Stripe key stored in `STRIPE_SECRET_KEY` into the secrets
manager. Now, anyime processes in the Prison box calls
`https://api.stripe.com/v1/*`, Prison will answer the `CONNECT` with a
certificate it created for that hostname, terminate the TLS, inject the header,
and forward the connection.

To actually have that work, you have to grant the box the ability to use that
secret first:

```
prison secret grant stripe
```

For other ways of using the secrets manager, please refer to
[`docs/SECRETS.md`](https://github.com/gjazali/prison/blob/main/docs/SECRETS.md).
