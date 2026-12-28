# sbx guide

sbx lets an agent create a Linux machine, use it, and throw it away. Each sandbox is a Firecracker microVM restored from a snapshot of a booted template. It has its own kernel, a writable disk, a desktop you can watch, and internet access, and it cannot reach the host or the LAN. The design follows the decision in [the sandbox evaluation](../research/agent-sandbox-isolation.md).

```sh
id=$(sbx create --view)                # a fresh machine in tens of milliseconds, its screen in a small window
sbx cp ./app $id:app
sbx exec $id 'cd app && pnpm install && pnpm test'
sbx exec -d $id 'cd app && pnpm dev --port 5173'
sbx expose $id 5173                    # http://sbx-host:30000
sbx rm $id
```

[The architecture doc](architecture.md) explains the design, with diagrams of every flow.

`sbx --help` is written for agents: every command has examples, `create` prints only the ID, `exec` exits with the command's own exit code, and read commands take `--json`. To give an agent sbx, install the CLI where it runs and copy `skill/sbx/` to `~/.claude/skills/`, which Claude Code and Grok both read.

## Requirements

The sbx host is any x86_64 Linux machine with `/dev/kvm`: a desktop or server on bare metal, or a VM with nested virtualization, such as a cloud instance that offers it or a VM on Proxmox. The installer handles Debian and Ubuntu. On other distributions it lists the commands to install first.

