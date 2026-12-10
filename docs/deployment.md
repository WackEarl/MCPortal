# Deployment

MCPortal runs as a container. The image `ghcr.io/wackearl/mcportal` contains the runtimes that stdio MCP servers usually need:

| What | Version |
| --- | --- |
| Node.js with npm and npx | current LTS (26) |
| uv and uvx | current release |
| CPython (managed by uv, in `/opt/uv-python`) | 3.12 (default for servers without `--python`) and 3.13 |
| git (for `git+https` packages), CA certificates, tzdata | Debian 13 |
| tini (PID 1) | Debian 13 |

## Compose example

```yaml
services:
  mcportal:
    image: ghcr.io/wackearl/mcportal:1   # or a digest, see docs/releasing.md
    restart: unless-stopped
    ports:
      - "8080:8080"
    environment:
      MCPORTAL_PUBLIC_URL: https://mcportal.example.com
      MCPORTAL_TRUSTED_PROXIES: 172.16.0.0/12   # your reverse proxy
      MCPORTAL_SECRET_KEY_FILE: /run/secrets/mcportal_secret_key
    secrets:
      - mcportal_secret_key
    volumes:
      - ./mcp.json:/config/mcp.json:ro
      - mcportal-data:/data     # database, private to MCPortal
      - mcportal-cache:/cache   # home and package caches of the stdio servers
    cap_drop: [ALL]
    cap_add: [SETUID, SETGID, KILL]
    security_opt:
      - no-new-privileges:true

volumes:
  mcportal-data:
  mcportal-cache:

secrets:
  mcportal_secret_key:
    file: ./secret_key   # openssl rand -hex 32 > secret_key
```

Then create the bots' tokens and the operator password inside the container:

```sh
docker compose exec mcportal mcportal token create my-bot
docker compose exec -it mcportal mcportal passwd
docker compose exec mcportal mcportal doctor
```

## Users and permissions

MCPortal itself runs as root inside the container, but only with `SETUID`, `SETGID` and `KILL`: it needs them to start the stdio servers as the unprivileged user `mcportal-run` (UID/GID 10001, set by `MCPORTAL_CHILD_UID`/`MCPORTAL_CHILD_GID` in the image) and to stop them again. The servers are third-party code; under their own UID they cannot read the database in `/data` (mode 0700), MCPortal's environment (`/proc/<pid>/environ`) or its keys. Without that separation a server could grant itself unlocks.

| Path | Owner | Purpose |
| --- | --- | --- |
| `/config/mcp.json` | read-only mount | the configuration (hot reload) |
| `/data` | root, 0700 | SQLite database: tokens, grants, requests, audit, password hash |
| `/cache` | 10001 | `HOME`, `NPM_CONFIG_CACHE`, `UV_CACHE_DIR` and `XDG_CACHE_HOME` of the servers, so that restarts and on-demand starts do not download everything again |

Without `DAC_OVERRIDE` even root can only read files that its mode allows: `mcp.json` must be readable for others (0644) or owned by root. It holds no secrets itself; the values behind `${VAR}` come from MCPortal's environment.

A named volume takes the owner and mode from the image. A bind mount does not: create the directories with `chown 10001:10001` for `/cache` and `chmod 700` for `/data` first. Data of file-system servers and other files the servers write must be writable for UID 10001.

The servers receive only a few variables of MCPortal's environment (`PATH`, `HOME`, locale and time zone, the cache and uv variables, CA certificate paths) plus their own `env` from `mcp.json`. Secrets that MCPortal itself uses (`MCPORTAL_*`, the values behind `${VAR}`) are never passed on.

## Server-specific files

Local server scripts, prebuilt binaries, wheels or data directories come in as volumes (or an image layer on top of this image) and must sit at the **same absolute paths** that `mcp.json` uses. Packages started with `npx` or `uvx` should be pinned to a version; `mcportal validate` warns about unpinned ones.

A server that needs another Python version than 3.12 or 3.13 cannot download it at runtime (`/opt/uv-python` is read-only for the servers); build an image on top of this one with `uv python install`.

## Checks

- `mcportal doctor` prints one line per check and exits with 1 if one failed: the separation of the servers (child UID set, not root, not MCPortal's UID, capabilities present), the data directory (owner, mode 0700, database 0600), the servers' directories (writable for the child UID), the runtimes and Python versions, the Docker socket proxy (`MCPORTAL_DOCKER_URL`, if set; a mounted Docker socket is a warning) and the kernel hardening (seccomp, `no_new_privs`, capabilities, Landlock, the security profile).
- `mcportal healthcheck` asks the running server for `/livez`; the image uses it as its `HEALTHCHECK`.
- `docker stop` takes a few seconds at most: MCPortal drains running requests for up to 5 s, stops the servers and exits with code 0 well within Docker's 10 s.

## Behind a reverse proxy

Set `MCPORTAL_PUBLIC_URL` to the public address (links to the password page) and `MCPORTAL_TRUSTED_PROXIES` to the proxy's address range, otherwise all clients share the proxy's address for the login throttle and the audit log. Only `/hub` (bots), `/unlock`, `/login`, `/logout` and `/static/` (operator) and `/approk/callback` (approk) need to be reachable; `/livez` and `/health` are for monitoring.
