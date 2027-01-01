<p align="center">
  <img src="docs/logo.svg" width="140" alt="homebase logo: a house shaped like the letter h, with light coming out of its open door">
</p>

<h1 align="center">homebase</h1>

<p align="center">
  <b>Your projects: dev servers on your Mac, deploys to your own server.</b><br>
  Real URLs for both, one command each. Made for people and for AI coding agents.
</p>

```
$ cd my-app && homebase
  → Detected Vite: pnpm dev --port $PORT --strictPort
  → Wrote homebase.toml (commit it: anyone can now run `homebase` here)

  ● my-app is running

    URL       http://my-app.localhost
    Network   http://my-app.local
    Port      4001
    Process   74678, up 2s
    Command   pnpm dev --port $PORT --strictPort
    Logs      ~/Library/Logs/homebase/my-app.log

$ homebase deploy
  → Deploying my-app to root@203.0.113.10 (node-static, port 80)
  → Building the image for linux/amd64
  → Releasing

  ● my-app is live

    URL       https://my-app.example.com
```

## Why

You have a handful of projects. Each needs a dev server running somewhere, and the finished
ones need to be online. That usually means a terminal tab per project, ports you have to
remember, servers that stop when an agent session ends, and a separate setup for production.

- **One command for dev.** `homebase` works out how to start the project (Next.js, Vite, Django,
  FastAPI, Rails, Go and more), picks a free port and starts it as a launchd agent. It keeps
  running after you close the terminal, restarts after a crash and comes back after a reboot.
- **One command for prod.** `homebase deploy` builds a Docker image (from your Dockerfile, or one
  generated for the stack), uploads it to your server over SSH and releases it behind Caddy with
  HTTPS. No registry, no control panel. The new version must answer before traffic switches, so
  a broken build never replaces a working one.
- **Real URLs.** `http://my-app.localhost` on your Mac, `http://my-app.local` on your phone,
  and `https://my-app.example.com` in production.
- **Your own server, any DNS.** One wildcard DNS record at any provider, set up once. Deploying
  never touches DNS. Without a domain, `sslip.io` addresses work right away.
- **Nothing on your Mac faces the internet.** A dev server runs as you, with your files and keys,
  so homebase never publishes it. What should be public is deployed into a container.
- **Settings live in the project.** `homebase.toml` holds how to start the dev server and how
  to deploy. Commit it, and a teammate or an agent with a fresh clone only has to run `homebase`.
- **Built for agents.** Never interactive, `--json` everywhere, stable error codes with hints
  and logs, and `homebase docs`: a guide plus a plan for the current folder.

## Install

