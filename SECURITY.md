# Security policy

MCPortal decides which bot may call which MCP server, so security reports are taken seriously.

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

Use GitHub's private vulnerability reporting instead: open the [Security tab](https://github.com/WackEarl/MCPortal/security) of the repository and choose **Report a vulnerability**. Only the maintainers can see the report.

Please include:

- the MCPortal version (`mcportal version`) and how you run it (container or binary, approk binding on or off),
- what you did, what you expected and what happened,
- a minimal way to reproduce it, if you have one.

You will get an answer within a few days. A confirmed problem is fixed in a new release; the report is published as a security advisory together with the fix, and you are credited unless you prefer not to be.

## Supported versions

Security fixes go into the latest release. There are no backports to older releases; upgrade to the latest version (see [docs/releasing.md](docs/releasing.md) for how to verify a release).

## What counts as a vulnerability

The design is described in [docs/SPEC.md](docs/SPEC.md). In scope are, for example:

- a bot calling a locked server, or a tool of it, without a matching grant, or using a single-call grant for other arguments or more than once,
- a bot using another bot's token, grants or requests, or approving its own request,
- a stdio server reading or changing MCPortal's database, keys or environment although it runs under the servers' UID (`MCPORTAL_CHILD_UID`),
- secrets of the configuration (`${VAR}` values, headers, tokens) reaching logs, error messages or bots,
- bypassing the password page's authentication, TOTP, CSRF protection or session limits,
- a forged or replayed approk callback granting anything.

Out of scope: a deployment that ignores [docs/deployment.md](docs/deployment.md) (for example stdio servers as root, or the Docker socket mounted into the container), and what an MCP server does with the access it was given; MCPortal decides whether a call reaches the server, not what the server does. This includes one stdio server attacking another: all stdio servers share one UID, `HOME` and file system, so a server can read the environment of another one (see [Users and permissions](docs/deployment.md#users-and-permissions)); `"type": "docker"` servers are separated from the others.

## Residual risk: approk as a second approval authority

With the approk binding on (`MCPORTAL_APPROK_*`), whoever may approve runs of the `mcportal-unlock` action in approk, or controls approk itself, can unlock servers. That is intended, but it is a second path next to the password page. The binding limits it:

- approk can only approve unlocks that a bot requested at MCPortal before; MCPortal binds the run to its own request and checks the run's parameters; a request for several tools is only sent if approk can show all of them,
- a callback alone is never enough: MCPortal verifies its signature and reads the run back from approk's API,
- the duration is capped by the server's `maxMinutes`,
- the audit log shows for every grant whether it came from approk, the password page or the CLI.

If you do not want this path, leave `MCPORTAL_APPROK_*` empty; the password page and the CLI keep working. Protect the approk account that may approve the action as well as the password page (TOTP on both).
