# Deployment

MCPortal runs as a container. The image `ghcr.io/wackearl/mcportal` contains the runtimes that stdio MCP servers usually need:

| What | Version |
| --- | --- |
| Node.js with npm and npx | current LTS (26) |
| uv and uvx | current release |
| CPython (managed by uv, in `/opt/uv-python`, standard library compiled) | 3.12 (default for servers without `--python`) and 3.13 |
| git (for `git+https` packages), CA certificates, tzdata | Debian 13 |
| tini (PID 1) | Debian 13 |

## Compose example

```yaml
services:
  mcportal:
    image: ghcr.io/wackearl/mcportal:<VERSION>   # a release tag from the releases page or a digest, see docs/releasing.md
    restart: unless-stopped
    ports:
      - "127.0.0.1:8080:8080"   # plain HTTP: only the reverse proxy in front (TLS) should reach it
    environment:
      MCPORTAL_PUBLIC_URL: https://mcportal.example.com
      MCPORTAL_TRUSTED_PROXIES: 172.18.0.5/32   # the address of your reverse proxy only, see below
      MCPORTAL_SECRET_KEY_FILE: /run/secrets/mcportal_secret_key
    secrets:
      - mcportal_secret_key
    volumes:
      - ./mcp.json:/config/mcp.json:ro
      - mcportal-data:/data     # database, private to MCPortal
      - mcportal-cache:/cache   # home and package caches of the stdio servers
      - mcportal-packages:/packages   # installed fixed packages and their lock file
    cap_drop: [ALL]
    cap_add: [SETUID, SETGID, KILL]
    security_opt:
      - no-new-privileges:true

volumes:
  mcportal-data:
  mcportal-cache:
  mcportal-packages:

secrets:
  mcportal_secret_key:
    file: ./secret_key   # openssl rand -hex 32 > secret_key
```

Then create the bots' tokens and the operator password inside the container:

```sh
docker compose exec mcportal mcportal token create my-bot
docker compose exec mcportal mcportal passwd
docker compose exec mcportal mcportal doctor
```