With [Homebrew](https://brew.sh):

```sh
brew install semenov/tap/homebase
homebase init          # once: the proxy behind http://<name>.localhost
```

On Linux, homebase can deploy (everything under [On your server](#on-your-server)); dev servers
need macOS for now. Archives for Linux are on the
[releases page](https://github.com/semenov/homebase/releases/latest).

From source (Go and make): `make install`. It builds homebase's server helper first, which
homebase embeds. Clone with the git tags: the version comes from them.

### Updating

```sh
brew update && brew upgrade homebase
```

Running apps don't notice. The first command that talks to your server also updates homebase's helper there.
If you deploy from several computers, update homebase on all of them: once one has updated the
helper, an older homebase refuses to work with that server (`homebase_outdated`) and asks you to update it. It
would otherwise put its older helper back, which loses the settings of your apps that it doesn't know.
Versions up to 0.14 don't check this yet and still replace a newer helper, so update those first.

To go back to an older homebase on purpose, remove the helper from the server
(`ssh root@203.0.113.10 rm /usr/local/bin/shipd`), and the next command installs its own. Settings that the older
version doesn't know may get lost, and until then scheduled jobs and nightly backups don't run.

## On your Mac

```sh
cd my-app
homebase               # start it (or: homebase start)
homebase status        # state, URLs, port, logs; and the deployed app, if any
homebase logs -f       # follow its output
homebase open          # open it in the browser
homebase restart       # restart, re-reading homebase.toml
homebase stop          # stop it; it stays stopped after a reboot
homebase forget        # stop it and remove it from homebase; your files stay
homebase ls            # every dev server, and the apps on your server
```

Commands act on the project of the current folder, and they work from its subfolders too.
From anywhere else, name it: `homebase -a my-app logs`.

When something goes wrong, homebase tells you what happened and shows the server's output:

```
  ✗ my-app crashed while starting (exit 1)  [start_failed]

    │ Error: Cannot find module 'express'

    fix the error above, then run `homebase` again (the command is in homebase.toml)
```

## On your server

Any Ubuntu or Debian VPS you can `ssh` into as root, or as a user with passwordless sudo:

```sh
homebase server add root@203.0.113.10 --install --domain example.com
```

This installs Docker and Caddy if they are missing and makes the server your default. Then add
one DNS record at your DNS provider: `*.example.com → 203.0.113.10` (type A; if the provider is
Cloudflare, not proxied). Without `--domain`, apps get `https://<name>.203-0-113-10.sslip.io`,
which needs no DNS at all.

```sh
cd my-app
homebase deploy                 # build and release it
homebase status --prod          # URL, health, CPU/memory/disk, releases
homebase logs --prod -f         # the container's output
homebase releases               # who deployed what and when, from which commit
homebase rollback               # back to the previous release, or `rollback ID` to an older one
homebase env set API_KEY --prod # asks for the secret; it lives on the server, the app restarts
homebase db add                 # a Postgres database; the app gets DATABASE_URL
homebase server                 # the server: domains, memory, Postgres, disk, apps
```

Commands that exist on both sides (`status`, `logs`, `open`, `restart`, `env`) act on your Mac;
`--prod` sends them to the server. Deploying never happens by accident: only `homebase deploy`
deploys. Memory shown for an app is what its container's processes hold, close to their RSS:
cgroup memory use without file cache, keeping shared memory. `homebase server` also shows the
shared Postgres container (`ship-postgres`) and its memory. Memory limits and OOM warnings work
as before.

The container is replaced on every deploy, so keep data in one of two places:

- **Files and SQLite:** `volumes = ["/data"]` under `[deploy]`; the app gets `DATA_DIR=/data`.
- **Postgres:** `homebase db add`. One Postgres container on the server, a database per app,
  nightly backups (the last 7 are kept), `homebase db shell`, `db backup --download`,
  `db restore`.

Migrations: `release = "npm run migrate"` under `[deploy]` runs in the new image before traffic
switches; if it fails, the old release keeps serving.

### Files in volumes

```sh
homebase volume push films.db /data/films.db   # a file, or a folder's contents
homebase volume ls /data
homebase volume pull /data/films.db            # back to this machine
```

`push` works before the first deploy, for apps that can't start without their data. Transfers
show progress, reconnect when the connection drops and continue where they stopped when you run
the same command again, so a 20 GB file is fine. The app sees a file only once it is complete and
its checksum matches. A SQLite database the app has open is replaced only with `--restart`, which
stops the app for that moment.

### Scheduled jobs

```toml
[[deploy.jobs]]
name = "daily"
schedule = "0 5 * * *"             # cron: minute hour day month weekday
timezone = "Europe/Belgrade"       # default UTC
command = "npm run daily"
memory = "4g"                      # optional; the app's own limit doesn't apply to jobs
timeout = "4h"                     # default 24h
```

`homebase deploy` puts the list into effect. Each run gets its own container with the current
release's image and the app's env and volumes. A job never runs twice at once, and a deploy
doesn't touch a running one. `homebase job` and `homebase status` show the last results and the
next run; `homebase job run daily` runs it now, `homebase job logs daily` shows its output.

### Running a program once

```sh
homebase run --prod -- node scripts/fix-users.js --dry-run
homebase run --prod -- python - < report.py > report.csv
homebase run --prod sh          # a shell, in a terminal
```

`homebase run` starts a program on the server in a new container beside the running app, with the
current release's image and the app's env, secrets, volumes and database. Input, output and the exit
code are the program's. It works with the app's real data and nothing undoes what it does, so it
runs only with `--prod`; take a `homebase backup` before you change data.

The program is started without a shell: for pipes, `$VARIABLES` or several commands, use
`sh -c '...'`. It is stopped when you press Ctrl-C or the connection drops; what takes hours is better
a [job](#scheduled-jobs).

### Backups

```toml
[deploy]
backup = ["/data"]      # paths in volumes to save; leave out what can be rebuilt
```

Every night the server backs up each app: these files, its Postgres database, its env and
homebase's record of it. `homebase backup` takes one now, and the first time also sets up this
Mac to copy the backups every night over SSH into `~/Backups/homebase`. SQLite databases are
copied with SQLite's backup function while the app runs.

```sh
homebase backup                                  # now, and copy it here
homebase backup ls
homebase backup restore my-app --at 2026-12-18 --yes
homebase backup test my-app                      # unpack it somewhere else and check it
homebase backup key                              # put this into your password manager
```

Backups are encrypted and only changes are stored (both by [restic](https://restic.net)). The last
7 days, 4 weeks and 6 months are kept. `homebase status --prod` shows the last good backup and
warns when it is more than 2 days old. A new server gets an app back from the Mac's copies with
`homebase backup restore my-app --from root@old-server --yes`, then `homebase deploy`.

A third copy on another machine covers losing the server and the Mac together:

```sh
homebase backup offsite on backup@203.0.113.20   # any machine you reach with SSH
homebase backup offsite                          # where it is, what it has
```

The Mac sends new backups there each time it has copied them from the server. The other machine
needs no homebase and no root, only SFTP and the space, and it can't read the backups: the key
(`homebase backup key`) isn't there, so keep it in your password manager. On a slow line,
`--limit-mbit 4` leaves room for others. If both are lost, `homebase backup offsite fetch
backup@203.0.113.20 -s root@old-server` brings the copies to a new Mac, and `restore --from` goes on
from there.

### Monitoring

homebase sends no alerts itself. `homebase checks` lists what a monitoring system should watch: an
address for every deployed app, made from its domains and its `health`, and the systemd timers of jobs
and nightly backups. An agent on the server gets the same list as JSON from `shipd checks` (as root),
so new apps are watched as soon as they are deployed, with nothing to set up per app.

A job or a nightly backup that fails leaves its systemd service in the state `failed`, which most
monitoring agents report. `homebase docs` describes the fields of the list.

### Releases and rollback

`homebase releases` lists an app's last five versions: when each was deployed, by whom and from
which git commit, and the rollbacks and restarts in between. `homebase rollback 20270101-120000`
runs one of them again. A rollback changes only the code: volumes, the database and env vars stay
as they are.

A deploy or restart replaces the container, but not its log: `homebase logs --prod --previous` shows
what ran before, and `--release ID` any release in the list.

### Private apps

With `public = false` under `[deploy]` an app gets no domain and no proxy route. Other apps on the
server reach it at `http://<name>:<port>`, e.g. `http://movie-database:8080`. The address stays the
same across deploys and moves to a new release only once that is healthy.

### Ports of its own

An app that isn't a website, like a call, game or DNS server, can have public ports that go straight
to its container, past the proxy:

```toml
[deploy]
ports = ["8443/tcp", "3478/udp"]   # the same numbers inside the container
health = "tls:8443"                # or "tcp:8443", or a path as usual
public = false                     # no website; leave it out if there is one, too
volumes = ["/data", "/keys"]
backup = ["/data"]                 # what isn't listed, like /keys, stays out of the backups
```

The app sees the real address of its clients and brings its own certificate. Ports are open on IPv4
as soon as the app runs, also with ufw on: Docker's rules come first. A firewall at your hosting
provider still applies.

Only one container can have a port, so these apps are deployed in another order: stop the running
release, run the `release` command, start the new one, check it. If anything fails, the old release
is started again. That takes a moment without the app instead of zero downtime. `stop_first = true`
asks for the same order without `ports`, for an app whose files only one process may open.

### More domains, and renaming

```sh
homebase alias add api.example.com      # serve the app on another domain too
homebase alias add --redirect www.example.com    # lead visitors to the app's own domain instead
homebase alias rm api.example.com
homebase rename new-name                # new-name.example.com; the old domain stays an alias
```

An alias is another name in the app's proxy site, with its own certificate (or the wildcard one),
reaching the same container. It is not a redirect, so WebSocket and API clients keep working on
it. Aliases are listed under `aliases` in `[deploy]`; deploys add them, but only
`homebase alias rm` removes one, so clients never lose a domain by accident.

With `--redirect`, the other domain sends browsers to the same page on the app's own domain. In
homebase.toml such domains are under `redirects`. Use it for a website that moved, not for an address
that apps connect to: many of them don't follow redirects, and browsers remember one for long. When
[two apps share a domain](#two-apps-on-one-domain), the website can redirect from the old one while
the server beside it keeps answering there.

`homebase rename` keeps everything: volumes, env, the database, release history and rollback,
and the running container, which is renamed in place rather than restarted, so open connections
stay up. It updates `name` in homebase.toml (and the dev server's name on this Mac).
`--no-alias` drops the old domain right away. Docker volumes and the database can't be renamed
while in use, so they keep their old names (`ship-<old>-data`), and no new app can take the old
name while they do. Changing `name` in homebase.toml by hand instead would deploy a new, empty
app.

### Two apps on one domain

An app with `paths` answers only those on its domain, and another app can have the rest. A typical
use is a server with long-lived connections next to a website that changes often: deploying the
website doesn't touch the server.

```toml
name = "chat"                      # the server
[deploy]
domain = "chat.example.com"
paths = ["/v1/*", "/healthz"]
health = "/healthz"
```

```toml
name = "chat-site"                 # the website, in a folder of its own
[deploy]
domain = "chat.example.com"        # no paths: it gets everything else
```

`"/healthz"` is exactly that path, `"/v1/*"` everything under `/v1/` (but not `/v1` itself). The app
gets the path unchanged. Each app keeps its own releases, health check, env and volumes. Deploying,
rolling back, restarting, removing or crashing one leaves the other's paths and open WebSockets
alone. Paths nobody serves answer 404. If several apps claim a part of the same folder, the more
specific path wins; two apps with the same path, or two without `paths`, are refused before
anything is built.

To split the domain of an app that is already running, add `paths` to it and deploy it, then deploy
the other app. Its data, domain and aliases stay (`paths` apply on the aliases too). Its own paths
have no downtime, but clients reconnect once, as with any deploy of that app; the other paths
answer 404 until the second app is deployed.

### Secrets

An app's secrets live on the server, not in the project. To keep a value out of the command and
your shell's history, let homebase ask for it, or give it a file or a pipe:

```sh
homebase env set API_KEY --prod                             # asks, without showing it
homebase env set --from-file API_KEY=secrets/key --prod     # from a file (repeatable)
pbpaste | homebase env set API_KEY --prod                   # from a pipe
```

`homebase env set LOG_LEVEL=debug --prod` still works for what isn't secret. If the app can't do
without some variables, list their names in homebase.toml:

```toml
[deploy]
required_env = ["API_KEY", "DATABASE_URL"]
```

A deploy then stops before the build while the server has no value for one of them, and says which:

```
  ✗ nothing was built: the server has no value for API_KEY (required_env in homebase.toml)  [env_missing]
```

### A password for the site

To show a draft only to some people, close the site with a password:

```toml
[deploy]
password = true
```

```sh
homebase env set SITE_PASSWORD --prod    # asks for the password
homebase deploy
```

The browser then asks for a user name, which is always `guest`, and the password. The password is
kept on the server like other secrets, never in homebase.toml; without one the deploy stops before
the build. To open the site, remove the line and deploy.

This is for pages people open in a browser. Phone apps and API clients can't log in this way, so
don't use it for a server they connect to. Other apps on the same domain stay open.

### What gets built

| Project | Image |
|---|---|
| `Dockerfile` | used as is; the port from its `EXPOSE` |
| `package.json` | node:22; installs by lockfile, runs `build`, starts with `start`. No `start` but a `build`: a static SPA served by nginx |
| `requirements.txt` / `pyproject.toml` | python:3.12; Django and Flask with gunicorn, FastAPI with uvicorn |
| `go.mod` | a static binary on alpine |
| `Cargo.toml` | `cargo build --release`, run on debian-slim, dependencies cached in their own layer |
| `index.html` | a static site on nginx; hidden files and `*.md` stay out |

Every deploy shows what goes into the image and warns about secrets like `.env`.
`homebase eject` writes the generated Dockerfile into the project when you want control.

## Showing your work to others

homebase doesn't publish dev servers from your Mac, not even behind a secret link. A dev server
runs as you, with your files, SSH keys and browser sessions, and new holes in runtimes (Node,
Python, Go) are exploited within days of being published. Earlier versions had
`homebase share`; updating removes those shares and their tunnel.

To show something, deploy it: `homebase deploy` runs it in a container on your server, where a
hole in it stays away from your Mac. A draft can have
[a password](#a-password-for-the-site). On your own network, `homebase init --lan` makes dev
servers reachable at `http://<name>.local`.

## homebase.toml

The first run writes it, the first deploy adds `[deploy]`. Every field is optional.

```toml
name = "my-app"                    # my-app.localhost, my-app.example.com
start = "pnpm dev --port $PORT"    # dev server: runs via `zsh -lc` in this folder
port = 3000                        # pin the dev port (normally picked per machine)

[env]
API_URL = "http://api.localhost"   # dev server environment; committed, so no secrets

[deploy]
server = "root@203.0.113.10"
domain = "app.example.com"         # a custom domain instead of my-app.example.com
aliases = ["old.example.com"]      # more domains for the same app (`homebase alias`)
redirects = ["www.example.com"]    # domains that lead to `domain` instead
paths = ["/v1/*", "/healthz"]      # answer only these; another app on the domain has the rest
port = 3000                        # the port the app listens on in the container
health = "/healthz"                # must answer before traffic switches (default /); or "tcp:8443", "tls:8443"
ports = ["8443/tcp", "3478/udp"]   # public ports straight to the app ("Ports of its own")
stop_first = true                  # never run two releases at once; `ports` imply it
volumes = ["/data"]                # persistent paths
release = "npm run migrate"        # runs before traffic switches
memory = "256m"                    # memory limit
required_env = ["API_KEY"]         # no deploy until these are set on the server ("Secrets")
password = true                    # visitors need a password ("A password for the site")
backup = ["/data"]                 # what the nightly backup saves from the volumes
public = false                     # no domain: only other apps on the server reach it

[[deploy.jobs]]
name = "daily"
schedule = "0 5 * * *"             # cron: minute hour day month weekday
timezone = "Europe/Belgrade"       # default UTC
command = "npm run daily"        # see "Scheduled jobs"
memory = "4g"
timeout = "4h"                     # default 24h
```

The dev server gets its port in `$PORT`; the deployed app listens on `0.0.0.0:$PORT`. Flags
override the file and update it: `homebase --start '...'`, `--port N`, `--env KEY=VALUE`
(`--no-save` leaves the file alone). Put `--start` in single quotes, so that `$PORT` is
expanded by the server's shell rather than yours.

### What gets detected for dev

| Project | Command |
|---|---|
| `package.json` | the `dev` (or `start`) script, run with npm, pnpm, yarn or bun depending on the lockfile. Adds port flags for Next.js, Vite (SvelteKit, Remix, React Router), Astro, Nuxt, Angular, webpack, Gatsby; Create React App and plain Node read `$PORT` |
| `manage.py` | `python manage.py runserver 127.0.0.1:$PORT` |
| FastAPI / Flask | `uvicorn main:app --reload --port $PORT` / `flask --app app run --debug --port $PORT` |
| Rails | `bin/rails server -p $PORT` |
| `go.mod`, `Cargo.toml`, `deno.json` | `go run .`, `cargo run`, `deno task dev` (the app must read `$PORT`) |
| `index.html` | `python3 -m http.server $PORT` |

Python commands go through `uv run` or a local `.venv` when the project has one. If a Node
project has no `node_modules`, homebase stops and shows the install command instead of
starting a server that would crash.

## URLs

| URL | What | Set up with |
|---|---|---|
| `http://localhost:<port>` | the dev server, on this Mac | nothing |
| `http://<name>.localhost` | the dev server, on this Mac | `homebase init` |
| `http://<name>.local` | the dev server, from phones and computers on your network | `homebase init --lan` |
| `https://<name>.<domain>` | the deployed app | `homebase server add`, then `homebase deploy` |

- **`*.localhost` needs no DNS setup:** macOS resolves it to 127.0.0.1 itself. The proxy listens
  on port 80 without root (macOS allows that on all interfaces) and, unless LAN mode is on,
  rejects anything that doesn't come from this Mac. It keeps the browser's `Host` header and
  passes WebSockets through, so hot reload works. `http://localhost` lists all dev servers.
- **`.local` names** are announced over Bonjour through the Mac's own mDNSResponder, on the Wi-Fi
  or Ethernet address (never a VPN's). iOS and macOS resolve them natively; networks that keep
  devices apart (many guest and office Wi-Fi networks) block it. It is plain HTTP, so phone
  browsers turn off features that need a secure context; deploy the app when you need those.

## Using homebase with AI agents

Tell your agent *"run this with homebase"* or *"deploy this with homebase"*. It will read
`homebase --help` and then `homebase docs`: the full guide plus a plan for the current folder
(the detected dev command, missing dependencies, how the image would be built, which server).

To make every agent session know about homebase without being told:

```sh
homebase agents install   # Claude Code (as a skill), Codex, OpenCode, Gemini CLI
```

This adds a short, clearly marked note to each agent's global instructions.
`homebase agents uninstall` removes it.

For scripts and agents, every command takes `--json`:
- **Output:** stdout is exactly one object, either `{"ok":true,"data":…}` or
  `{"ok":false,"error":{"code","message","hint","logs"}}`. Progress goes to stderr.
- **Exit codes:** they depend on the kind of error; `homebase docs` lists them.
- **Waiting:** starting a dev server waits until its port is open, and a deploy until the new
  release answers, so a single command tells you whether it works.

## Commands

| Command | What it does |
|---|---|
| `homebase [dir]` | Detect, start and wait for the dev server (`--start`, `--port`, `--env`, `--no-save`, `--timeout`). Same as `homebase start` |
| `homebase status [--prod\|--local]` | This project: dev server and the deployed app |
| `homebase ls [--local]` | Every dev server, the apps on your server, and the setup |
| `homebase logs [-f] [-n 50] [--prod]` | The dev server's (or the app's) output. `--previous` and `--release ID`: an earlier release's. `logs proxy` shows homebase's own |
| `homebase open [--prod]` | Open it in the browser |
| `homebase restart [--prod]` / `stop` | Restart, re-reading homebase.toml / stop. `--all` for every dev server |
| `homebase forget` | Stop the dev server and remove it from homebase. Files are not touched |
| `homebase env [set K=V \| unset K] [--prod]` | `[env]` in homebase.toml, or the app's variables on the server. With `--prod` also `set K` (asks, or reads a pipe) and `set --from-file K=PATH` |
| `homebase init [--lan]` | Set up this Mac. Safe to run again |
| `homebase uninstall` | Stop everything homebase runs on this Mac (do this before `brew uninstall`). Settings are kept |
| `homebase deploy [dir]` | Build and release (`--domain`, `--port`, `--volume`, `--memory`, `--release`, `--remote-build`) |
| `homebase releases` | The app's last releases: when, by whom, from which commit |
| `homebase rollback [ID]` | Back to the previous release, or to one of the last five versions |
| `homebase rename NEW [--no-alias] [--domain D]` | Rename the app, keeping its data, releases and running container; the old domain stays an alias |
| `homebase alias [add\|rm DOMAIN]` | The app's other domains, served by the same container, or with `add --redirect` leading to its own domain |
| `homebase db add\|info\|shell\|backup\|restore` | Postgres for the app |
| `homebase volume ls\|push\|pull` | Files in the app's volumes; `push` works before the first deploy and resumes |
| `homebase backup [ls\|restore\|test\|key\|off]` | Back up now and copy it to this Mac; list, restore and test backups |
| `homebase backup offsite [on\|off\|fetch]` | A third copy of the backups on another machine |
| `homebase job [run\|logs\|stop NAME]` | Scheduled jobs: results and next runs, run one now, its output |
| `homebase run --prod -- PROGRAM [ARG...]` | Run a program once on the server, with the deployed app's image, env and data (`--memory`) |
| `homebase checks` | What a monitoring system should watch: addresses of all apps, timers of jobs and backups |
| `homebase destroy --yes [--data]` | Remove the app from the server; data is kept unless `--data` |
| `homebase eject` | Write the generated Dockerfile and .dockerignore into the project |
| `homebase server add user@host` / `server` | Set up a server (`--install`, `--domain`, `--wildcard`) / see how it does |
| `homebase agents install\|uninstall\|status` | Tell your coding agents about homebase |
| `homebase docs` | The full guide, plus a plan for the current folder |

Global flags: `--json`, `-a/--app NAME`, `-s/--server user@host`.

## How it works

On your Mac:

| What | Where |
|---|---|
| A dev server | launch agent `~/Library/LaunchAgents/dev.homebase.server.<name>.plist`, running `zsh -lc "<start>"` in the project folder with `PORT` set |
| Its output | `~/Library/Logs/homebase/<name>.log` |
| The proxy | launch agent `dev.homebase.proxy`, with its log in `proxy.log` |
| Registry: folders, ports, the server | `~/.config/homebase/servers.yaml` (mode 0600; `$HOMEBASE_CONFIG` overrides the path) |
| Per-project settings | `homebase.toml`, meant to be committed |

On your server, everything goes through `ssh`, so your keys, `~/.ssh/config` and ssh-agent work
as usual and nothing listens on extra ports:

```
your Mac                                        your server
────────                                        ───────────
homebase deploy ── docker build (linux/amd64|arm64)
                ── docker save | gzip ── ssh ─▶ docker load
                ── ssh ─────────────────────▶  shipd deploy
                                                 ├─ start the new container on 127.0.0.1:20000+
                                                 ├─ wait until it answers HTTP (or TCP, TLS)
                                                 ├─ run the release command (if any)
                                                 ├─ point Caddy at it (caddy reload, atomic)
                                                 └─ stop the old container
```

| On the server | What |
|---|---|
| `/usr/local/bin/shipd` | homebase's helper, installed and updated by homebase; an older homebase never replaces a newer one |
| `/var/lib/ship/` | app state, env vars (mode 0600), database dumps, and in `backup/` the encrypted backups and their key |
| `/etc/caddy/ship/<app>.caddy` | one route per app, imported from `/etc/caddy/Caddyfile`; a domain split by path, or a redirect, has its own file, `_path-<domain>.caddy` |
| Docker | containers `ship-<app>-<release>`, images `ship/<app>` (the last five versions), volumes `ship-<app>-*` (a renamed app keeps its old ones), `ship-postgres` |

The logs of earlier releases are in `/var/lib/ship/apps/<app>/releases/`.

Jobs are systemd timers (`ship-job-<app>.<job>`); their results and output are in
`/var/lib/ship/apps/<app>/jobs/`. A private app has an internal Docker network,
`ship-app-<app>`, that the other apps are in.

Every deploy reloads Caddy. The routes homebase writes set `stream_close_delay`, so a reload
doesn't cut the WebSockets of other apps (Caddy 2.7 and newer). Caddy closes connections that are
still open 24 hours after a reload, so clients with very long ones must be able to reconnect.

The names on the server come from ship, homebase's deploy half before the two merged; servers
set up by ship keep working as they are. If a server already runs nginx on port 443, homebase uses
it instead of Caddy: it writes `ship-<app>.conf` files (`ship-_path-<domain>.conf` for a domain split
by path) and the hashes of site passwords in `/etc/nginx/homebase-passwords/`, checks every change
with `nginx -t` and gets certificates with certbot. With `--wildcard cloudflare` (and a DNS API token), Caddy gets
one `*.<domain>` certificate, so new apps have HTTPS instantly.

## Coming from ship

homebase now includes ship. `homebase deploy` is `ship`, and the other commands keep their names
(`homebase status --prod` for `ship status`, `homebase logs --prod` for `ship logs`,
`homebase env … --prod` for `ship env`, `homebase server add` for `ship init`). homebase picks up
your default server from ship's config, reads `ship.toml` as `[deploy]` and moves it into
`homebase.toml` on the next deploy or run. Deployed apps keep running; nothing needs a redeploy.

## Development

```sh
make build                    # dist/homebase, with the server helper for linux/amd64 and arm64
make test
make release VERSION=x.y.z    # archives for the Homebrew cask in dist/release
```

- `internal/cli`: commands and output
- `internal/detect`: how to start a project (dev) and how to build its image (deploy)
- `internal/config`: the registry and homebase.toml
- `internal/launchd`, `internal/proxy`, `internal/bonjour`: the machinery on the Mac
- `internal/agent` (`cmd/shipd`), `internal/proto`: the helper on the server and its protocol

## License

[MIT](LICENSE)
