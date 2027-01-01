# homebase: the full guide

homebase runs your projects in two places:

- On this Mac, the dev server. Each one is a launchd agent: it runs in the background,
  survives the end of your terminal or agent session, restarts after a crash, comes back
  after a reboot (until stopped) and logs to a file. A small proxy gives it a stable URL,
  `http://<name>.localhost`. It is never published to the internet: it runs as the user.
- On your server (any VPS you can ssh into), the deployed app ("prod"). `homebase deploy`
  builds a Docker image, uploads it over SSH and releases it behind Caddy (or an existing
  nginx) with HTTPS at `https://<name>.<domain>`. Releases have zero downtime: the new
  container must answer HTTP before traffic switches, otherwise the old one keeps serving.

Commands act on the project of the current folder (or a parent of it). From elsewhere pass
-a NAME. Commands that exist on both sides act on this Mac; --prod sends them to the server.

## Starting the dev server

In the project folder (or any subfolder of it):

    homebase [--json]

1. Works out the command, from (first match): --start, `start` in homebase.toml, or
   detection (see below).
2. Picks a port: --port, `port` in homebase.toml, the port it had before, or the first
   free one from 4000. The server gets it in $PORT and must listen on it.
3. Writes homebase.toml on the first run (and when flags change it). Commit it: anyone,
   or any agent, can then just run `homebase` in a fresh clone.
4. Starts the server and waits until the port accepts connections (--timeout, default 60s).
   On a crash or timeout it fails with the log output since the start.

Running it again is safe: if nothing changed and the server runs, it just reports it.
If homebase.toml or flags changed, it restarts with the new settings.