The CLI runs on macOS and Linux and only needs to reach the host over HTTP. The host can be the same machine. A Mac cannot be the host yet; [#16](https://github.com/kjj6198/agent-sandbox/issues/16) tracks what it would take.

## Install

On the sbx host, as root:

```sh
curl -fsSL https://github.com/kjj6198/agent-sandbox/releases/latest/download/install.sh | sudo bash
```

The installer downloads the release bundle, installs packages and Firecracker, installs the bundle's prebuilt guest kernel, starts `sbxd`, and builds the `default` and `browser` templates (about 5 minutes). Settings go before `bash`, as in `curl ... | sudo SBX_DATA_DISK=/dev/sdb bash`.

| Setting | Meaning |
|---|---|
| `SBX_VERSION` | Release tag to install, such as `v0.1.0`. By default the latest release |
| `SBX_DATA_DISK` | Block device to format as XFS for `/var/lib/sbx`. Without it sbx uses the root filesystem |
| `SBX_PUBLIC_HOST` | Host name in URLs of exposed ports. By default it is the name the client used to reach the API |
| `SBX_REBUILD=1` | Rebuild templates that already exist |

On XFS or Btrfs, each sandbox's disk is a reflink of the template's. On other filesystems it is a sparse copy, which takes 3 ms for a fresh template and longer for snapshot templates with many written files.

### With Docker

On a Linux host with `/dev/kvm` and Docker, sbxd can run in a container instead, which leaves the host's packages, firewall, and services alone:

```sh
docker run -d --name sbx --privileged --restart unless-stopped \
  -p 7070:7070 -p 30000-30099:30000-30099 \
  -v sbx-data:/var/lib/sbx -v sbx-etc:/etc/sbx -v sbx-images:/var/lib/containers \
  ghcr.io/kjj6198/agent-sandbox
docker logs -f sbx                     # the first start builds the templates, about 5 minutes
docker exec sbx cat /etc/sbx/token | sbx login http://localhost:7070
```

`docker compose up -d` in a checkout does the same and builds the image if it cannot pull it. Sandboxes, templates, the token, and environments live in the volumes, so they survive a new image. Stopping the container stops its sandboxes.

The container is privileged because sbxd creates network namespaces, nftables rules, and jailed Firecracker processes. A privileged container is not a security boundary, so give it the same trust as a host install. Its sandboxes are isolated the same way. `sbx expose` uses ports 30000 to 30099 here, set in `deploy/docker/sbxd.json`, because Docker starts a proxy process for every published port.

### From a checkout

With Go installed, `make install` builds the binaries and runs the same installer, which then builds the guest kernel itself (about 3 more minutes):

```sh
make install                                   # on the sbx host itself
make install HOST=me@sbx-host                  # or from another machine, over ssh
make install HOST=me@sbx-host INSTALL_ENV=SBX_DATA_DISK=/dev/sdb
```

Every step is idempotent and can run alone, for example `make install HOST=me@sbx-host STEPS=sbx` to update the binaries. Sandboxes keep running across an sbxd restart.

### The CLI

On each machine that runs agents, macOS or Linux:

```sh
curl -fsSL -o ~/.local/bin/sbx "https://github.com/kjj6198/agent-sandbox/releases/latest/download/sbx-$(uname -s)-$(uname -m)"
chmod +x ~/.local/bin/sbx
ssh sbx-host sudo cat /etc/sbx/token | sbx login http://sbx-host:7070
sbx status
```

`go install github.com/kjj6198/agent-sandbox/cmd/sbx@latest` or `make cli` builds it instead.

`SBX_URL` and `SBX_TOKEN` override the saved login, which is useful for agents in containers.

Clients need TCP 7070 for the API and 30000 to 30999 for `sbx expose`. If the host runs a firewall such as ufw, or sits behind a cloud security group, open those ports to your clients only.

[deploy/proxmox](../deploy/proxmox/README.md) runs sbx in an isolated VM on Proxmox, with its own firewall and a port forward from the Proxmox host.

## Watching a sandbox

Every sandbox has a 1280x800 desktop: an X server that serves VNC inside the guest, with openbox, a dark wallpaper, a dock at the bottom (browser, files, terminal), and a terminal window already open. Commands get `DISPLAY=:0`, so any GUI program an agent starts appears there. Right-click the desktop for a terminal, a browser, or files.

fcitx5 handles Japanese and Chinese input: Mozc for Japanese, Chewing (Zhuyin) for Traditional Chinese, and Pinyin for Simplified Chinese. Ctrl+Space turns it on and off, and Ctrl+Shift+Space moves to the next input method. It starts off, so keys type plain ASCII. `fcitx5-remote -s mozc` (or `chewing`, `pinyin`, `keyboard-us`) switches from a command.

`sbx view ID`, or `sbx create --view`, opens a small window at the top right of your screen with a live view. It starts in watch mode, so a stray click cannot disturb the agent; click "Watching" to take over the mouse and keyboard. The viewer is a page served by the CLI on 127.0.0.1, embedding [noVNC](https://github.com/novnc/noVNC), and it reaches the screen through the same API tunnel as `sbx forward`. It opens as an app window of Chrome, Edge, Brave, or Chromium, and falls back to a tab in your default browser.

The viewer runs in the background, so an agent's `sbx create --view` returns at once. It exits a minute after its window closes or its sandbox is removed, and watching does not keep an idle sandbox alive.

Sound from the sandbox's browser and desktop apps routes to a virtual PulseAudio sink (`sbx_out`) and streams on demand from guest port `5901` (`ws://127.0.0.1:5901/audio`, Opus by default with PCM fallback). The viewer starts muted; click "Audio off" in the bottom bar to listen. Existing templates built before audio support must be rebuilt to include PulseAudio and `sbx-audio`:

```sh
sbx template build default /usr/local/share/sbx/templates/default --memory 8192 --warmup sbx-desktop
sbx template build browser /usr/local/share/sbx/templates/default --warmup sbx-browser
sbx template build ubuntu /usr/local/share/sbx/templates/ubuntu --memory 8192 --warmup sbx-desktop   # build after default
```

Drop files on the viewer window to copy them into the sandbox's `~/Downloads`, where a browser's file picker finds them. Folders need zipping first.

### Rendering the screen elsewhere

`sbx screenshot ID` saves the desktop as an image another program can render, attach, or hand to a vision model, without a VNC connection:

```sh
sbx screenshot $id                     # ./sbx-$id.png
sbx screenshot $id - > screen.png      # or the bytes on stdout
sbx screenshot --width 640 --json $id thumb.png
curl -H "Authorization: Bearer $SBX_TOKEN" \
  "http://sbx-host:7070/v1/sandboxes/$id/screenshot?format=jpeg&width=800" > screen.jpg
```

A running viewer serves the same image without the API token, so a web page can show a live-ish screen by polling it, or embed the real live view. The viewer's URL carries a random token of its own, so use the URL `sbx view --no-open` prints:

```sh
sbx view --no-open --listen 127.0.0.1:7681 $id   # http://127.0.0.1:7681/TOKEN/
```

```html
<img src="http://127.0.0.1:7681/TOKEN/screenshot.png" alt="sandbox screen">
<iframe src="http://127.0.0.1:7681/TOKEN/?controls=0" width="640" height="400"></iframe>
```

`screen.json` beside them reports the image's size and those URLs. To render from another machine, serve the viewer beyond loopback with `--listen 0.0.0.0:7681` and put the machine's address in the URL. The token is the viewer's only key and travels as plain HTTP: anyone who learns the URL can watch and take over, so keep it on trusted networks and prefer the token-checked API elsewhere.

## Agents over MCP

`sbx mcp` is an MCP server on stdin and stdout, for agents that work through tools rather than a shell:

```sh
claude mcp add sbx -- sbx mcp
```

| Tools | What they do |
|---|---|
| `sandbox_create`, `sandbox_list`, `sandbox_remove`, `exec` | Lifecycle and commands, as in the CLI |
| `click`, `move_mouse`, `drag`, `scroll`, `type_text`, `press_key` | Operate the desktop and return the screen once it settles |
| `screenshot` | Look again after waiting |
| `request_secret` | Ask the user for a password or code in the viewer window |
| `view` | Open the viewer window |

Every screen action returns the screen after the action. The server keeps a VNC connection open and its own copy of the screen current, so it knows when the screen last changed. After an action it waits up to a second for a change, then until the screen has been still for 300 ms, at most 5 s in total. If nothing changed it says so and sends no image, which saves the agent about 1,400 tokens per call. A screen action takes 300 to 700 ms against a LAN host.

`type_text` presses keys for ASCII and pastes everything else through the VNC clipboard, then empties the clipboard. Keystrokes for characters outside the keyboard map are unreliable: Xvnc binds them to spare keycodes and reuses those, and Chromium typed 日 for 京 after the keycode had moved on.

### Signing in for the user

An agent that needs the user's password, for example to sign in to Google in the sandbox's browser, calls `request_secret`. The viewer window opens if it is not already open and shows a masked field with the agent's reason. The value stays in the memory of the `sbx mcp` process, under a name the agent chose, until the process exits. The agent then calls `type_text {"secret": "google.password"}`, and the value reaches the sandbox only as input. It is never in a tool result, so it stays out of the agent's context, the transcript, and the provider's logs.

The screen is not filtered. A secret typed into a field that shows its text appears in the next screenshot, so agents are told to type secrets only into password fields. A full Google sign-in with a real account has not been tried. Google's sign-in page accepts the typed address, but Google may refuse a browser it considers automated, and the `browser` template's Chromium runs with its DevTools port open.

The viewer page can drive the sandbox and answer secret prompts, so its URL carries a random token. Other web pages the user opens cannot guess the address.

### Apps by name with cua-driver

`sbx mcp` sees the screen as pixels. The default template also has [cua-driver](https://github.com/trycua/cua/tree/main/libs/cua-driver), an MCP server that runs inside the sandbox and reads the accessibility tree of the apps on its desktop, so an agent can open a menu by its name instead of its position:

```sh
claude mcp add cua -- sbx exec -i $id cua-driver mcp
```

`sbx-desktop` also starts cua-driver's daemon, so its tools work from a shell in the sandbox without setup:

```sh
cua-driver call list_windows
echo '{"pid":1234}' | cua-driver call get_window_state
```

Starting the daemon turns on the desktop's accessibility, which Chromium and GTK programs check only when they start. A program started before it shows cua-driver only its window title, with `degraded: true`; restart that program.

Its click and typing tools need `"delivery_mode": "foreground"`. The default background mode keeps a person's pointer free, which a sandbox does not need, and it types through a virtual keyboard that Xvnc cannot add. In the `browser` template, start it as `cua-driver mcp --grant existing-profile` so its browser tools may attach to the open Chromium. The template turns off cua-driver's telemetry.

## Templates

| Template | Content |
|---|---|
| `default` | Debian 13, Node.js 24 with pnpm, Go 1.27, Python 3.13 with uv, build-essential, git, ripgrep, jq, ffmpeg, ImageMagick, Chromium, cua-driver, Noto CJK fonts (Japanese, Traditional and Simplified Chinese, Korean) and emoji, Japanese and Chinese input methods, Claude Code, Codex, the GitHub CLI, the 1Password CLI and browser extension, and the desktop. 2 vCPUs, 2 GiB memory, 16 GiB disk |
| `browser` | The same image with Chromium already open on the desktop, its DevTools protocol on port 9222 |
| `ubuntu` | Not built by `install.sh`. Ubuntu 24.04 with the tools of a boat.dev machine: everything in `default`, with Google Chrome as `chromium` (same profile directory), plus Rust, Ruby 4, PHP 8.4 with Composer, Java 11 with Maven and Gradle, Kotlin, Scala 3 with sbt, .NET 8, Elixir, R, Bun, Deno, Poetry, clang, opencode, pi, and the HinaCode server |

Commands run as `user` (uid 1000, passwordless sudo) in `/home/user`. Versions are pinned at the top of `templates/default/Dockerfile` and `templates/ubuntu/Dockerfile`.

The `ubuntu` template copies Node.js, Go, the agent CLIs, the 1Password CLI, and the desktop from the `default` image, so build it after `default`:

```sh
sbx template build ubuntu /usr/local/share/sbx/templates/ubuntu --warmup sbx-desktop
```

A sandbox of it can run as a remote [HinaCode](https://github.com/hinadev-ai/hinacode) machine. Nothing routes into a sandbox, so it binds to loopback and is reached through HinaCode's relay, which dials out. Start the server after create, never in a template warmup, or every clone would share one machine id and pairing token:

```sh
id=$(sbx create ubuntu --ttl 0)        # relay traffic is not sbx activity, so turn off the idle timeout
sbx exec -d $id 'hinacode serve --host 127.0.0.1 --relay >~/hinacode.log 2>&1'
sbx exec $id 'sleep 10; cat ~/hinacode.log'   # the relay sign-in URL, then the pairing URLs
sbx exec $id hinacode pair             # print the pairing URLs again
```

Sign in to the agent CLIs inside the sandbox (`sbx exec -it $id claude`) before starting threads. Its threads and worktrees live on the sandbox's disk and go away with `sbx rm`.

To drive the browser from outside, and watch it:

```sh
id=$(sbx create browser --view)
sbx forward $id 9222 &
# Playwright: chromium.connectOverCDP('http://127.0.0.1:9222')
```

Make your own template from any Debian or Ubuntu based Dockerfile, or save a prepared sandbox:

```sh
sbx template build myapp ./my-template-dir --memory 4096 --warmup 'sbx-desktop && cd /srv && ./start-db'
sbx snapshot $id repo-ready          # memory, processes, and files of a running sandbox
sbx create repo-ready
sbx fork $id                         # the same, as a one-off clone
```

`--warmup` runs in the booted VM before the snapshot, so whatever it starts is already running in every sandbox. Images based on `templates/default` get a desktop by running `sbx-desktop` there.

### 1Password

Every template has the 1Password CLI, `op`, and the 1Password extension pinned in the browser's toolbar. Both start signed out.

To sign `op` in, store a [service account](https://developer.1password.com/docs/service-accounts/) token in an environment. The agent can then read every vault that account can, so give the account only the vaults the agent needs:

```sh
sbx env set base OP_SERVICE_ACCOUNT_TOKEN
sbx exec $id 'op read op://VAULT/ITEM/password'
```

Sign in to the extension in the viewer window. While it is unlocked, anything that drives the browser can use it too. Do not `sbx snapshot` a sandbox after signing in, or every sandbox made from that template has your account.

The extension is in the default profile, `~/.config/chromium`. Playwright and Puppeteer start new profiles with background networking off, so those do not get it.

## Parts

| Part | Where it runs | What it does |
|---|---|---|
| `sbx` | where agents run | CLI. Talks HTTP to sbxd with a bearer token, serves the screen viewer, and serves MCP with `sbx mcp` |
| `sbxd` | sbx host | Daemon. Restores sandboxes, builds templates, publishes ports, removes idle sandboxes |
| `sbx-agent` | inside every sandbox | PID 1. Builds the root filesystem, then serves exec, files, and TCP over vsock |
| `templates/default` | sbx host | Dockerfile of the default image |
| `templates/ubuntu` | sbx host | Dockerfile of the Ubuntu image, built on top of the default image |
| `kernel/` | sbx host | Guest kernel config and build script |
| `deploy/` | sbx host | Installer and systemd unit. `deploy/docker` holds the container image's entrypoint and config, `deploy/proxmox` the optional Proxmox setup |
| `skill/sbx/SKILL.md` | where agents run | Skill for Claude Code, Grok, and other agents that read `~/.claude/skills` |

## How a sandbox is made

A template is a directory under `/var/lib/sbx/templates/NAME`:

| File | Content |
|---|---|
| `rootfs.ext4` | The image, attached read-only to every sandbox |
| `upper.ext4` | A sparse writable disk, mounted as the overlay's upper layer |
| `vmstate`, `mem` | The Firecracker snapshot of the booted guest |

`sbx template build` turns a Dockerfile into a template. podman builds the image, the image is exported to `rootfs.ext4` with `sbx-agent` as init, a microVM boots it, `--warmup` runs, and the VM is snapshotted once its free memory has stopped changing for 2 seconds. Whatever the warmup started keeps loading after it returns, and every page touched after the snapshot is copied into each clone: snapshotting the desktop mid-startup cost every sandbox 70 MiB.

`sbx create` then:

1. Takes a network namespace that sbxd prepared ahead of time.
2. Creates a jail directory with hard links to the template's `rootfs.ext4`, `vmstate`, and `mem`, plus a copy of `upper.ext4` that costs only the blocks the sandbox writes.
3. Starts Firecracker through the jailer, as its own unprivileged user, chrooted into the jail, in the namespace.
4. Loads the snapshot. Memory is mapped privately from `mem`, so clones share the template's pages through the page cache and pay only for pages they write.
5. Sends the agent the current time and the sandbox's hostname, because a restored guest keeps the snapshot's clock.

The jail matters for more than isolation: a snapshot records file paths, and the chroot gives every clone the same paths.

### Network and isolation

Every clone has the same guest IP, MAC, and tap name, because they are copies of one snapshot. Each lives in its own network namespace with an identical tap and a permanent neighbor entry. The namespace NATs the guest to a unique veth address, and the host NATs that to the internet. The lab measured 30 s outages with a changed MAC and a 1 s ARP wait without the neighbor entry.

sbxd's nftables table `inet sbx` drops anything a sandbox sends to the host or to private, link-local (including cloud metadata at 169.254.169.254), or multicast ranges, and all IPv6. Docker and ufw set the iptables FORWARD policy to DROP, so sbxd also adds accept rules for sandbox traffic there; the private ranges stay blocked by its own table. Other firewalls, such as firewalld, must allow forwarding from the `sbxv*` interfaces.

Nothing can connect into a sandbox's network. `sbx expose`, `sbx forward`, and `sbx view` tunnel connections through the agent over vsock, so a server inside may listen on localhost.

### Egress allowlist

By default a sandbox reaches the whole internet, so code inside it can send whatever it reads anywhere. `--allow` limits it to the hosts you name, and `--offline` cuts it off:

```sh
id=$(sbx create --allow github.com,codeload.github.com --allow '*.npmjs.org')
sbx exec $id 'curl https://example.com'
# curl: (6) Could not resolve host: example.com
# sbx: the sandbox's egress allowlist blocked example.com. ...
sbx allow $id example.com              # takes effect for new connections at once
sbx run --offline -- python3 untrusted.py
```

The rules live in the sandbox's network namespace, outside the VM, so nothing in the guest can opt out, not even root. The namespace sends the guest's DNS, HTTP, and HTTPS to sbxd's egress listener (port 7071) and drops everything else. sbxd answers DNS only for allowed names, whichever resolver the guest asks. It relays a connection only after reading the host name from the HTTP `Host` header or the TLS SNI, and it dials that name itself, refusing private addresses. TLS stays end to end; sbxd never sees the content. A failed `sbx exec`, or an `exec` tool call over MCP, ends with a line naming what was blocked, and `sbx inspect` lists the last 20 blocked hosts.

This is the network half of [Anthropic's sandbox-runtime](https://github.com/anthropics/sandbox-runtime), moved from inside the sandbox to outside the VM. Its limits carry over. A host on the list can carry data out, and so can a CDN that serves other sites under an allowed name (domain fronting). DNS queries for allowed subdomain patterns reach those domains' name servers. Only ports 80 and 443 pass, so `git` over SSH and QUIC do not; HTTP clients fall back to TCP. sbxd hides HTTPS DNS records so browsers do not use Encrypted Client Hello, which would hide the real host name.

The allowlist guards against code in the sandbox, not against whoever holds the API token: `sbx allow` changes it. A sandbox created without `--allow` cannot be restricted later. Forks keep their parent's allowlist.

### Environments

An environment is a named set of variables and files stored on the sbx host, so a client can start a sandbox that is already signed in to Claude Code, Codex, or GitHub without holding the secrets itself. New sandboxes start with the one named `base` when it exists:

```sh
sbx env set base CLAUDE_CODE_OAUTH_TOKEN GH_TOKEN      # a bare NAME copies it from your shell
sbx env file base ~/.codex/auth.json --to /home/user/.codex/auth.json
sbx env ls                                             # names and paths, never values
id=$(sbx create)                                       # starts with base
id=$(sbx create --env-name none)                       # starts without any
```

Each environment is `/etc/sbx/environments/NAME.json`, mode 0600 in a 0700 directory. Values and file contents never leave sbxd: the API lists variable names and file paths only. At create, sbxd passes the variables to the agent with the rest of the sandbox's environment and writes the files, owned by `user` with their mode, before it answers. A command sees the template's defaults, overridden by the environment's variables, then by `create --env`, then by `exec --env`. A sandbox keeps the environment it started with, so changes apply to sandboxes created later.

A fork keeps its parent's environment. `sbx snapshot` refuses a sandbox that started with one, because a template would keep the secrets for every sandbox created from it. Deleting the files and variables first would not be enough: each process in the sandbox inherited the variables, and programs copy credentials into their own memory and caches, which the snapshot also saves. Prepare templates in a sandbox created with `--env-name none`.

A guest that escapes Firecracker and its jail is a process on the host. For a second wall, run sbx in a VM whose own firewall blocks the LAN, as the Proxmox setup does.

## Measured

On a Proxmox VM with 8 vCPUs and 8 GiB of memory on an i5-13400F, so with nested virtualization. Sandboxes use the default template, 2 vCPUs and 2 GiB.

| What | Result |
|---|---|
| `sbx create`, request to guest agent answering | 32 to 42 ms |
| 10 `sbx create` at once | 54 to 106 ms each |
| Memory held by an idle sandbox, desktop included | 5 MiB, plus what it writes |
| Memory held by an idle `browser` sandbox | about 48 MiB |
| `sbx snapshot` | 1.0 s |
| `sbx fork` | 2.2 s |
| Cold boot during a template build, launch to agent answering | 270 ms |
| Playwright `connectOverCDP` from the LAN, new page, screenshot, navigate to example.com | 0.5 s |

## API

sbxd serves HTTP on port 7070. Every request needs `Authorization: Bearer <token from /etc/sbx/token>`.

| Method and path | Body | Answer |
|---|---|---|
| `GET /v1/status` | | host capacity |
| `GET /v1/sandboxes?label=KEY=VALUE` | | list of sandboxes, only those with every given label |
| `POST /v1/sandboxes` | `{"template", "ttl", "env", "egress": {"allow"}, "environment", "labels"}` | the sandbox |
| `GET`, `PATCH`, `DELETE /v1/sandboxes/{id}` | `PATCH`: `{"ttl", "egress": {"allow"}}` | |
| `POST /v1/sandboxes/{id}/exec` | `{"script", "env", "cwd", "user", "timeout", "detach", "stdin", "tty"}` | frame stream, see `internal/proto/exec.go` |
| `GET`, `PUT /v1/sandboxes/{id}/files?path=&user=` | tar | tar |
| `GET /v1/sandboxes/{id}/tcp?port=` | | `101 Switching Protocols`, then raw TCP. Port 5900 is VNC; port 5901 is the guest audio WebSocket (`/audio?encoding=opus\|pcm`) |
| `GET /v1/sandboxes/{id}/screenshot?format=png\|jpeg&width=` | | the desktop as one image, size in `X-Screen-Width` and `X-Screen-Height` |
| `POST /v1/sandboxes/{id}/ports` | `{"port"}` | `{"port", "host_port", "url"}` |
| `DELETE /v1/sandboxes/{id}/ports/{port}` | | |
| `POST /v1/sandboxes/{id}/snapshot` | `{"name"}` | the template |
| `POST /v1/sandboxes/{id}/fork` | | the new sandbox |
| `GET /v1/templates` | | list of templates |
| `POST /v1/templates/{name}?cpus=&memory_mib=&disk_gib=&warmup=` | tar of the build context | frame stream of the build log |
| `DELETE /v1/templates/{name}` | | |
| `GET /v1/environments` | | `[{"name", "vars": [NAME], "files": [{"path", "mode"}]}]`, never values |
| `PUT /v1/environments/{name}` | `{"vars": {NAME: VALUE}, "files": {PATH: {"content": base64, "mode": "0600"}}}` | the environment, as listed |
| `DELETE /v1/environments/{name}` | | |

`labels` is a string map for the client's own bookkeeping, such as `{"app": "hinacode", "thread": "t1"}`, so it can find its sandboxes again after it restarts. Up to 32, with keys of letters, digits, `.`, `_`, `/`, and `-`, and values up to 256 bytes. They are set at create, kept across sbxd restarts, and copied by fork.

`PUT /v1/environments/{name}` creates the environment or merges into it like a JSON merge patch, so a `null` variable or file removes it. Up to 128 variables of 32 KiB and 32 files of 256 KiB, at absolute, clean guest paths. `"environment"` on create defaults to `base` when it exists; `"none"` starts without one.

Durations are strings such as `"30m"` or `"2d"`. `"0"` disables the idle timeout. Any sandbox request counts as activity unless it has `passive=1`, and so does every open connection through an exposed port, such as a WebSocket. An exposed port with nothing connected does not.

## Configuration

`/etc/sbx/sbxd.json` overrides the defaults in `internal/daemon/config.go`:

| Key | Default | Meaning |
|---|---|---|
| `listen` | `:7070` | API address |
| `public_host` | empty | Host name in exposed-port URLs. Empty uses the one the client used for the API |
| `default_ttl` | `1h` | Idle timeout of new sandboxes |
| `max_sandboxes` | `64` | Limit on running sandboxes |
| `min_free_mib` | `512` | Refuse new sandboxes below this much available host memory |
| `pool_size` | `8` | Network namespaces kept ready |
| `port_min`, `port_max` | `30000`, `30999` | Host ports for `sbx expose` |
| `environment_dir` | `/etc/sbx/environments` | Where environments are stored. sbxd creates it root-only |
| `egress_port` | `7071` | TCP and UDP port where restricted sandboxes' DNS, HTTP, and HTTPS arrive. Only sandboxes reach it |

## Why not Packer

Packer builds machine images for hypervisors and clouds. A Firecracker template is a snapshot of a running VM, which no Packer builder produces. sbxd builds it from a Dockerfile, which is also the format agents and people already write.

## Limits

- x86_64 only. The guest kernel, the agent, and the Firecracker download are built for it.
- No GPUs and no live shared folders. Firecracker has neither. Copy files with `sbx cp`.
- The snapshot memory file is the template's full memory size on disk, 2 GiB for the default template.
- No huge pages. The lab measured faster cold boots with them on a nested host, but snapshot restore from a file needs normal pages.
- An exposed port is open to your network without authentication. Use `sbx forward` for anything sensitive, such as the browser's DevTools port.
