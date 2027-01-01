<p align="center">
  <img src="docs/logo.svg" width="140" alt="homebase logo: a house shaped like the letter h, with light coming out of its open door">
</p>

<h1 align="center">homebase</h1>

<p align="center">
  <b>Run your projects on your Mac. Put them online on your own server.</b><br>
  One command each, with real URLs. Made for people and for AI coding agents.
</p>

```
$ cd my-app && homebase
  → Detected Vite: pnpm dev --port $PORT --strictPort
  → Wrote homebase.toml (commit it: anyone can now run `homebase` here)

  ● my-app is running

    URL       http://my-app.localhost

$ homebase deploy
  → Deploying my-app to root@203.0.113.10 (node-static, port 80)
  → Building the image for linux/amd64
  → Releasing

  ● my-app is live

    URL       https://my-app.example.com
```

homebase does two things:

- **On your Mac: `homebase`** starts a project's dev server. It works out the command, picks a free
  port and gives the project an address of its own. The server keeps running when you close the
  terminal, and comes back after a crash or a reboot.
- **On your server: `homebase deploy`** puts the project online with HTTPS. Any Ubuntu or Debian
  machine you can reach with SSH will do. If a new version doesn't start, the old one stays online.

You can use either one without the other.

**Contents:** [Install](#install) · [Start a project on your Mac](#start-a-project-on-your-mac) ·
[Put it online](#put-it-online) · [How do I…](#how-do-i) · [homebase.toml](#homebasetoml) ·
[AI agents](#ai-agents) · [When something goes wrong](#when-something-goes-wrong) ·
[Update and uninstall](#update-and-uninstall) · [How it works](#how-it-works) ·
**[Full guide](internal/cli/docs.md)**

## Install

On a Mac, with [Homebrew](https://brew.sh):

```sh
brew install semenov/tap/homebase
homebase init          # once: turns on the http://<name>.localhost addresses
```

On Linux, homebase can deploy, but not run dev servers. Get it from the
[releases page](https://github.com/semenov/homebase/releases/latest).

## Start a project on your Mac

```sh
cd my-app
homebase
```

That's all: open `http://my-app.localhost`. homebase recognizes Next.js, Vite, Astro, Nuxt, Angular and
other Node projects, Django, FastAPI, Flask, Rails, Go, Rust, Deno and plain HTML
([the whole list](internal/cli/docs.md#starting-the-dev-server)).

For anything else, say how to start it. homebase picks the port and passes it in `$PORT`; keep the
single quotes:

```sh
homebase --start './run.sh --port $PORT'
```

The command is saved in `homebase.toml`. Commit that file, and next time `homebase` is enough, for your
teammates too.

Every day:

```sh
homebase status        # is it running, and where
homebase logs -f       # its output, live
homebase open          # open it in the browser
homebase restart       # after changing homebase.toml
homebase stop          # stop it, until you run homebase again
homebase ls            # all your projects
```

These act on the project in the current folder. From anywhere else, name it: `homebase logs -a my-app`.

**On your phone:** run `homebase init --lan` once, and devices on the same Wi-Fi can open
`http://my-app.local`.

## Put it online

### 1. Connect your server (once)

You need a server with Ubuntu or Debian, from any hosting provider, that `ssh root@203.0.113.10`
opens without asking for a password. A user with passwordless `sudo` works, too.

**With a domain.** At your DNS provider, add one record of type A: `*.example.com` → `203.0.113.10`.
At Cloudflare, set it to "DNS only". Then:

```sh
homebase server add root@203.0.113.10 --install --domain example.com
```

**Without a domain.** Leave it out. Apps get addresses like `https://my-app.203-0-113-10.sslip.io`, which
work right away:

```sh
homebase server add root@203.0.113.10 --install
```

`--install` installs Docker and [Caddy](https://caddyserver.com), the web server that takes care of
HTTPS, if they are missing.

### 2. Deploy

```sh
cd my-app
homebase deploy
```

You get `https://my-app.example.com`. Run the same command for every new version.

No Dockerfile is needed for Node, Python, Go, Rust and plain HTML projects; if there is one, homebase
uses it. The app has to listen on `0.0.0.0` and the port in `$PORT`. The image is built on your Mac if
Docker runs there, otherwise on the server.

> [!IMPORTANT]
> Every deploy replaces the app's container, and files written inside it are lost. If your app stores
> anything, give it [a folder that stays](#keep-files-or-a-sqlite-database) or
> [a database](#add-a-postgres-database) first.

Every day:

```sh
homebase status --prod      # URL, health, memory, releases
homebase logs --prod -f     # its output, live
homebase releases           # who deployed what, and when
homebase rollback           # back to the previous version
homebase server             # the server itself: apps, memory, disk
```

`status`, `logs`, `open`, `restart` and `env` are about your Mac; add `--prod` for the server.

## How do I…

Short answers; each links to the details in the [full guide](internal/cli/docs.md).

### Set a secret or an environment variable

```sh
homebase env set API_KEY --prod                # asks for the value, without showing it
homebase env set LOG_LEVEL=debug --prod        # fine for what isn't secret
```

The values are stored on the server, never in the project, and the app restarts with them. To be warned
before a deploy that one is missing, list the names: `required_env = ["API_KEY"]` under `[deploy]` in
`homebase.toml`. [More](internal/cli/docs.md#secrets-and-required-variables)

For the dev server on your Mac, use the `[env]` table in `homebase.toml`. It is committed, so no secrets
there.

### Add a Postgres database

```sh
homebase db add
```

The app gets its address in `DATABASE_URL`. The server dumps the database every night and keeps the last
7 dumps. `homebase db shell` opens it, `homebase db backup --download` saves a copy here.

To run migrations on every deploy, before the new version goes live:

```toml
[deploy]
release = "npm run migrate"
```

If they fail, the deploy stops and the old version stays online. [More](internal/cli/docs.md#data-on-the-server)

### Keep files or a SQLite database

```toml
[deploy]
volumes = ["/data"]
```

What the app writes to `/data` survives deploys. The app finds the folder in `DATA_DIR`. To move files
in and out:

```sh
homebase volume push films.db /data/films.db     # also before the first deploy
homebase volume pull /data/films.db
```

Big files are fine: if the connection breaks, run the command again and it continues.
[More](internal/cli/docs.md#files-in-volumes)

### Back up

Say which files matter, deploy, and take the first backup:

```toml
[deploy]
volumes = ["/data"]
backup = ["/data"]
```

```sh
homebase deploy
homebase backup            # now; from then on, every night
homebase backup key        # save this key in your password manager!
```

Every night the server backs up these files, the Postgres databases and the variables of all apps, and your
Mac copies the backups to `~/Backups/homebase`. They are encrypted: without the key nobody can read
them, you included. Files in volumes that aren't listed in `backup` are not saved.

```sh
homebase backup ls
homebase backup restore my-app --at 2026-12-18 --yes     # replaces the app's present data
homebase backup offsite on me@203.0.113.20               # a third copy, on another machine
```

The last 7 days, 4 weeks and 6 months are kept. Backups can also bring an app back on a new server.
[More](internal/cli/docs.md#backups)

### Use another domain

Point the domain at the server, then put it into `homebase.toml` and deploy:

```toml
[deploy]
domain = "www.my-site.com"
```

The address the app had before stops working. To keep it, or to add more domains:

```sh
homebase alias add my-app.example.com                # the same app on one more domain
homebase alias add --redirect old-site.com           # leads visitors to the main domain
```

Redirect only what people open in a browser; many apps and API clients don't follow redirects.
[More](internal/cli/docs.md#more-domains-and-renaming-an-app)

### Rename an app

```sh
homebase rename new-name
```

Its data stays, and the old address keeps working. Don't just change `name` in `homebase.toml`: that would
deploy a second, empty app. [More](internal/cli/docs.md#more-domains-and-renaming-an-app)

### Show a draft only to some people

```toml
[deploy]
password = true
```

```sh
homebase env set SITE_PASSWORD --prod        # asks for the password
homebase deploy
```

The browser asks visitors for a user name, always `guest`, and this password. It is for websites, not for
servers that phone apps or API clients connect to. [More](internal/cli/docs.md#a-password-for-the-site)

homebase never publishes the dev server itself: that runs with access to all your files. To show a
project, deploy it.

### Run something on a schedule

```toml
[[deploy.jobs]]
name = "daily"
schedule = "0 5 * * *"             # every day at 5:00 (minute hour day month weekday)
timezone = "Europe/Belgrade"       # UTC if left out
command = "npm run daily"
```

After a deploy, `homebase job` shows results and the next run, `homebase job run daily` runs it now.
[More](internal/cli/docs.md#scheduled-jobs)

### Run a script once on the server

```sh
homebase run --prod -- node scripts/fix-users.js
homebase run --prod sh                                   # a shell
```

It runs next to the app, with its variables, files and database. This is the real data, and nothing undoes
the changes, so run `homebase backup` first. [More](internal/cli/docs.md#running-a-program-once)

### Limit an app's memory

`memory = "256m"` under `[deploy]`. An app that needs more is restarted; `homebase status --prod` shows
how much it uses and whether that has happened.

### Hide an app from the internet

`public = false` under `[deploy]`. Only other apps on the server can reach it, at `http://<name>:<port>`.
[More](internal/cli/docs.md#private-apps)

### Put a website and an API on one domain

Give both apps the same `domain`, and one of them `paths`:

```toml
[deploy]
domain = "chat.example.com"
paths = ["/v1/*", "/healthz"]      # this app answers these; the other one gets the rest
```

Each is deployed on its own, without disturbing the other. If one of them has the whole domain already,
deploy that one with `paths` first. [More](internal/cli/docs.md#two-apps-on-one-domain)

### Deploy something that isn't a website

A game, call or DNS server can have public ports of its own:

```toml
[deploy]
ports = ["8443/tcp", "3478/udp"]
health = "tcp:8443"                # how to check that it works
public = false                     # no website
```

Only one version at a time can hold a port, so such an app is away for a moment during a deploy.
[More](internal/cli/docs.md#ports-of-its-own)

### Get an alert when an app is down

homebase sends none itself. `homebase checks` lists the addresses and scheduled jobs that a monitoring
service should watch. [More](internal/cli/docs.md#monitoring)

### Change how the image is built

`homebase eject` writes the Dockerfile that homebase would use into your project. From then on, it is
yours. [What homebase builds](internal/cli/docs.md#deploying)

### Remove an app

```sh
homebase forget                      # the dev server on your Mac; your files stay
homebase destroy --yes               # the app on the server; its data is kept
homebase destroy --data --yes        # the app and its data
```

## homebase.toml

homebase writes this file for you, and every line is optional. A typical one:

```toml
name = "my-app"                    # my-app.localhost, my-app.example.com
start = "pnpm dev --port $PORT"    # how to start the dev server

[env]                              # variables of the dev server; no secrets
API_URL = "http://api.localhost"

[deploy]
server = "root@203.0.113.10"
health = "/healthz"                # must answer before a new version goes live (default: /)
volumes = ["/data"]                # folders that survive deploys
backup = ["/data"]                 # what to back up from them
release = "npm run migrate"        # runs before a new version goes live
required_env = ["API_KEY"]         # no deploy without these
```

Commit it. [All settings](internal/cli/docs.md#homebasetoml)

## AI agents

```sh
homebase agents install
```

From then on Claude Code, Codex, OpenCode and Gemini CLI know about homebase, and you can just say *"run
this"* or *"deploy this"*. Without it, say *"with homebase"*; the agent finds the rest in `homebase docs`, which
prints the full guide and a plan for the current folder.

homebase suits scripts, too: results as JSON with `--json`, fixed
[error codes](internal/cli/docs.md#errors), and a command returns only once the app really answers.

## When something goes wrong

homebase says what happened, shows the output and suggests what to do:

```
  ✗ my-app crashed while starting (exit 1)  [start_failed]

    │ Error: Cannot find module 'express'

    fix the error above, then run `homebase` again (the command is in homebase.toml)
```

| What you see | What to do |
|---|---|
| The dev server runs, but the page doesn't open | `homebase status`, then `homebase logs`. If `http://<name>.localhost` doesn't work for any project, run `homebase init` |
| `not_listening` | The command must use the port in `$PORT`. Check `start` in `homebase.toml` |
| `ssh_failed` | `ssh user@host` must work without asking for a password |
| `health_check_failed`, `container_failed` | The app must listen on `0.0.0.0:$PORT`. The output above the message says more; the old version is still online |
| No HTTPS right after the first deploy | The DNS record doesn't point at the server yet, or is proxied. The certificate comes by itself once it is right |
| The app crashed and restarted | `homebase logs --prod`; from before the last deploy: `homebase logs --prod --previous` |
| `homebase_outdated` | Another computer has a newer homebase. Update this one |

[All error codes](internal/cli/docs.md#errors)

## Update and uninstall

```sh
brew update && brew upgrade homebase
```

Running apps don't notice. If you deploy from several computers, update all of them: once one has
updated the server, older versions may refuse to work with it. Versions up to 0.14 don't refuse but
can lose settings of your apps, so don't deploy with those any more.
[More](internal/cli/docs.md#updating)

To uninstall:

```sh
homebase uninstall          # stops everything homebase runs on this Mac
brew uninstall homebase
```

Your projects, settings and the apps on your server stay.

## How it works

**On your Mac**, each dev server is a launchd agent, the same mechanism macOS uses for its own background
programs. A small proxy on port 80 leads `http://<name>.localhost` to the right port, and turns away
other devices unless you ran `homebase init --lan`. Nothing is published to the internet.

**On your server**, apps are Docker containers behind Caddy. There is no control panel, and homebase opens no
port of its own: everything goes through your SSH connection. A deploy goes like this:

1. Build the image on your Mac, or on the server if Docker doesn't run here.
2. Upload it over SSH; no registry is involved.
3. Run the `release` command, if there is one.
4. Start the new version next to the old one and wait until it answers.
5. Switch visitors over and stop the old version.

If any step fails, the old version stays online. If nginx already serves the server's websites, homebase
works with it instead of Caddy. [Where everything is](internal/cli/docs.md#files)

## Development

```sh
make build                    # dist/homebase, with the server helper for linux/amd64 and arm64
make install                  # builds and installs it with Go
make test
make release VERSION=vX.Y.Z   # archives for the release and the Homebrew cask in dist/release
```

Clone with the git tags: the version comes from them.

- `internal/cli`: commands and output; `docs.md` there is the full guide, which `homebase docs` prints
- `internal/detect`: how to start a project (dev) and how to build its image (deploy)
- `internal/config`: the registry and homebase.toml
- `internal/launchd`, `internal/proxy`, `internal/bonjour`: the machinery on the Mac
- `internal/agent` (`cmd/shipd`), `internal/proto`: the helper on the server and its protocol

`go test ./internal/cli` also checks this README and the guide: that links lead somewhere, and that every
command and setting is described.

## License

[MIT](LICENSE)