Flags: `--start '<cmd>'` (single quotes, so $PORT is expanded by the server's shell),
--port N, --env KEY=VALUE (repeatable), --no-save (don't write homebase.toml),
--timeout 2m, -a NAME (project name; default: the folder name).

Dev detection:

    package.json   dev/start/serve script with the package manager from the lockfile;
                   port flags for Next.js, Vite (SvelteKit, Remix, React Router), Astro,
                   Nuxt, Angular, webpack, Gatsby; Create React App reads $PORT
    manage.py      Django: runserver 127.0.0.1:$PORT
    FastAPI        uvicorn <module>:<app> --reload --port $PORT
    Flask          flask --app <module> run --debug --port $PORT
    Rails          bin/rails server -p $PORT
    go.mod         go run . (or ./cmd/<name>); the app must read $PORT
    Cargo.toml     cargo run; the app must read $PORT
    deno.json      deno task dev; the app must read $PORT
    index.html     python3 -m http.server $PORT --bind 127.0.0.1

Python commands use uv (uv.lock) or a local .venv/venv when present. Node projects
without node_modules fail with `dependencies_missing` and the install command.

## Deploying

Once per server (any Ubuntu/Debian VPS you can ssh into as root or with passwordless sudo):

    homebase server add root@1.2.3.4 --install [--domain example.com]

--install sets up Docker and Caddy. With --domain, apps get `https://<name>.example.com`; the
DNS is one record *.example.com → the server's IP
(not proxied), set up once at any DNS provider. Without a domain they get
`https://<name>.<ip-with-dashes>.sslip.io`, which needs no DNS at all.

Then, in the project folder:

    homebase deploy [--json]

The first deploy writes a [deploy] table to homebase.toml, with the server and these flags. Commit it.

    --domain app.example.com      custom domain (its DNS record must point at the server)
    --port 3000                   port the app listens on in the container (default: detected)
    --health /healthz             path that must answer non-5xx before the switch (default /)
    --start "cmd"                 start command in the image when there is no Dockerfile
    --volume /data                keep this container path across deploys (repeatable)
    --memory 256m                 memory limit; the app is restarted if it exceeds it
    --release "npm run migrate"   run in the new image before traffic switches
    --remote-build                build on the server instead of locally
    --timeout 90s                 health check timeout
    --no-save                     don't write homebase.toml

Once there is a [deploy] table, flags count for that one deploy and are not written into it: put
what should last into the file (without a `memory` line, for example, the next deploy has no limit).

What a deploy does, in this order: check the settings, build the image, upload it, run the `release`
command, start the new container, wait until it answers, switch the proxy to it, stop the old one.

How the image is built:

- `Dockerfile` in the root: used as is; port from its first `EXPOSE` (else 8080).
- `package.json`: node:22 image; installs with npm/pnpm/yarn by lockfile (npm for bun), runs the `build`
  script if present, starts with the `start` script (else `main`/server.js/index.js). No start
  script but a build script: a static SPA from `dist/` (or `build/` for react-scripts), served by
  nginx. Port 3000, a static SPA 80.
- `requirements.txt`/`pyproject.toml`: python:3.12. Django (gunicorn), FastAPI (uvicorn),
  Flask (gunicorn), else `python main.py|app.py`. Port 8000.
- `go.mod`: builds `.` or the single `./cmd/*` package. Port 8080.
- `Cargo.toml`: builds the package binary (or its only `[[bin]]`) in rust:1-bookworm and runs
  it on debian:bookworm-slim. Workspaces need a Dockerfile. Port 8080.
- `index.html`: served as a static site by nginx. Port 80. Everything in the image is public,
  so hidden files (`.env`, `.git`, `.claude`, ...), `*.md`, homebase.toml and `Dockerfile` are
  left out, and nginx refuses `/.anything` except `/.well-known`.

The container always gets `PORT=<port>`; the app must listen on `0.0.0.0:$PORT`. Without a
`.dockerignore`, `.git`, `node_modules`, `.venv`, `target`, `.env*` are left out. The exception is a
`Dockerfile` of your own that is built on this machine: then everything goes into the build, as with
plain docker, so add a `.dockerignore`. Every deploy
prints what goes into the image and warns about secrets; `homebase docs` shows the same for the
current folder before deploying. `homebase eject` writes the generated Dockerfile and
.dockerignore into the project so you can change them.

Docker must run on this machine to build locally; otherwise homebase builds on the server.

## Data on the server

The container is replaced on every deploy, rollback and restart, so anything written inside
it is lost. Keep data in one of two places:

- Files (uploads, SQLite): `volumes = ["/data"]` under [deploy]. Each path is a docker volume
  mounted into every release; the app gets `DATA_DIR=/data`. For SQLite, put the database file
  there and enable WAL mode. Removing a path from homebase.toml never deletes its volume.
- Postgres: `homebase db add` (works before the first deploy). The server runs one shared
  Postgres, not reachable from the internet; each app gets its own database and
  `DATABASE_URL`. Nightly backups, the last 7 are kept.

Migrations: `release = "npm run migrate"` under [deploy]. It runs once in the new image, with
the app's env and volumes, before traffic switches; if it fails (`release_command_failed`),
the old release keeps serving. It does not run on rollback or restart.

### Secrets and required variables

Variables of the deployed app are stored on the server, and setting one restarts the app. They can
be set before the first deploy. To keep a secret out of the command and the shell's history:

    homebase env set API_KEY --prod                  asks for the value, without showing it
    pbpaste | homebase env set API_KEY --prod        reads it from standard input
    homebase env set --from-file API_KEY=PATH --prod the contents of a file (repeatable, - is stdin)

Newlines at the end are left out; a value has one line and up to 64 KB. Without --prod only
KEY=VALUE works, since [env] in homebase.toml is committed.

`required_env = ["API_KEY", "DATABASE_URL"]` under [deploy] lists names of variables the app can't
do without. If the server has no value for one (or an empty one), `homebase deploy` stops before
the build with `env_missing`, which names them, and the running release stays. Only a deploy checks
this, not rollback, restart or `env unset`. `PORT` and `DATA_DIR` are set by homebase and don't
belong there. homebase before v0.15 ignores the list.

### Releases, rollback and old logs

    homebase releases                       who deployed what and when, from which git commit
    homebase rollback                       back to the previous version (again: forth)
    homebase rollback 20270101-120000       to the version of that release
    homebase logs --prod --previous         what ran before the last deploy, rollback or restart
    homebase logs --prod --release ID       the log of any release in the list

The server keeps the last five versions of an app, with the current one: their images, and the
logs of their containers (as much as Docker had, up to 30 MB each, compressed). Restarts are
in the list, too; `env set --prod` is one. A deploy with uncommitted changes says so. With less than a
tenth of the disk free, only the images of the current and the previous version stay.

A rollback changes only the code. Files in volumes, the database, env vars and the settings under
[deploy] stay as they are now, so check that the older version can read the newer data.
Releases made before homebase kept a history show no author and commit, and have no log.

### Files in volumes

    homebase volume ls [/data/...]              the volumes, or the files at a path
    homebase volume push FILE /data/films.db    upload as that file (/data/ = into the folder)
    homebase volume push FOLDER /data/x         upload the folder's contents into /data/x
    homebase volume pull /data/... [LOCAL]      download a file or folder (--force replaces)

Paths are the ones the app sees and must be inside a volume listed under [deploy]. push works
before the first deploy: put `volumes = ["/data"]` in homebase.toml, push, then deploy. Files get
the owner the image gives that folder, so an app that runs as a non-root user can write them.

Transfers show progress on stderr, retry by themselves when the connection drops, and continue
where they stopped when the same command runs again (unless the source changed). Files are
checked by SHA-256 and appear under their name only when complete. Files that are already there
(same size and time) are skipped; nothing is deleted. Replacing a file needs disk space for both.

SQLite: push refuses a local database with changes still in its -wal file (the hint has the
checkpoint command), and refuses to replace one the app has open (`confirmation_required`): run it
again with --restart, which stops the app for the moment of the swap. The upload is not repeated.

## Scheduled jobs

    [[deploy.jobs]]
    name = "daily"
    schedule = "0 5 * * *"          # cron: minute hour day month weekday; or @daily, @hourly...
    timezone = "Europe/Belgrade"    # default UTC
    command = "filmdb daily"        # runs with sh -c, or directly if the image has no shell
    memory = "4g"                   # optional; the app's own limit doesn't apply
    timeout = "4h"                  # default 24h; then it is stopped

A deploy makes the server's jobs match the file: new ones are scheduled, removed ones are gone.
Each run gets its own container: the image of the release that is current when it starts, the
app's env (secrets too) and volumes, and access to Postgres and private apps. One job never runs
twice at once: a run that is due while the last one is going is skipped. (Two different jobs can
overlap.) Deploys, restarts and rollbacks leave a running job alone. A run that was missed while
the server was down starts once it is back.

    homebase job                    schedule, next run, results of the last 10 runs
    homebase job run NAME [--wait]  run it now; it doesn't depend on your connection. --wait waits
                                    for the result and fails with `job_failed` if the job does
    homebase job logs NAME [-n 100] [-f] [--run ID]    output of the running or last run
    homebase job stop NAME

`status --prod` shows each job's last result and next run. States of a run: running, ok, failed
(exit_code), timeout, out_of_memory, stopped, interrupted (e.g. the server went down).

## Running a program once

    homebase run --prod -- node scripts/fix-users.js --dry-run
    homebase run --prod -- sh -c 'ls -la "$DATA_DIR" | head'
    homebase run --prod -- python - < report.py > report.csv      stdin and stdout work as usual

This runs a program on the server in a new container beside the running app: the image of the current
release, the app's env with its secrets, its volumes, Postgres and private apps. Use it instead of
ssh and docker for a one-off script, a data fix or a look into the files. The app goes on untouched, and
deploys don't touch the program.

- It works with the REAL DATA of the app, and nothing undoes what it does. So it never runs by itself and
  needs --prod; without it nothing is started (`confirmation_required`). Run only what the user asked
  for or what their task needs. Before changing data: `homebase backup`, and a dry run if there is one.
- The program is started as it is, without a shell and without the image's ENTRYPOINT. Pipes, $VARIABLES
  or several commands need sh -c '...' (if the image has a shell). It must be in the image: what .dockerignore
  leaves out isn't there, but a script can come over stdin. Files it writes outside volumes are lost.
- homebase's own options (--memory 1g, -a NAME) come before the program, all after it is the program's.
- homebase ends with the program's exit code. --json gives release, command, exit_code, stdout and stderr (the
  last 4 MB of each); if the program fails, the error is `run_failed` with exit_code and the end of its output.
- It is stopped (SIGTERM, 30 seconds later SIGKILL) when homebase ends or the connection drops. For hours of
  work use a job, which doesn't depend on the connection.
- The app's memory limit doesn't apply, nor does it get the app's ports. With `stop_first` the app still
  runs beside it, so don't open files that only one process may use.
- Meanwhile `rename`, `backup restore` and `volume push --restart` are refused. In a terminal,
  `homebase run --prod sh` opens a shell.

## Backups

    [deploy]
    volumes = ["/data"]
    backup = ["/data/app.db", "/data/uploads"]    # paths in volumes; leave out what can be rebuilt

Every night at 4 (server time) the server takes a backup of each app: the files in `backup`, its
Postgres database, its env and homebase's record of it. A deploy with `backup` turns this on;
`homebase backup` does too. Without a `backup` line the files in volumes are NOT saved, and
status says so; `backup = []` means that is intended.

    homebase backup [--all]         take one now and copy it to this Mac. The first time also sets
                                    up the nightly copy (--server-only: neither)
    homebase backup ls [APP]        date, size, and where each one is: server, here, or both
    homebase backup restore [APP] [--at DATE|ID] --yes
    homebase backup test [APP] [--at DATE|ID]
    homebase backup key             the encryption key
    homebase backup off             stop copying to this Mac; the copies stay

- The Mac copies new backups over SSH into `~/Backups/homebase/<server>`, a restic repository of its
  own: encrypted, only changes are stored, and what is copied is verified. It tries at 5 and a few
  times later in the day, or when it wakes up. Log: ~/Library/Logs/homebase/backup.log.
- Both sides keep the last backup of 7 days, 4 weeks and 6 months. `destroy --data` keeps backups.
- The key is on the server and in ~/.config/homebase/backup/ on the Mac. Tell the user to put it
  (`homebase backup key`) into a password manager, too: without it the backups are unreadable.
- SQLite databases are found by their content and copied with SQLite's backup function, then
  checked. In WAL mode the app doesn't notice; with a rollback journal, writes wait until the copy
  is done. The server needs free space for a second copy of the app's databases meanwhile.
- Appending to a database costs little. Small changes all over a big one can store most of it again
  every night, so watch the server's disk (`homebase server`); a backup that might not fit is refused.
- Other files are read in place, so a file that is being written can be saved half-written.
- A backup that fails (a missing path, a damaged database, no space) doesn't replace good ones;
  status shows why.

`restore` unpacks and checks the backup first, saves the present state as a backup of its own
("before a restore", kept for 30 days), and then stops the app only while the files and the database
are swapped. What the app wrote between that save and the stop is lost. Everything in the backed-up
paths is replaced, other files stay. The app keeps its env; --env restores that, too (except
DATABASE_URL). --at 2026-12-18 means the last backup up to the end of that day. It is refused while
a job or `homebase run` runs.

A new server: `homebase server add`, then `homebase backup restore APP --from root@old-server --yes`
takes the backup from this Mac's copies and brings back files, database and env; `homebase deploy`
in the project folder starts the app.

A third copy, on another machine, for when the server and the Mac are both lost:

    homebase backup offsite on USER@HOST[:FOLDER] [--limit-mbit N]    start, and copy all there now
    homebase backup offsite         where it is, how many backups, the newest, free space
    homebase backup offsite off     stop; what is there stays
    homebase backup offsite fetch USER@HOST[:FOLDER] -s root@SERVER   bring SERVER's copies back

- It is off unless turned on, and for all apps of the server. The machine is the user's choice: ask.
- The Mac sends it from its own copies, after each copy from the server, so the server can't reach
  it. Needed there: SSH without a password prompt (a name from ~/.ssh/config works), SFTP, space. An
  account that may only use SFTP is enough. 1 GB is left free there.
- FOLDER is `homebase-backups/<server>` in the home folder unless given. It is a restic repository
  with the same key, and keeps backups as long as the other two do. Part of it is read and checked weekly.
- The first copy may take hours on a slow line; if it is cut off, it goes on at night or when `on` runs again.
- Both gone: on a new Mac, `offsite fetch` asks for the key (or reads it from standard input), then
  `homebase backup restore APP -s root@new-server --from root@SERVER --yes`. Without the key the copy
  is useless, so the user must have it in a password manager.

`test` unpacks a backup into a temporary volume, runs SQLite's integrity check, loads the Postgres
dump into a temporary database, and removes both. The server does this weekly for every app.

## Monitoring

homebase sends no alerts. It tells a monitoring system what to watch on the server:

    homebase checks [--json]        from here
    shipd checks                    the same on the server, as root: {"ok": true, "data": {...}}

The list is made from the apps' records, so a new, renamed or removed app needs no change anywhere
else. It only reads and takes no locks: asking once a minute is fine. If a record can't be read, the
command fails rather than leave the app out: keep the last list then, and report the error.

`checks`, one for each address of each deployed app:

- app, container (of the current release; every deploy changes it)
- type, target: `http` and a URL (the health path on the domain), or `tcp` / `tls` and host:port
- from: `anywhere`, or `server` when the address works only on the server itself: private apps, health
  ports that aren't in `ports`, and apps with `paths` that don't include the health path. A site with a
  password has such a check besides those of its domains, where the proxy answers 401 even if the app is down
- alias: true when the address is on one of the app's aliases; one that redirects answers 301
- ok_below: for http, every status below it (500) is fine, as in a deploy; don't follow redirects
- any_certificate: true for `tls`: the app brings its own, so don't verify it

`timers`, the systemd timers that must be active: kind (job, backup, database_backup), app, job, timer,
service. The service ends up `failed` when a run fails, until the next good one: a job that exits with
an error, runs out of time or memory; a backup that fails for any app, or can't be unpacked in the
weekly test. A job stopped with `homebase job stop` is no failure.

An app with `ports` or `stop_first` is away for a moment during a deploy, so let a check fail for
more than a minute before it is an alert. An app that was removed with `destroy` is not in the list.

## Private apps

    [deploy]
    public = false

The app gets no domain and no proxy route. Other apps on the server, and their jobs, reach it
at `http://<name>:<port>`, e.g. `http://movie-database:8080`, where port is the one the app listens
on in its container. Deploy result and status have it as `url`, with `private: true`. The address
is permanent: a deploy moves it to the new release once that is healthy, a failed deploy leaves
it where it was. While the old release shuts down its address can still come up for a moment, so a
client that tries a single address and never retries may see a refused connection; most HTTP
clients try the next one. Apps deployed before the private one can reach it right away.

Without a `public` line an app stays what it is (a new one is public), so deploying from an older
checkout doesn't publish a private app. For a private app `aliases` are more such names, without
dots; `homebase rename` keeps the old name as one. Both replace the container, like a restart.

## Ports of its own

    [deploy]
    ports = ["8443/tcp", "3478/udp", "50000/udp"]    # "8443" means tcp
    health = "tls:8443"         # "tcp:PORT": accepts a connection; "tls:PORT": also a TLS handshake
    public = false              # no website; without this line the app has a domain as well
    volumes = ["/data", "/keys"]
    backup = ["/data"]          # /keys isn't listed, so no backup has it

For servers that aren't websites (calls, games, DNS, mail). Each port is public under the same number
on the server and goes straight to the container, not through the proxy: the app sees the client's
real address, and TLS with its own certificate is its own business (any certificate passes the
check). IPv4 only. The app must listen on 0.0.0.0. No ufw rule is needed, Docker's come first; a
firewall at the hosting provider still applies. 22, 80, 443 and 20000-29999 over tcp can't be used,
nor ports of other apps or programs: that is an error (`config`) before the image is built.

Two containers can't have the same port, so an app with `ports` is never run twice: deploy, rollback,
restart and `env set` stop the running release (it gets SIGTERM and 30 seconds), run the `release`
command, start the new one and check it. If any step fails, the old container is started again
and the error message says "the previous release is running again", or "THE APP IS DOWN" if that
didn't work either. This finishes on the server even if the connection drops, and after a reboot in the
middle the old release comes back. The app is away for about a second plus the time it takes to stop
and start; for a failed one, until the check gives up (--timeout, default 90s).

`stop_first = true` asks for the same without `ports`, e.g. for a database file that only one process
may open. The files are not rolled back with the app, so keep changes to them readable by the old
version. With `public = false` and no `port`, $PORT is the first tcp one of `ports`.

`health = "tcp:…"` and `"tls:…"` name a port in the container and work for any app. There is no check
for UDP. `status --prod` shows `ports`. `backup restore` on a new server doesn't bring back folders that
are not in `backup`: push them again (`homebase volume push`) before deploying.

## More domains, and renaming an app

An app can be served on more domains than its own: aliases. They are names in the same
proxy site, so they reach the same container, HTTP and WebSockets alike; they are not
redirects (WebSocket and API clients don't follow those). Each gets its own HTTPS
certificate, or the server's wildcard one if it covers the name. Their DNS must point at
the server (a `*.example.com` record covers every name under it).

    homebase alias                  list
    homebase alias add api.example.com
    homebase alias rm api.example.com

An alias can lead visitors to the app's own domain instead, to the same path there (status 301):

    homebase alias add --redirect www.example.com old.example.com

- In homebase.toml these are under `redirects`, not `aliases`. Only for domains that people open in a
  browser: many WebSocket and API clients don't follow redirects, so an address that apps connect to must
  stay a plain alias. Ask the user if you don't know who uses a domain.
- `alias add --redirect` makes a present alias a redirect, `alias add` the other way round. But browsers
  remember a redirect, some for long, so don't switch to try it out.
- Two apps on one domain (below) each decide for their own paths: the website can redirect from the old
  domain, while the server beside it goes on answering its `paths` there.
- The old domain still needs its DNS record and gets its certificate as before. In JSON, `aliases` has
  all of these domains and `redirects` those that redirect.

`alias add`/`rm` apply at once with a proxy reload (the app is not restarted) and update
`aliases` and `redirects` under [deploy] in homebase.toml. Deploys add what is listed there but never
remove one: removing a line from the file does nothing on the server, only `alias rm` does,
so clients on an alias don't break by accident. A domain belongs to one app at a time, unless
its apps split it by path (below).

    homebase rename NEW-NAME [--domain D] [--no-alias]    (-a OLD for another app)

renames the deployed app and keeps everything: volumes, env, database, release history
(rollback works across the rename) and the running container, which is renamed in place,
not restarted, so open connections and WebSockets stay up. Its domain becomes
`NEW-NAME.<server domain>` (or --domain) and the old domain stays as an alias unless
--no-alias. It updates `name` (or [deploy] name) in homebase.toml, and renames the dev
server on this Mac if it has the old name. Docker volumes and the Postgres database keep
their old names (`ship-<old>-data`, database `<old>`), which status shows as volume_prefix; no
new app can be deployed under the old name while they do (error `config`), so a stale
checkout that still says the old name fails instead of starting an empty app. Run it in
the project folder so homebase.toml is updated, commit the file, and switch clients to the
new domain before `homebase alias rm <old domain>`. A new `name` in homebase.toml without
`homebase rename` deploys a new, empty app.

## Two apps on one domain

    [deploy]
    domain = "chat.example.com"
    paths = ["/v1/*", "/pair", "/healthz"]

The app answers only these paths on its domain (and aliases). Another app with the same `domain`
and no `paths` gets all other paths, e.g. a website beside a WebSocket server; more apps with
`paths` of their own can join. "/pair" is exactly that path; "/v1/*" is everything under /v1/,
but not /v1 itself. Case doesn't matter with Caddy; nginx compares it. The path reaches the app
unchanged. If paths overlap ("/v1/*" and "/v1/files/*"), the more specific one wins.

- Each app has its own releases, health check (`health` is asked in its container directly, so it
  needn't be in `paths`), env, volumes and jobs. Deploy, rollback, restart, destroy or a crash of
  one doesn't affect the other's paths or open WebSockets.
- Paths that no app serves answer 404, e.g. when the website isn't deployed (yet).
- The same path in two apps, or two apps without `paths` on one domain, is an error (`config`)
  before the image is built, naming the other app.
- The file decides on every deploy: without `paths` the app wants the whole domain again.
- `status --prod` shows `paths` and `shared_with`.

To split the domain of a running app: 1. add `paths` to it and deploy it (same volumes, domain and
aliases; its clients reconnect once, as with any deploy); 2. deploy the other app with the same
`domain`. The other way round is refused, since the first app still has the whole domain. Between the
two steps the remaining paths answer 404.

## A password for the site

    [deploy]
    password = true

For a draft that not everyone may see. The server's proxy then asks every visitor for a user name and a
password before anything reaches the app: the user name is always `guest`, the password is the
variable SITE_PASSWORD of the deployed app. The file only says that there is one; never write the
password into it, it is committed.

    homebase env set SITE_PASSWORD --prod               asks for it, or reads a pipe
    homebase env set --from-file SITE_PASSWORD=PATH --prod
    homebase deploy

- Set it before the first deploy, too. Without a value the deploy stops before the build (`env_missing`),
  so the site is never open by mistake. Setting another one restarts the app, and then only that works.
- Only for pages in a browser. Phone apps, API clients, webhooks and pages that send an Authorization
  header of their own don't get past it (401): don't use it for an app they connect to.
- It closes the domain, aliases and all paths of this app, not those of another app on the same domain,
  nor its `ports`. The health check and other apps on the server reach the container directly, without it.
- The app doesn't see the Authorization header. It works with Caddy and with nginx. With nginx there is
  HTTPS only once certbot got a certificate; a warning says so when the password would go over http.
- To open the site, remove the line and deploy. `status --prod` has `password: true` while it is closed.
- There is one password for all. An app with accounts needs its own login.

## Showing a project to others

There is no way to publish a dev server from this Mac: it runs as the user, with their files
and keys, so a hole in it or its runtime would be a hole into the Mac. (`homebase share` of
older versions is gone; updating removes those shares and their tunnel.) To show a project,
deploy it (`homebase deploy`): it runs in a container on the server. Devices on the same
network can open dev servers at `http://<name>.local` after `homebase init --lan`. If only some people may
see it, close it with a password (above).

## homebase.toml

    name = "my-app"                       # project name: my-app.localhost, my-app.<domain>
    start = "pnpm dev --port $PORT"       # dev server, runs via zsh -lc in this folder
    port = 3000                           # optional: pin the dev port

    [env]                                 # dev server environment (committed: no secrets)
    API_URL = "http://api.localhost"

    [deploy]                              # all optional; the first deploy writes server
    server = "root@1.2.3.4"
    domain = "my-app.example.com"         # custom domain
    aliases = ["old-name.example.com"]    # more domains for the same app (homebase alias)
    redirects = ["www.my-app.example.com"] # domains that lead to `domain` instead
    paths = ["/v1/*", "/healthz"]         # only these; another app on the domain has the rest
    port = 3000                           # container port
    health = "/healthz"                   # or "tcp:8443", "tls:8443"
    ports = ["8443/tcp", "3478/udp"]      # public ports straight to the app, see above
    stop_first = true                     # stop the old release first; `ports` imply it
    start = "node dist/server.js"         # start command in the image, without a Dockerfile
    dockerfile = "deploy/Dockerfile"
    build = "remote"                      # build on the server
    volumes = ["/data"]                   # persistent paths
    release = "npm run migrate"           # runs before traffic switches
    memory = "256m"                       # removing it removes the limit
    required_env = ["API_KEY"]            # no deploy until these are set on the server
    password = true                       # visitors need SITE_PASSWORD, see above
    backup = ["/data"]                    # what the nightly backup saves; [] = nothing
    public = false                        # private: no domain, only other apps reach it
    name = "my-api"                       # app name on the server, if not `name`

    [[deploy.jobs]]                       # scheduled jobs, see above; one table per job
    name = "daily"
    schedule = "0 5 * * *"
    command = "npm run daily"

An old ship.toml is read as [deploy] and moved into homebase.toml on the next save.

## Commands

On this Mac:

    homebase [dir]          start the dev server (see above); `homebase start` is the same
    homebase status         this project: dev server and the deployed app if any
                            (--local: no SSH; --prod: only the deployed app)
    homebase ls             all dev servers, the apps on your server, and the setup (--local)
    homebase logs [-n 50]   the dev server's output; -f follows (never returns)
    homebase open           open it in the browser
    homebase restart        restart, re-reading homebase.toml (--all for every server)
    homebase stop           stop it; it stays stopped after a reboot (--all)
    homebase forget         stop it and remove it from homebase; files are not touched
    homebase env [set K=V | unset K]   [env] in homebase.toml, then restart
    homebase init           set up this Mac (proxy; --lan, --no-lan)
    homebase uninstall      stop everything homebase runs here; settings are kept. Run it
                            before `brew uninstall homebase`
    homebase logs proxy     the log of homebase's own proxy

On your server:

    homebase deploy [dir]           build and release (see above)
    homebase status --prod          URL, state, health, CPU/memory/disk, releases
    homebase logs --prod [-n 50] [-f] [--since 10m] [--previous | --release ID]
    homebase restart --prod         restart the current release (zero downtime, except with
                                    `ports` or `stop_first`; the same for rollback)
    homebase open --prod            open the deployed app
    homebase releases               the last releases: when, by whom, which commit (see above)
    homebase rollback [ID]          back to the previous release, or to one of the last five
                                    versions (zero downtime)
    homebase rename NEW [--no-alias] rename the app, keeping data; old domain stays an alias
    homebase alias [add|rm D]       the app's other domains; add --redirect: lead to its own
    homebase env --prod [--reveal]  env vars, stored on the server (0600); secrets go here
    homebase env set K=V --prod     set and restart (--no-restart to skip)
    homebase env set K --prod       the same, but asks for the value or reads it from a pipe
    homebase env set --from-file K=PATH --prod   the value is in a file (repeatable)
    homebase env unset K --prod
    homebase db add|info            Postgres database for the app; DATABASE_URL
    homebase db shell [-c "SQL"]    psql (interactive, or one statement with -c)
    homebase db backup [--download|-o FILE]
    homebase db restore FILE --yes  replace the database (pg_dump -Fc or .sql); backup first
    homebase volume ls|push|pull    files in the app's volumes (see above)
    homebase job [run|logs|stop N]  scheduled jobs (see above)
    homebase run --prod [--memory 1g] -- PROGRAM [ARG...]   run a program once with the app's
                                    image, env and data (see above)
    homebase backup [ls|restore|test|key|off]   backups (see above)
    homebase backup offsite [on|off|fetch]      a third copy on another machine
    homebase checks                 what a monitoring system should watch (see above)
    homebase destroy --yes          remove the app; KEEPS volumes, database, env
    homebase destroy --data --yes   also delete them (a final database backup is kept)
    homebase eject [--force]        write the generated Dockerfile + .dockerignore
    homebase server add user@host [--install] [--domain D] [--no-default]
                    [--wildcard cloudflare --dns-token-file FILE]   one *.D certificate
    homebase server                 the server: domains, memory, Postgres, disk, apps

Both:

    homebase agents install         tell coding agents on this machine about homebase
    homebase agents status|uninstall   which agents know, and remove the note again
    homebase docs                   this guide plus a plan for the current folder
    homebase version

Every command takes --json, except that `logs`, `job logs` and `db shell` print plain text.
HOMEBASE_JSON=1 in the environment does the same. -a NAME picks a project; -s user@host a server.
App name on the server: -a, [deploy] name, name, or the folder name.
Server: -s, [deploy] server, $HOMEBASE_SERVER, or the one from `homebase server add`.
Domain of an app: --domain, [deploy] domain, the one it had, `<name>.<server domain>`, or
`<name>.<ip>.sslip.io`.

## URLs

    http://localhost:<port>          the dev server, always
    http://<name>.localhost          through the proxy (`homebase init`)
    http://<name>.local              other devices on the network (`homebase init --lan`)
    https://<name>.<domain>          the deployed app

- `*.localhost` needs no DNS: macOS resolves it to 127.0.0.1 itself. The proxy listens on port 80
  without root and, unless LAN mode is on, rejects everything that doesn't come from this Mac. It
  keeps the Host header and passes WebSockets through, so hot reload works. `http://localhost` lists
  all dev servers.
- `.local` names are announced over Bonjour, on the Wi-Fi or Ethernet address (never a VPN's).
  Networks that keep devices apart (many guest and office ones) block them. It is plain HTTP, so
  phone browsers turn off features that need a secure context; deploy the app to try those.

## Updating

    brew update && brew upgrade homebase

Running apps don't notice. The first command that talks to the server also updates homebase's helper
there (shipd). From then on an older homebase on another computer refuses to work with that server
(`homebase_outdated`) until it is updated, too: it would put its older helper back, which loses
settings of the apps that it doesn't know. Versions up to 0.14 don't check this and still replace a
newer helper, so update those computers first.

Going back to an older homebase on purpose is for the user to decide: remove the helper
(`ssh root@1.2.3.4 rm /usr/local/bin/shipd`), and the next command installs its own. Settings that the
older version doesn't know may get lost, and until then jobs and nightly backups don't run.

Coming from ship: homebase includes it. `homebase deploy` is `ship`, `homebase server add` is
`ship init`, and status, logs and env take --prod. The default server comes from ship's config, and
ship.toml moves into homebase.toml. Deployed apps keep running; nothing needs a redeploy.

## JSON output

With --json stdout is exactly one object; progress goes to stderr:

    {"ok": true, "data": {...}}
    {"ok": false, "error": {"code": "...", "message": "...", "hint": "...", "logs": "..."}}

Dev server objects (homebase, status) have: name, state (running|stopped|crashed|
exited), last_exit, pid, uptime, port, listening, url, local_url, lan_url, dir, command,
env, log. `status` adds `prod` (the
deployed app, as `status --prod` returns it) or `prod_error` when the project has a [deploy]
table. `homebase ls` returns {"servers": [...], "machine": {...}, "deployed": {...}}.

Deploy result: url, aliases, tls, release.id, warnings[] (e.g. the certificate is not issued
yet because DNS does not point at the server), context (what went into the image).
`releases`: app, releases, newest first (id, current, kind: deploy|rollback|restart, deployed_at, by,
commit, subject, dirty, rollback_of, can_roll_back, has_log).
`status --prod`: url, domain, aliases, state, healthy, restarts, oom_kills (> 0: raise
`memory`), current and previous release, database, volumes, volume_prefix (set after a
rename), resources (cpu_percent, mem_bytes, mem_limit_bytes, volume_bytes, database_bytes).
`mem_bytes` is what the container's processes hold, close to their RSS: cgroup memory use
without file cache, keeping shared memory. Memory limits and OOM counts are unchanged.
Also private, and jobs: name, schedule, timezone, command, running, next, last (id, state, trigger,
started, finished, exit_code, error), and backup: last, bytes, error, copied, copied_to, offsite,
offsite_on, tested, warnings. `backup ls`: snapshots, newest first (id, app, kind, time, bytes, on_server,
on_this_machine). `server --json` lists the same per app, and the server's `postgres`
(cpu_percent, mem_bytes) when the shared `ship-postgres` container is running.
`volume ls`: volumes, files (path, size, mtime, dir). `volume push`: dest, written, replaced,
unchanged, bytes, restarted. `job`: jobs, each also with runs, newest first. `rename`: app, renamed_from, domain, aliases, url,
volumes (docker names), database, project_file (homebase.toml if updated), dev_server.
`alias`: app, domain, aliases, changed.

## Errors

    code                    exit  meaning
    usage                   2     wrong flags or arguments
    confirmation_required   2     it needs a yes: --yes, --restart or --prod, see the hint
    config                  3     settings or homebase.toml problem, or no server yet
    stack_not_detected      3     pass --start '<cmd>' (or add a Dockerfile to deploy)
    dependencies_missing    3     run the install command in the hint
    server_not_ready        3     the server lacks Docker or a proxy: server add --install
    homebase_outdated       3     a newer homebase set up the server: update this one, see the hint
    env_missing             3     variables in required_env aren't set on the server; see the hint
    build_failed            4     docker build failed; see logs
    upload_failed           4     the image didn't reach the server
    port_in_use             5     another program holds the port: --port N
    start_failed            5     the dev server's command exited; see logs
    not_listening           5     it runs, but not on $PORT
    launchd_failed          5     macOS refused to start the agent
    container_failed        5     the app crashed on start or didn't listen on $PORT
    health_check_failed     5     the app didn't answer in time; the old release still serves
    release_command_failed  5     the release command failed; the old release still serves
    proxy_config_failed     5     the server's proxy rejected the route
    database_failed         5     database operation failed
    deploy_in_progress      5     another deploy, upload, job or `homebase run` of the app runs; retry
    backup_failed           5     a backup, its copy or its test failed; see logs
    job_failed              5     `job run --wait`: the job failed; see logs
    run_failed              *     the program of `homebase run` failed: its own exit code (130: Ctrl-C)
    ssh_failed              6     `ssh user@host` must work without a password prompt
    server_not_found        7     no dev server here: run `homebase`, or pass -a NAME
    app_not_found           7     not deployed on the server: `homebase deploy`
    no_previous_release     7     nothing to roll back to, or its image is gone
    release_not_found       7     no such release is kept: see `homebase releases`
    internal                1     anything else

## Rules for agents

- On `homebase_outdated`, update homebase on this computer (`brew update && brew upgrade
  homebase`) and run the command again. Never remove or replace shipd on the server to get
  around it: an older one loses settings of the deployed apps.
- Prefer `homebase --json` over starting dev servers yourself, and `homebase deploy` over
  manual ssh/docker/nginx work.
- Never run `homebase logs -f`; use `homebase logs -n 100` (or `--prod`). If the app crashed and was
  restarted or deployed since, the cause is in `homebase logs --prod --previous`.
- Secrets go to the server with `homebase env set --from-file KEY=PATH --prod`, or through a pipe
  into `homebase env set KEY --prod`, so that the value is not in the command; never put them in
  homebase.toml, which is committed. List the names of those the app needs in `required_env`. On
  `env_missing`, ask the user for the values you don't have; don't make them up or empty the list.
- Ask before `homebase init`, `uninstall` and `server add`: they change the whole machine
  or the server. Never expose a dev server on this Mac to the internet by other means
  (ngrok, cloudflared, port forwarding); deploy it instead.
- Uploads can take long: run `homebase volume push` in the background and read its stderr. If it
  stops, run the same command again. Only pass --restart when the user accepts a short downtime.
- `homebase destroy` requires --yes and keeps data; only add --data when the user explicitly
  asks to delete the app's data.
- To rename a deployed app, use `homebase rename`, never a new `name` in homebase.toml (that
  deploys a new, empty app). Only run `homebase alias rm` when the user confirms no client
  uses that domain any more.
- Leave dev servers running when you are done unless the user wants them stopped.

## Files

    homebase.toml                         per project, meant to be committed
    ~/.config/homebase/servers.yaml       registry: folders, ports, server (0600)
    ~/Library/LaunchAgents/dev.homebase.* launch agents
    ~/Library/Logs/homebase/<name>.log    logs (also proxy.log, backup.log)
    ~/Backups/homebase/<server>/          this Mac's copies of the backups

On the server (the names come from ship, homebase's deploy half before the two merged):

    /usr/local/bin/shipd             homebase's helper; homebase installs and updates it
    /var/lib/ship/                   state, env vars (0600), database dumps; backup/ has the
                                     encrypted backups and their key
    /var/lib/ship/apps/<app>/        releases/ has old logs, jobs/ the results of jobs
    /etc/caddy/ship/<app>.caddy      one route per app; _path-<domain>.caddy for a domain split by
                                     path, or a redirect
    containers ship-<app>-<release>  on 127.0.0.1:20000-29999; ship-postgres has the databases
    volumes ship-<app>-*             a renamed app keeps the ones of its old name
    systemd timers                   ship-job-<app>.<job>, ship-snapshots, ship-backup

Everything goes through ssh, so keys, ~/.ssh/config and ssh-agent work as usual, and homebase opens no
port of its own.

- Caddy: every deploy reloads it, which doesn't cut the WebSockets of other apps (Caddy 2.7 and
  newer). It closes connections that are still open 24 hours after a reload, so clients with very
  long ones must be able to reconnect. With `server add --wildcard cloudflare` it has one
  `*.<domain>` certificate, so new apps have HTTPS at once.
- nginx: if it already serves port 443, homebase uses it instead. It needs certbot for the
  certificates. homebase writes `ship-<app>.conf` files and /etc/nginx/homebase-passwords/, and checks
  every change with `nginx -t`.