Or hand them over as files and let MCPortal create them at start, see [Provisioning from files](#provisioning-from-files).

## Memory for large answers

A stdio or docker server may answer with up to `MCPORTAL_MAX_BODY_MB` (at least 16, at most 256 MiB). MCPortal holds an answer in memory, and reading it takes about six times its size: about 400 MB for 64 MiB and 1.3 GB for 255 MiB, per answer, and passing it on to the bot needs more on top. Answers that arrive at the same time add up. If the container has a memory limit, set it accordingly or lower `MCPORTAL_MAX_BODY_MB` (which also limits request bodies). [File links](#file-links) raise the limit for answers and need memory of their own.

## File links

Bots can upload a file for a tool, and download the files of an answer, with `curl` instead of sending base64 through the model. It is off by default; set the largest file in MiB (up to 90) and the public address:

```yaml
    environment:
      MCPORTAL_PUBLIC_URL: https://mcportal.example.com
      MCPORTAL_FILE_LINKS_MB: "50"
```

**Upload.** The bot calls `create_upload`, runs the `curl` command of the answer and uses the `file` value as the whole string of an argument that takes base64:

```sh
curl -sS --fail-with-body -T report.pdf -H 'Authorization: Bearer mcpf_...' 'https://mcportal.example.com/files'
# {"expiresAt":"...","file":"mcportal-file:sha256:9f86d081...:48213"}
```

```json
{"server": "files", "tool": "write_binary_file", "arguments": {"path": "/files/report.pdf", "content_base64": "mcportal-file:sha256:9f86d081...:48213"}}
```

**Download.** With `"filesAsLinks": true` next to `arguments`, `call_tool` answers with a link for each image, audio or binary resource:

```sh
curl -sS --fail-with-body -o report.pdf -H 'Authorization: Bearer mcpf_...' 'https://mcportal.example.com/files'
```

A token works once and for 10 minutes. An uploaded file can be used for 60 minutes. The call itself is checked like any other: filters, call limits, unlocks and the audit log see the reference with the SHA-256 and the size of the file. The details are in [SPEC 12.13](SPEC.md#1213-file-links-in-v13).

**Limits.**

- The server behind MCPortal has limits of its own, and base64 is a third larger than the file. SuperGateway, for example, accepts 4 MB per request (a file of about 3 MB), and servers built with the official Go SDK accept by default 4 MiB per HTTP request and 16 MiB per line on stdio. If an HTTP server answers 413, the bot is told that the target server refused the size.
- A server that is locked by rules on its arguments asks for an approval whenever a rule compares an argument that holds a file.
- With `secretScan`, only files that are text (valid UTF-8) are scanned. Archives, images and other binary files are passed on unchecked.

**Memory.** A call with a file holds it as base64 several times over. With a file of 50 MB the MCPortal process peaked at about 770 MB for an upload and 1.3 GB for a download from a server that sends the data twice. At most two such calls run at the same time (one per bot), so plan for two of them if the container has a memory limit.

**Disk.** The files are in `transfers` inside `MCPORTAL_DATA`, together at most 16 times the limit (800 MiB for 50). They are deleted when they expire and at every start; leave the directory out of backups.

**Reverse proxy.** Let `/files` through, allow request bodies of the file limit (nginx: `client_max_body_size 50m;`) and transfers of up to 10 minutes, and do not log the `Authorization` header. The tokens are never part of the address.

## Downloads from allowed hosts

A server of the type `download` lets bots load files from the internet directly into a directory of the server. MCPortal brings it along and starts it like a stdio server, under the same unprivileged user. It has one tool, `download_file`, and does not exist until you add it to `mcp.json`:

```json
{
  "mcpServers": {
    "download": {
      "type": "download",
      "hosts": ["downloads.example.com", "cdn*.example.net"],
      "directories": ["/downloads"],
      "maxMB": 100,
      "timeoutMinutes": 15,
      "rateLimit": {"download_file": {"calls": 20, "perMinutes": 60}},
      "unlock": {
        "rules": [
          {"tools": ["download_file"], "when": [{"arg": "/overwrite", "in": [true], "ifMissing": "pass"}]},
          {"tools": ["download_file"], "when": [{"arg": "/dest_path", "notUnder": "/downloads/incoming"}]},
          {"tools": ["download_file"], "when": [{"arg": "/url", "notGlob": "https://downloads.example.com/public/*"}]}
        ]
      }
    }
  }
}
```

The rules in this example ask for an approval when a bot wants to replace a file, to write outside `/downloads/incoming` or to load something from elsewhere than the public part of the first host. Leave out what you do not need; without `unlock` every bot that sees the server may load files within `hosts` and `directories`.

**Directory.** Mount every directory of the list into the container (`- ./downloads:/downloads`) and let the user of the servers write to it: `chown 10001:10001 ./downloads`. If the directory is missing, the call fails; MCPortal does not create it, because then a mount is missing. Directories below it are created with mode 0755, files get 0644 and belong to that user. Directories that overlap with `/config`, `/data`, `/packages` or `/secrets` are refused with a `config_error`.

**Hosts.** Name every host that takes part, also those that the first one redirects to. `*` stands for one or more letters, digits or hyphens inside one label, not in the last two labels. **Be careful with it where anyone can choose the name:** at a cloud storage that gives every customer a host name, `*.storage.example.com` also allows the files of strangers. Write the full name of your own account there.

**What to know.**

- The addresses are not limited beyond the host: use unlock rules on `url` if only a part of a host is meant.
- MCPortal does not look into the files. Do not let anything run what lies there without a check; bots that know the SHA-256 can pass it as `sha256`.
- There is no way through an outgoing proxy, and private addresses are always refused, also those of your own network.
- After a crash or a `SIGKILL` an unfinished file can stay behind as `.mcportal-*.part`. It is safe to delete while no download is running.
- `file_fetched` in `mcportal audit` shows who loaded what: the host, the SHA-256 and the size, but not the rest of the address, which may hold credentials.

The details are in [SPEC 12.15](SPEC.md#1215-downloads-from-allowed-hosts-in-v13).

## Default mcp.json

You do not have to write an `mcp.json` before the first start. At the start of `mcportal serve`, MCPortal looks at the config file (`MCPORTAL_CONFIG`, `/config/mcp.json` in the image):

- **The file does not exist, or is empty** (0 bytes, or only spaces and line breaks): MCPortal writes [`examples/mcp.json`](../examples/mcp.json) to it (the image has a copy of exactly that file) and logs `no config yet: wrote the example servers as the default config` with the path, the action, the mode and the size.
- **The file has any content:** it is never touched, not even when it is broken. A broken file stops the start with its error, as before.

`mcportal validate`, `doctor` and the other commands never write the file.

**An accidentally emptied file is replaced too.** Before, an empty `mcp.json` stopped the start; now the example servers start for every bot with a token (`everything`, `time` and `memory` are open) instead of your own, possibly locked ones. The log line above tells it; keep a copy of your `mcp.json` (it is part of the [backup](#upgrade-and-backup)).

The example lists four servers that run in this image without a secret, each at an exact version: `everything` (demo tools, open), `time` (time and time zones, open), `memory` (a knowledge graph in `/cache/memory.jsonl`; reading and adding is open, `delete_*` needs an [unlock](../README.md#how-it-works) of up to 30 minutes) and `fetch` (reads web pages; it can reach every address MCPortal can, so the whole server is locked, up to 15 minutes at a time). The packages are pinned, but their dependencies are resolved when a server first starts; for a lock file with hashes use [fixed packages](#fixed-packages) (`"package": "npm:…"`). Nothing runs at the start: a server starts at the first call. Keep what you use, remove the rest (`everything` is only for trying things out) and add your own; MCPortal reloads the file when it changes.

The file is written to a temporary file in the same directory, synced, and put in place in one step, so MCPortal never reads half of it; it gets mode 0600 and the owner of the process (root in the image), which is what `serve` and `mcportal doctor` ask for. If the path is a single file that is mounted into the container and cannot be replaced, an empty file is filled in place and keeps its mode (look at the permission warning of the log). Writing is checked once more right before an empty file is replaced, so a file that gets content in the meantime is kept; a window of a few microseconds is left. Filling a mounted single file in place, and the rename that stands in on a file system without hard links, are not atomic. A mount that is read-only, a directory that is missing or one that root cannot write only gives a warning, and the start then fails with the usual "read config" error.

To use it, mount a directory or a volume at `/config` instead of the single file:

```yaml
    volumes:
      - mcportal-config:/config   # holds mcp.json; created at the first start
```

Without a mount at `/config` the file is written into the container and is gone when the container is recreated (the next start writes the example again, which discards your edits): always mount `/config`. Mounting a host directory works the same, if root can write to it (owner root, or `chown root:root`; the image drops `DAC_OVERRIDE`). Do not bind-mount a single `./mcp.json` that does not exist yet: Docker creates a directory of that name and MCPortal leaves it alone. Change the file later with `docker compose cp mcportal:/config/mcp.json .`, edit, and `docker compose cp mcp.json mcportal:/config/mcp.json` (then `docker compose exec mcportal chmod 600 /config/mcp.json`; `cp` into a running container keeps the owner of the copy), or by editing it in the volume on the host.

## Secrets from files

`${VAR}` is read from the environment of the container, and that is fixed when the container is created: a new or changed token (the token of a bot for a Vikunja server, the bearer key of an event receiver) means a recreate and a short outage for every bot. With `${file:/secrets/name}` the value comes from a file instead, and a reload (every 2 s) is enough.

```yaml
services:
  mcportal:
    volumes:
      - ./secrets:/secrets:ro   # root:root, directory 0755, files 0400
```

```json
{
  "mcpServers": {
    "tasks": {"url": "https://tasks.example.com/mcp", "headers": {"Authorization": "Bearer ${file:/secrets/tasks_token}"}},
    "github": {"command": "github-mcp-server", "env": {"GITHUB_TOKEN": "${file:/secrets/github_token}"}}
  },
  "events": {"ops": {"url": "https://hooks.example.com/mcportal", "secret": "${file:/secrets/events_secret}",
                    "headers": {"Authorization": "Bearer ${file:/secrets/hook_key}"}}}
}
```

```sh
umask 077
printf '%s' "$NEW_TOKEN" > secrets/tasks_token.new && mv secrets/tasks_token.new secrets/tasks_token   # atomic
```

- **Where it works.** `env` and `headers` of a server, `secret` and `headers` of an event receiver. Not in `command`, `args` or `url` (the process list and the logs show them): that is a `config_error` for the server, and the receiver is off. There is no `${file:…:-default}`, and no `${VAR_FILE}` convention: only this explicit form.
- **Which files.** An absolute, clean path below `MCPORTAL_SECRETS_DIR` (default `/secrets`) made of letters, digits and `. _ - / + @ = , :`. A link may point anywhere inside the directory (a mounted secret volume is made of links) but never out of it. A regular file of at most 64 KiB, not empty, without a NUL byte; only the trailing line break is cut off, so `echo token > file` is fine and a value with spaces keeps them.
- **Reload.** MCPortal reads the files again at every poll and compares the value, not the size or the time of the file. A changed token restarts only the servers that use it and replaces only the receivers that use it; the others are not touched. Touching a file, or adding a line break, changes nothing. A file that is rewritten in place can be read half-written: write next to it and `mv` it over, as above. A new file that a config already names is picked up when it appears.
- **A broken file** (missing, unreadable, too large, empty, a link out of the directory) puts only the servers that use it out of service (`config_error`, the message names the path and the problem) and switches off only the receivers that use it, like a missing `${VAR}`. The server comes back by itself at the next reload after the file is fixed. `mcportal validate` shows it.
- **Permissions.** Like the config file: a secret file that every user, or the servers' UID or GID, can read or write gives a warning (at start, at every reload, in `mcportal validate`). Use mode `0400`, owned by root, in a directory that the servers cannot write; mount it read-only. With a bind mount the mode of the host file counts. Container secrets are `0444` by default, hence a warning rather than a refusal.
- **No values in output.** Logs, errors, warnings, status, audit log, events, metrics and `mcportal doctor` name the path and the problem, never the content. A path that is not a plain path is not repeated in a message either.
- **Server headers.** The value of a server header that comes from a file is refused (a `config_error` that names the header, never the value) if it starts or ends with a space or a tab, or holds a byte order mark anywhere, which an editor can add to a file (other white space, such as a no-break space, is not checked). Only a header whose text in `mcp.json` contains `${file:` is checked, and the text is searched as written: the escape `$${file:` counts too, and a space in the text that ends up at the edge of the value is refused (`"${file:/secrets/k} "`). A header written out in `mcp.json` or filled from `${VAR}` is not checked for that. Receiver headers refuse a space or a tab at the edges, too, but not a byte order mark.
- **Containers.** With `type: docker` the resolved value is in the environment of the container (`docker inspect` shows it), like a value from `${VAR}`. Mount only a secrets directory of its own into MCPortal: a hard link to a file outside it cannot be detected.
- **Other directory.** `MCPORTAL_SECRETS_DIR=/run/secrets` serves Docker's file-based secrets. Setting it to `/` is refused.

## Provisioning from files

MCPortal can create the operator password and the bots' tokens at start from files, so that nobody has to run a command in the container or copy a value out of it. You hand the files over (container secrets, a mounted directory), MCPortal reads them.

```yaml
services:
  mcportal:
    environment:
      MCPORTAL_OPERATOR_PASSWORD_FILE: /run/secrets/operator_password
    secrets: [operator_password, alpha_token]

secrets:
  operator_password:
    file: ./operator_password   # at least 12 characters, one line
  alpha_token:
    file: ./alpha_token         # mcp_ + 43 URL-safe base64 characters
```

```json
{
  "mcpServers": {},
  "provision": {"bots": {"alpha": {"tokenFile": "/run/secrets/alpha_token"}}}
}
```

Make a token (32 random bytes, the format `mcportal token create` produces) and keep it only in the file:

```sh
umask 077
printf 'mcp_%s' "$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')" > alpha_token
```

| Setting | Meaning |
| --- | --- |
| `MCPORTAL_OPERATOR_PASSWORD_FILE` | Absolute path of a file with the operator password. There is no variable that takes the password itself: a value in the environment shows up in `docker inspect`. |
| `provision.bots.<bot>.tokenFile` | Absolute path of a file with the token of the bot `<bot>` (`a-z`, `0-9`, `_`, `-`, at most 64 characters). |

**What happens at start**

- **Only creating.** The password is set only if none exists; a bot is created only if its name is unknown. A second start with the same files changes nothing and writes nothing to the audit log (`operator password already set, skipping`, `bot already exists, skipping`).
- **Never overwriting.** A file with another value than the stored one does **not** rotate the credential, and a revoked bot is not enabled again. A bot whose stored token differs from its file gets a warning, because that token does not work. Change credentials with `mcportal passwd` and `mcportal token rotate`; a new token from a file for a bot that already exists is not supported.
- **All or nothing.** A file that is missing, not a regular file, larger than 4 KiB, empty or only whitespace, has more than one line, or is no valid password (12 to 1024 characters) or token stops `serve` with exit code 1 before anything is created, and the message lists every problem. A trailing newline is removed; nothing else is trimmed.
- **Only at start.** A change to `provision` in `mcp.json` applies at the next start.
- **No values in output.** Logs, errors, `mcportal validate` and `mcportal doctor` name the setting, the path and the problem, never the content or a part of a token.
- **Permissions.** A secret file that every user can read, or that the stdio servers' UID or GID can read, gives a warning (use mode `0400`, owned by root). With a bind-mounted secret the mode of the host file counts.

Check the files before the first start with `mcportal validate` and `mcportal doctor`: both read them and report the problems above (`validate` as `error   provision …` and exit code 1) without changing anything.

## Users and permissions

MCPortal itself runs as root inside the container, but only with `SETUID`, `SETGID` and `KILL`: it needs them to start the stdio servers as the unprivileged user `mcportal-run` (UID/GID 10001, set by `MCPORTAL_CHILD_UID`/`MCPORTAL_CHILD_GID` in the image) and to stop them again. If you run the image with other settings and leave the two variables out, `serve` logs a warning at start (`MCPORTAL_CHILD_UID/GID are not set: stdio servers run as ...`) and `mcportal doctor` reports it as a failed check when MCPortal runs as root, because the servers could then read and change MCPortal's data and grants. The servers are third-party code; under their own UID they cannot read the database in `/data` (mode 0700), MCPortal's environment (`/proc/<pid>/environ`) or its keys. Without that separation a server could grant itself unlocks.

**The stdio servers are not separated from each other.** They all run under that one UID and GID, and they share `HOME` (`/cache/home`), the caches (`/cache/npm`, `/cache/uv`, `/cache/xdg`) and the file system of the container, `/tmp` included. So a stdio server that is third-party code (server A) can:

- read `/proc/<pid>/environ` of the process of another stdio server (server B), and with it the values behind B's `${VAR}` in `env`. MCPortal only makes itself non-dumpable; the servers are not, and the kernel does not separate processes of the same UID. It can also send signals to B's processes;
- read and write what the others keep in the shared `HOME`, the caches and the files the servers write (the data of a file-system server, for example), and change the caches that the others use;
- change the installed code of the packages of the [fixed packages](#fixed-packages): the installer runs under the same UID, so the files it wrote belong to it (`/packages` and the top directory of an install are root's, so nothing can be added or removed there, but what lies below belongs to that UID), and that includes packages that only server B runs. The lock's hashes are checked at install, not at every start, so a change stays until the package is installed again.

What the servers cannot do, whatever they share, is reach MCPortal's data, keys and environment (see above). HTTP servers run elsewhere and do not take part in any of this.

**A `"type": "docker"` server is separated** from the other servers and from MCPortal: it has its own container with its own file system, process table and environment (only its `env`), no mounts and, by default, no network (see [Docker sandbox](#docker-sandbox)). Run a server as `docker` when it is less trusted than the others, or when it or another server holds a secret that must not be read by the rest. Running the less trusted server as `docker` protects the others from it; two stdio servers of different trust protect nothing from each other. Servers that do not run as `docker` should be of the same trust, and an `env` secret of one of them is a secret of all of them.

| Path | Owner | Purpose |
| --- | --- | --- |
| `/config/mcp.json` | read-only mount, or root 0600 when [created at the first start](#default-mcpjson) | the configuration (hot reload) |
| `/data` | root, 0700 | SQLite database: tokens, grants, requests, audit, password hash |
| `/packages` | root, 0755 | installed [fixed packages](#fixed-packages) and the lock file: the servers can read and run what is in it. They cannot write to the directory itself, its top directories or the lock file, but the files of an installed package belong to their UID (see above). If the servers can write to the directory or a top directory, MCPortal installs nothing |
| `/cache` | 10001 | `HOME`, `NPM_CONFIG_CACHE`, `UV_CACHE_DIR` and `XDG_CACHE_HOME` of the servers, so that restarts and on-demand starts do not download everything again |

Without `DAC_OVERRIDE` even root can only read files that its mode allows: `mcp.json` must be owned by root (then 0600 is enough) or readable for others. Prefer the first. The values behind `${VAR}` come from MCPortal's environment, but the file still lists every server, its unlock rules and whatever you wrote into it directly, and MCPortal reloads it when it changes. The stdio servers are third-party code, so keep them away from it: **mode 0600, owned by root** (`chown root:root mcp.json && chmod 600 mcp.json` on the host, before you mount it). `serve` logs a warning at start, and `mcportal validate` and `mcportal doctor` report the same, when the file is readable by every user (for example mode 0444 or 0644), readable by the servers' UID or GID (`MCPORTAL_CHILD_UID`/`MCPORTAL_CHILD_GID`), or writable by them. The warning does not stop anything: MCPortal still starts.

A named volume takes the owner and mode from the image. A bind mount does not: create the directories with `chown 10001:10001` for `/cache`, `chmod 700` for `/data` and `chmod 755` (owner root) for `/packages` first. MCPortal refuses to install packages into a `/packages` that does not belong to it or that the servers can write to (see [Fixed packages](#fixed-packages)). Data of file-system servers and other files the servers write must be writable for UID 10001.

The servers receive only a few variables of MCPortal's environment (`PATH`, `HOME`, locale and time zone, the cache and uv variables, CA certificate paths) plus their own `env` from `mcp.json`. Secrets that MCPortal itself uses (`MCPORTAL_*`, the values behind `${VAR}`) are never passed on.

## Server-specific files

Local server scripts, prebuilt binaries, wheels or data directories come in as volumes (or an image layer on top of this image) and must sit at the **same absolute paths** that `mcp.json` uses. Packages started with `npx` or `uvx` should be pinned to a version; `mcportal validate` warns about unpinned ones. Better still, let MCPortal install them once with [fixed packages](#fixed-packages).

A server that needs another Python version than 3.12 or 3.13 cannot download it at runtime (`/opt/uv-python` is read-only for the servers); build an image on top of this one with `uv python install`. The same holds for the `python` of a [fixed package](#fixed-packages): MCPortal never downloads an interpreter.

## Fixed packages

`npx -y pkg@1.2.3` and `uvx pkg==1.2.3` download at every start that finds no cache, run a wrapper process in front of the server and resolve the dependencies of the package again each time. A server with `package` is installed once and started directly:

```json
{
  "mcpServers": {
    "github": {"package": "npm:@modelcontextprotocol/server-github@2025.4.8", "env": {"GITHUB_TOKEN": "${GITHUB_TOKEN}"}},
    "fetch": {"package": "pypi:mcp-server-fetch==2025.4.7", "python": "3.13", "args": ["--ignore-robots-txt"]},
    "files": {"package": "npm:@scope/cli-tool@1.0.0", "bin": "tool-mcp"}
  }
}
```

- `package` is `npm:<name>@<version>` or `pypi:<name>==<version>` with an **exact** version. A range, `latest` or a missing version is an error of that server, and there is no `command` next to it. `args` and `env` (with `${VAR}`) work as for any stdio server; `args` follow the executable.
- `bin` is needed only when the package has several executables and none is named like the package: the name from `bin` in its `package.json` (npm) or its console scripts (PyPI). The executable can be a script or a native binary. `python` (`3.12`, `3.13`) is the interpreter of a `pypi:` package; the default is `3.12`.
- Servers with the same package share one install. A change of `package`, `bin` or `python` restarts the server on reload.

**What happens.** At start, and after each reload, MCPortal installs the packages of all servers one after the other in the background (`installing package` and `package installed` in the log), so that the first call does not wait. A server that starts before its package is there waits for the install within the start budget of 120 s; if it takes longer, the call fails with `wake_timeout`, the install carries on, and the next call finds it done. A failed install is logged with the installer's last output and tried again at the next start of the server. Installs run as the servers' UID (install scripts of a package are third-party code, as they are with `npx`), with the restricted environment of the servers plus `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` and the registry settings (`NPM_CONFIG_REGISTRY`, `NPM_CONFIG_USERCONFIG`, `UV_INDEX_URL`, `UV_DEFAULT_INDEX`, `UV_EXTRA_INDEX_URL`); your servers' `env` and MCPortal's secrets are not in it. MCPortal in the image has no `CAP_CHOWN` and no `CAP_DAC_OVERRIDE`, so what the installer writes belongs to the servers' UID (like `/cache`): a stdio server could change installed code, also that of a package which only another server runs (all stdio servers share the UID, see [Users and permissions](#users-and-permissions)); the lock's hashes are checked at install, not at every start. The `/packages` volume itself is root-owned and not writable for the servers: they cannot add packages or change the lock file. MCPortal's own files of each package (what it gave to the installer, the resolved tree and the marker of a finished install) are in `/packages/.mcportal`, apart from what the installer wrote; `prune` removes them with the package. After an install a start needs no network, no `npm` and no `uv`.

**Private npm registry.** npm of the package install reads only the configuration that the operator sets. `/cache/home/.npmrc` is not read. An address without credentials goes into `NPM_CONFIG_REGISTRY`. For a registry with a token, write an `.npmrc` of your own, mount it read-only and name it in MCPortal's environment, for example `NPM_CONFIG_USERCONFIG=/config/npmrc`. The servers must not be able to write to the file or its directory. The installer runs under the servers' UID and has to read the file, so the servers can read the token too: use one that can only read packages. The servers themselves do not get `NPM_CONFIG_USERCONFIG`.

**The lock file** (`lock.json` in `/packages`, or `MCPORTAL_PACKAGES_LOCK`) records, per package, the complete dependency tree as the installer resolved it: for npm the `package-lock.json` (every dependency with its integrity hash), for PyPI the requirements with the hashes of all files, resolved for all platforms, so the same entry works on amd64 and arm64. The first install of a package records it; every later install, on this or another host (a new volume, a rebuilt container), installs exactly that tree and checks every hash, and fails instead of installing something else when the registry serves different content for the same version. A lock file that was edited by hand or damaged is refused with the name of the entry. The first install is trust on first use: you trust what the registry serves at that moment, and from then on only that. Keep the lock file with your `mcp.json` (version control or backup); the install directories can be rebuilt from it at any time.

**Commands** (in the container: `docker exec mcportal mcportal ...`):

```sh
mcportal packages install             # install everything the config needs, now (image build, deployment)
mcportal packages list                # per server: package and state
mcportal update                       # newest stable versions next to the configured ones, and the line to change
mcportal update --install github      # install the newer version next to the old one
mcportal packages prune --dry-run     # install directories that no server uses (without --dry-run: remove them)
```

`install` and `update --install` check the executable of every `bin` that the servers of a package name and report the servers it fails for. `prune` waits for a running install before it removes anything, goes on when one path cannot be removed (the error names it) and keeps the packages of servers with a config error, as long as their `package`, `bin` and `python` can be read.

**Updating and going back.** `mcportal update` never edits `mcp.json`. It prints, per package, `update  npm:x@1.2.3 -> 1.4.0` and the `"package": "npm:x@1.4.0"` line. A version that is newer than the registry's latest stable one (a pre-release, for example) is reported as `current ..., newer than the registry's latest version x` and left alone. With `--install` the new version is installed first (and recorded in the lock file), so switching is one edited line, the reload restarts the server on files that are already there, and nothing is downloaded at that moment. Going back is the same edit in the other direction: the old version stays installed until `mcportal packages prune`, and even after a prune it is installed again from the lock, with the same hashes.

**Permissions.** `/packages` must belong to MCPortal (root in the image) and must not be writable for the servers' UID, their GID or everyone. Otherwise MCPortal installs nothing into it and `packages prune` removes nothing (`--dry-run` still lists), and the error names the path, its owner and mode and the command that corrects it, for example:

```sh
chown 0:0 /packages && chmod 0755 /packages
```

Packages that are already installed still start, and servers without `package` are not affected.

**Going back to 1.2.0.** 1.2.0 does not know the marker in `/packages/.mcportal` and installs the packages again from the lock file. Its first try can fail while it deletes the existing install; the next one works. After the upgrade these installs are used as they are.

**Checks.** `mcportal doctor` reports the packages directory: it must be writable for MCPortal and readable for the servers' UID, and that UID must not be able to write to the directory itself or its top directories (the installed files below belong to it and are not checked); it prints the same message as a refused install or `prune`. `mcportal validate` reports an invalid `package`, `bin` or `python` as the error of the server.

## Container wake

An HTTP server whose container should only run while it is used gets a `wake` entry:

```json
{
  "mcpServers": {
    "browser": {
      "url": "http://browser:8931/mcp",
      "wake": {"containers": ["browser"], "readyTimeoutSeconds": 120, "idleMinutes": 15}
    }
  }
}
```

The first call (or `wake_server`) starts the containers in the listed order and connects until `readyTimeoutSeconds` (1–600, default 120) runs out; after `idleMinutes` without calls (otherwise the server's `idleMinutes` or `MCPORTAL_IDLE_MINUTES`) the connection is closed and the containers are stopped in reverse order. `sleep_server`, a lost connection, a failed wake, a config change of `wake.containers`, `url` or `headers` and the shutdown of MCPortal stop them as well. A container that was already running before the wake (for example started by hand) is used but never stopped. A container can be listed by one server only; a second server that names it is in `config_error`, because the first would stop it under the second. There is no background reconnect for such servers: the next call wakes them again.

**Containers that must not run together.** `"conflictsWith": ["indexer"]` inside `wake` (1–8 container names, none of them in `containers`) keeps MCPortal from waking the server while one of these containers runs. The call fails with `wake_conflict` and can be repeated later; the log names the container. MCPortal never stops the other container and does not wait for it. It only looks before it starts, so something started a moment later, or started outside MCPortal, is not prevented: this does not replace a guard on the host. An older version refuses a server with this field as unknown, so update MCPortal first and add the field afterwards.

MCPortal never gets the Docker socket. It talks to a Docker socket proxy (`MCPORTAL_DOCKER_URL`) and only uses `GET /containers/{name}/json`, `POST /containers/{name}/start` and `POST /containers/{name}/stop`. With [tecnativa/docker-socket-proxy](https://github.com/Tecnativa/docker-socket-proxy):

```yaml
services:
  docker-proxy:
    image: tecnativa/docker-socket-proxy:latest   # pin a digest in production
    restart: unless-stopped
    environment:
      CONTAINERS: 1    # inspect
      ALLOW_START: 1   # POST /containers/{id}/start
      ALLOW_STOP: 1    # POST /containers/{id}/stop
      POST: 0          # every other write stays forbidden
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
    networks: [docker-proxy]

  mcportal:
    environment:
      MCPORTAL_DOCKER_URL: http://docker-proxy:2375
    networks: [default, docker-proxy]

networks:
  docker-proxy:
    internal: true
```

The proxy cannot limit these endpoints to the containers named in `mcp.json`: anyone who can reach it can start and stop every container on the host. Keep it on an internal network that only MCPortal joins. Without `MCPORTAL_DOCKER_URL`, servers with `wake` are logged at start and answer with `config_error`; `mcportal doctor` checks that the proxy answers.

## Docker sandbox

A stdio server of `"type": "docker"` runs in a locked-down container instead of a process next to MCPortal:

```json
{
  "mcpServers": {
    "notes": {
      "type": "docker",
      "image": "ghcr.io/example/notes-mcp@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      "args": ["--stdio"],
      "env": { "NOTES_TOKEN": "${NOTES_TOKEN}" },
      "network": "none",
      "memory": "256m"
    }
  }
}
```

- `image` must be pinned by digest; a tag is rejected, because a tag can move. `network` is `none` (default) or `bridge`; `memory` is `16m` to `16g` (default `512m`). `user` is a numeric `uid` or `uid:gid`, never root (default `65534:65534`; the image must work as that user, or name one that owns its files). `cpus` is `0.1` to `64` (default `1`). `env` is the only environment the container gets.
- **The image must run as a non-root user.** MCPortal always starts the container as the numeric non-root `user` (`65534:65534` unless you set another one), whatever `USER` the image declares. An image that was built as root and keeps its files private to root, for example a Python virtual environment with mode `0700` or a `/app` that only root can read, fails at the first call with `permission denied`. Build the image so that its files are readable and executable for others (or owned by the numeric user you set in `user`), and check it before you rely on it: run the probe image `ghcr.io/wackearl/mcportal-probe` as a docker server first (pinned by digest like any image) and call its `probe` tool; it reports what a sandboxed server can and cannot do (read data and config, reach the network, write outside `/tmp`).
- MCPortal fixes the rest: read-only root with a small `noexec` tmpfs at `/tmp`, a non-root user, a CPU limit, no capabilities, `no-new-privileges`, no swap, 256 processes, no mounts, no ports, no log driver. The container is named `mcportal-sandbox-<server>`, is created on the first call and removed when the server sleeps. A container of that name that MCPortal did not create is never touched.
- Docker access is its **own** socket proxy, `MCPORTAL_DOCKER_SANDBOX_URL` (`http://`, `https://` or `unix:///path`), never the one for container wake. It must be allowed to create, attach to, start, stop and delete containers and to pull images. With [tecnativa/docker-socket-proxy](https://github.com/Tecnativa/docker-socket-proxy): `CONTAINERS=1`, `POST=1`, `ALLOW_START=1`, `ALLOW_STOP=1` and, if MCPortal should pull the image itself, `IMAGES=1`. Otherwise pull the digest on the host once. A first pull that takes longer than the start budget of 120 s fails the call with `wake_timeout`; the pull carries on (at most 30 minutes) and a later call finds the image.
- **A proxy that can create containers is root on the host.** The stdio servers run next to MCPortal in the same network namespace, so they could reach a proxy on a TCP port as well. Prefer a `unix://` socket with mode `0600` owned by root (the servers run under another UID, see [Users and permissions](#users-and-permissions)); `mcportal doctor` checks the socket and warns about a proxy reached over the network. Do not run untrusted stdio servers on an instance whose sandbox proxy they can reach.

## Metrics

`/metrics` (Prometheus text format) is off until you set one of:

- `MCPORTAL_METRICS_TOKEN` (at least 16 characters, for example `openssl rand -hex 32`): serves `/metrics` on the main address; scrapers must send `Authorization: Bearer <token>`.
- `MCPORTAL_METRICS_LISTEN` (for example `127.0.0.1:9100` or `:9100`): serves `/metrics` only on that address and nothing else, and no longer on the main one. Use it to keep metrics off the address your reverse proxy publishes; add the token as well if the address is reachable by more than the scraper.

```yaml
scrape_configs:
  - job_name: mcportal
    authorization:
      credentials_file: /etc/prometheus/mcportal-token
    static_configs:
      - targets: ["mcportal:8080"]
```

The metrics are `mcportal_tool_calls_total{server,tool,outcome}`, `mcportal_tool_call_duration_seconds{server}`, `mcportal_server_status{server,status}`, `mcportal_server_memory_bytes{server}`, `mcportal_server_cpu_percent{server}` and `mcportal_build_info{version}`. `mcportal_server_memory_bytes` is the resident memory of the process tree of a running stdio server (Linux, read from `/proc` when the metrics are scraped); HTTP servers, docker servers and servers that are not running have no sample. The same value is `memoryBytes` in `list_servers`, in the answers of `wake_server` and in `GET /health` with a bot token. `mcportal_server_cpu_percent` is the CPU use of the same process tree since the previous status request or scrape, in percent of one core (`cpuPercent` in the JSON); it is absent until there is a previous request. The operator can see all of this on the servers page `/servers`, which needs the operator login. They never contain tokens, bot names, arguments or results, and what a bot invents (server or tool names that do not exist) is counted as `unknown`.

## Signed events

MCPortal can tell other systems what happens: a server went down or is back, an unlock was granted, ran out or was revoked. Add receivers to `mcp.json`; they reload with the file and nothing is sent until one exists:

```json
{
  "events": {
    "ops": {
      "url": "https://hooks.example.com/mcportal",
      "secret": "${EVENTS_SECRET}",
      "events": ["server_down", "server_up", "unlock_granted", "unlock_expired", "unlock_revoked", "tool_changed"],
      "timeoutSeconds": 5,
      "retries": 3
    }
  }
}
```

- The secret has at least 16 characters (`openssl rand -hex 32`); keep it in the environment and use `${EVENTS_SECRET}`. `https` is required except for `localhost` and loopback addresses.
- Every request is signed: `X-Mcportal-Signature: t=<unix>,v1=<hex>` where `v1` is the hex HMAC-SHA256 of `t + "." + body` with the secret; `t` is the Unix time of the attempt in seconds. Check it in constant time and refuse a timestamp older than 5 minutes. `X-Mcportal-Delivery` stays the same across retries; use it to drop duplicates.
- A failed delivery is retried with growing waits (1 s, 2 s, 4 s, up to 30 s) as often as `retries` says. A slow or unreachable receiver never slows MCPortal down: each receiver has its own queue of 256 events, and when it is full the newer events for that receiver are dropped, counted and logged. Queued events are not kept over a restart.
- `headers` adds fixed request headers to every delivery of a receiver, for endpoints that want `Authorization: Bearer <key>` and do not check the signature (see [Endpoints that want a bearer token](#endpoints-that-want-a-bearer-token)).
- `bots` and `servers` narrow a receiver down to the events about those bots and servers (exact names, empty or absent means all). An event without that field does not match: `bots` never matches `server_down`, `server_up` and `tool_changed`, while `servers` matches those as well. A receiver with a problem in them (empty or duplicated name, `bots` together with server events only) is off with a warning; the other receivers keep working. See [Wake a bot when its unlock is approved](#wake-a-bot-when-its-unlock-is-approved).
- With metrics on, `mcportal_event_deliveries_total{receiver,outcome}` counts `delivered`, `failed` and `dropped`.
- Only the running server sends events. `mcportal unlock`, `lock` and `token revoke` run in their own process and change the database without an event; the page, approk and the expiry sweep are covered.
- The payloads have no tokens, arguments, results or hashes. The field list is in [docs/SPEC.md](SPEC.md#125-signed-events-in-v1).

### Wake a bot when its unlock is approved

A bot that asked for an unlock has to learn that the operator approved it, whether that happened on the password page or in approk. Give that bot a receiver of its own that takes only its `unlock_granted` events and point it at a webhook endpoint that wakes the bot (for example the webhook trigger of the platform the bot runs on):

```json
{
  "events": {
    "wake-alpha": {
      "url": "${ALPHA_WEBHOOK_URL}",
      "secret": "${ALPHA_WEBHOOK_SECRET}",
      "events": ["unlock_granted"],
      "bots": ["alpha"],
      "timeoutSeconds": 10,
      "retries": 3
    }
  }
}
```

- Use one receiver per bot: another bot's unlocks, and the server events, never reach it. Add `"servers": ["mail"]` to wake the bot only for one server.
- The endpoint has to accept the Stripe-style signature, which is what `X-Mcportal-Signature` is: `t=<unix>,v1=<hex>` with `v1 = HMAC-SHA256(secret, t + "." + body)`. Use the signing secret the endpoint shows as `secret`; the URL may be a secret too, so keep both in the environment.
- The body is `{"id":"evt_…","type":"unlock_granted","created_at":"…","data":{"bot":"alpha","server":"mail","kind":"window","tool":"send_mail","via":"approk","expires_at":"…"}}`. The bot reads `data.server` and `data.tool` to know what it may use now. After a request for several tools there is one event with the list `data.tools` instead of `data.tool`.
- Delivery is at least once and a restart loses what is queued, so the bot should also look at its unlock when it wakes up for another reason.

### Endpoints that want a bearer token

Some webhook endpoints (the trigger of a routine or automation of a bot platform, for example) accept only `Authorization: Bearer <key>` and do not know `X-Mcportal-Signature`. Give the receiver fixed `headers`; `X-Mcportal-Signature` is sent as well and the endpoint can ignore it:

```json
{
  "events": {
    "wake-homey": {
      "url": "${HOMEY_WEBHOOK_URL}",
      "secret": "${HOMEY_EVENTS_SECRET}",
      "events": ["unlock_granted"],
      "bots": ["homey"],
      "headers": {"Authorization": "Bearer ${HOMEY_WEBHOOK_KEY}"}
    }
  }
}
```

- **The value of a header is a secret.** Put the key in the environment (`${HOMEY_WEBHOOK_KEY}`) or in a file (`${file:/secrets/hook_key}`, see [Secrets from files](#secrets-from-files)), not into `mcp.json`, and keep `mcp.json` readable only by the user MCPortal runs as. MCPortal never writes a header value to a log line, a warning, a metric, the status page or the audit log. The `secret` is still required (it signs `X-Mcportal-Signature`); a receiver that does not verify the signature just gets a secret nobody checks.
- At most 8 headers per receiver. A value may use `${VAR}` or `${file:…}`; it must not be empty, longer than 4096 bytes, hold a control character (a line break from a secret file, for example: strip it with `tr -d '\r\n'`) or start or end with a space.
- The names MCPortal sets itself cannot be overridden: every `X-Mcportal-*`, `Content-Type`, `Content-Length`, `Host`, `User-Agent`, `Transfer-Encoding`, `Connection`, `Keep-Alive`, `Upgrade`, `TE`, `Trailer` and `Expect`. Names are not case-sensitive, so `authorization` and `Authorization` are the same header and may not both be listed.
- A bad entry switches only that receiver off, with a warning that names the problem and the header name, never the value. A reload that changes a header replaces the receiver (what is queued for the old one is dropped and counted).
- The endpoint (`https` is required except for loopback) sees the key on every delivery: use a key that is only good for that one endpoint. A reload reads `mcp.json` again but not the environment of the running process, so a new key in the same variable needs a restart of MCPortal (a new container); to rotate without one, keep the key in a file (`${file:/secrets/hook_key}`) and replace the file, or put the new key into a new variable first and switch the name in `mcp.json`. A name that is listed twice in `headers` is refused, whatever its case.

## Change a bot without a new token

Only `mcportal token create` and `mcportal token rotate` make a new token. Everything else about a bot is changed without one:

- **Role, servers, tool filters, labels:** edit `mcp.json` (`bots.<name>`, `roles`, `defaultRole`). The hot reload applies it from the next request, also to open sessions. Every change of what a bot may use is written to the audit as `access_changed` (`mcportal audit --bot NAME`), with names only, no label values.
- **Rename a bot:** `mcportal token rename OLD NEW`. Order:
  1. In `mcp.json`, add `bots.NEW` (copy `bots.OLD`; `mcportal access --bot NEW` shows what NEW would get) and, if the bot is provisioned from a file, rename the key `provision.bots.OLD` to `NEW`. Leave `bots.OLD` for now.
  2. `docker compose exec mcportal mcportal token rename OLD NEW` (add `--config FILE` if the config is not at `MCPORTAL_CONFIG`). If the access of NEW differs from OLD the command prints both and asks for `--yes`.
  3. Remove `bots.OLD` and the names in `events.<n>.bots`. The bot keeps its token and its connector.

  The CLI never writes `mcp.json`. It refuses (exit 1, nothing changed) if NEW exists (also revoked), OLD is not active, `bots.OLD` has an entry and `bots.NEW` has none, or `provision.bots.OLD` is still there. Unlock grants move with the bot; its open unlock requests expire, so ask again. Call counters and per-bot server instances start again.

## Upgrade and backup

MCPortal keeps its state in the data directory (`MCPORTAL_DATA`, `/data` in the image, mode `0700`): the SQLite database `mcportal.db` with its `-wal` and `-shm` files holds the bot tokens (hashed), unlock requests and grants, the audit log, the operator password and sessions. Not in it, and part of any backup: `mcp.json` and `MCPORTAL_SECRET_KEY` (without the key, a stored TOTP secret cannot be decrypted; turn TOTP off and on again with `mcportal totp disable` and `enable`).

**Backup:** stop the container and copy the whole data directory, or take a snapshot of the volume. Copying the files of a running MCPortal can miss data that is still in the write-ahead log.

**Upgrade:**

1. Make a backup as above.
2. Pull the new image (`ghcr.io/wackearl/mcportal:<VERSION>`) and recreate the container. The database is migrated automatically on the first start; the start log shows `starting` with the new version.
3. Run `mcportal doctor` and `mcportal validate` in the container.

**Newer database:** migrations only go forward. When the database has a schema that is newer than the running MCPortal knows (for example after starting an older image on a database that a newer one has migrated), `serve` and the CLI commands refuse to open it and say `database schema is newer than this MCPortal ... use a newer MCPortal`. The data in the database is not touched in that case. To go back to an older version, restore the backup from before the upgrade into the data directory.

## Retention

MCPortal deletes audit entries and unlock requests that are over (granted, denied or expired) when they are older than `MCPORTAL_AUDIT_RETENTION_DAYS`:

- **Values:** default `365`, from `7` to `3650`. `0` keeps everything. Any other value stops the start with a message.
- **What stays:** open requests and grants are never touched. A request goes only when both its validity and its decision are older than the limit.
- **When:** shortly after the start and then at most once an hour, in blocks of at most 1000 rows, so that calls go on in the meantime. A run that deleted something writes one audit entry `audit_pruned` with both counts and the limit (`audit=1200 requests=34 days=365`).
- **File size:** the database file does not get smaller. The free space in it is used again, so the file stops growing.
- **First start after an update from a version without this setting:** everything older than 365 days is deleted. To keep it, set `MCPORTAL_AUDIT_RETENTION_DAYS=0` **before** the update. Deleted entries come back only from a backup.

## Checks

- `mcportal doctor` prints one line per check and exits with 1 if one failed: the separation of the servers (child UID set, not root, not MCPortal's UID, capabilities present), the data directory (owner, mode 0700, database 0600), the config file (not readable by every user or by the servers, not writable by them: a warning), the secret files of the [provisioning](#provisioning-from-files) (a missing or unusable file fails, a file that every user can read is a warning), the servers' directories (writable for the child UID), the packages directory (readable for the servers; the directory itself and its top directories not writable for them), the runtimes and Python versions, the Docker socket proxy (`MCPORTAL_DOCKER_URL`, if set; a mounted Docker socket is a warning), the sandbox proxy (`MCPORTAL_DOCKER_SANDBOX_URL`, if set; reached over the network or a socket the servers can open is a warning) and the kernel hardening (seccomp, `no_new_privs`, capabilities, Landlock, the security profile).
- `mcportal healthcheck` asks the running server for `/livez`; the image uses it as its `HEALTHCHECK`. For orchestrators, `/readyz` (`200 {"status":"ok"}`, or `503 {"status":"not ready"}` while the servers are not created or the database does not answer), `/version` and the deprecated alias `/healthz` need no sign-in either.
- A server that does not start says why in the log, at the default level: `connect failed` has the cause (a wrong token shows as `Unauthorized`, a wrong address as the DNS or connection error, a child that crashed as its exit status), and for a stdio or docker server the last 10 lines of its stderr follow as `child stderr before the failed start`. The servers page shows the same cause as "Last error". Values from the server's `env`, its `--name=value` arguments, its `headers` and the query string of its `url` are replaced by `[redacted]` in all of it, also in the `debug` stderr lines; other texts a server prints are not changed. The bot is never told the cause: it only gets `server_down` or `wake_timeout`.
- `docker stop` takes a few seconds at most: MCPortal drains running requests for up to 5 s, stops the servers and exits with code 0 well within Docker's 10 s.

## Status page

The navigation of the signed-in pages links to the status page at `/status` (the short message pages, such as an unknown request or an error, have no navigation); the running version is shown there and nowhere else. It is behind the same sign-in as the other operator pages and shows:

- the version, the commit and the build date of the binary, and how long MCPortal has been running;
- a traffic light for the database and for the servers (the two parts of `/readyz`), for the connection to [approk](approk.md) (a live read of the unlock action, kept for 30 seconds; amber when the action does not require an approval, red when approk is not reachable, answers something that is not its API (a redirect, an error, a proxy page, a TLS handshake that fails because of the scheme or an untrusted certificate) or refuses the token; the detail line says which, with the HTTP status. The light is read when someone opens the status page, so the log gets a line, with the same reason, only then: when the light turns red or its reason changes, and once when it is back to normal) and for the webhook (`/approk/callback`: on with the time of the last callback from the last 24 hours, or off). Without the approk binding both show as off;
- a short overview of the servers: how many there are, how many in each state, and their names. Errors and details stay on the servers page.

It shows no tokens, addresses or paths.

The update hint is on by default. MCPortal asks the public GitHub releases API (`api.github.com`, no token) for the latest stable release, at most every 6 hours (every 30 minutes after a failure), in the background: a page shows what is cached and never waits for the network. GitHub sees the IP address of the server and the user agent `mcportal-update-check`; no token and no version of this installation are sent. A development build or a release candidate is not compared. Set `MCPORTAL_UPDATE_CHECK=false` (also `0`, `no` or `off`, in any letter case) to switch it off, for example where MCPortal has no access to the internet or must not make outgoing requests.

The binaries of a release and the image carry the commit and its date. A build with `go build` inside a Git checkout takes them from the Go build information; otherwise the page shows "unknown".

## Behind a reverse proxy

Set `MCPORTAL_PUBLIC_URL` to the public address (links to the password page) and `MCPORTAL_TRUSTED_PROXIES` to the address of the proxy (a single address or the smallest range that contains it, not a whole Docker range such as `172.16.0.0/12`: any container in a trusted range can set `X-Forwarded-For` and thereby get around the login throttle), otherwise all clients share the proxy's address for the login throttle and the audit log. Without this setting MCPortal warns once in the log when such a request arrives. Only `/hub` (bots), `/files` (bots, only with [file links](#file-links); its body size and time limits are described there), `/unlock`, `/servers`, `/status`, `/login`, `/logout` and `/static/` (operator) and `/approk/callback` (approk) need to be reachable; `/livez`, `/readyz`, `/version` and `/health` are for monitoring.
