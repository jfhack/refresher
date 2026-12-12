# refresher

Automatic image refresh for Docker Compose projects.

refresher is a small daemon that runs on a Docker host as a systemd service.
It watches the image tags your Compose projects use (`nginx:1.31`,
`caddy:2-alpine`, ...). When a registry publishes a
new build of a tag, it waits until the tag has stopped changing, pulls it,
and redeploys the project with the **same `docker compose` command the
project was started with**, rebuilt from the labels Compose puts on its
containers.

- It checks registries with manifest `HEAD` requests, which don't pull and
  don't count against Docker Hub's pull limit.
- It pulls with `docker pull` and redeploys with `docker compose ... up -d`.
  It never recreates containers through the API by hand.
- It waits for a tag to stay unchanged for a while (`stable`), and it can
  limit redeploys to a maintenance `window`.
- It can rebuild images built from a Dockerfile when one of their base
  images changes (opt-in).
- It checks every redeploy and keeps the previous image for manual rollback.
- It backs off after failures and survives crashes and reboots in the middle
  of a redeploy.
- It writes logs only. There are no webhooks or notifications.

## Requirements

- Linux with systemd, Docker Engine and the Docker Compose v2 plugin
  (`docker compose version`).
- Supported architectures: amd64, arm64, armv7 and armv6 (Raspberry Pi
  included). The binary is static and has no other dependencies.

## Install

The installer is a POSIX shell script. Re-running it upgrades refresher and
keeps your configuration.

**System service** (runs as root and manages every Compose project on the
host's Docker):

```sh
curl -fsSLO https://github.com/jfhack/refresher/releases/latest/download/install.sh
sudo sh install.sh            # --system is the default for root
```

**User service** (runs as you; for rootless Docker, or a user in the `docker`
group):

```sh
sh install.sh                 # --user is the default for non-root users
```

| | system | user |
|---|---|---|
| Binary | `/usr/local/bin/refresher` | `~/.local/bin/refresher` |
| Config | `/etc/refresher/config.toml`, `conf.d/` | `~/.config/refresher/config.toml`, `conf.d/` |
| State | `/var/lib/refresher/` | `~/.local/state/refresher/` |
| Unit | `/etc/systemd/system/refresher.service` | `~/.config/systemd/user/refresher.service` |
| Logs | `journalctl -u refresher -f` | `journalctl --user -u refresher -f` |

The installer does the following:
- checks its prerequisites;
- downloads the release for your architecture and verifies it against
  `checksums.txt`;
- creates `config.toml` from the example, only if it doesn't exist yet;
- enables and starts the service.

In user mode it also does two things:
- it runs `loginctl enable-linger`, so the service keeps running when you
  log out;
- if it finds rootless Docker, it points the service at it.

Options:

```
install.sh [--system | --user] [--binary <path> | --version <vX.Y.Z>]
           [--no-start] [--force] [--yes]
install.sh --uninstall [--system | --user] [--purge] [--yes]
```

- `--binary <path>` installs a local build, or the `refresher` from an
  extracted release archive (run that archive's own `install.sh`).
- `--uninstall` stops and removes the service and the binary. `--purge` also
  removes the configuration and state; it asks first unless you pass `--yes`.
- `REFRESHER_REPO=<owner>/<repo>` downloads from another GitHub repository,
  such as a fork.
- `REFRESHER_DOWNLOAD_URL=<url>` sets a mirror of the release assets; the
  installer reads them from `<url>/<version>/`.

**One instance per Docker daemon.** Two refreshers watching the same Docker
would redeploy every project twice. The installer refuses to install a user
service next to a system one, and the reverse, unless you pass `--force`
(for example, when a user service talks to a separate rootless daemon).

## Rules for your projects

refresher rebuilds the Compose command from what Compose records on the
containers. Some things aren't recorded, so follow these rules:

1. **Start projects detached** (`docker compose up -d`).
2. **Variables must come from `.env`, an `--env-file`, or the compose file
   itself.** Shell-only variables (`FOO=bar docker compose up -d`) aren't
   recorded anywhere, so a redeploy can't reproduce them. Write
   `${VAR:?VAR is required}` so a missing variable makes the redeploy fail
   loudly instead of silently using an empty value.
3. **Don't move or delete the compose files of a running project.** The
   redeploy runs from the same files, env files and directory.
4. **A redeploy applies the compose files as they are on disk now**, including
   any edits made since the last `up`.

Also:

- **Only running services are tracked.** A redeploy names the services that
  were running (`up -d web db`), so stopped services stay stopped. If no
  service of a project is running, the project is skipped.
- **`--scale` isn't reproduced.** Put replica counts in the compose file
  (`deploy.replicas`).
- **An excluded image doesn't exclude its service from a redeploy.** If
  another image of the project triggers a redeploy, every running service is
  named, so Compose also applies the current compose files to the excluded
  service. refresher just never pulls the excluded image.
- **Containers not created by Compose are ignored**, and so are
  `docker compose run` containers.

## How it decides

For every tracked tag, refresher asks the registry for the tag's current
digest every `check_interval`. A service is **outdated** when either of
these is true:

- the registry's digest isn't one of the local image's digests;
- the local tag already points to a newer image than the one the container
  runs, for example after a manual `docker pull`.

A container that already runs the registry's digest is never outdated. If a
tag goes A → B → A, nothing happens.

A registry error (401, 404, 429, 5xx, timeout) is never treated as a change.
refresher logs it and backs off that tag (30 min, doubling up to 6 h).

### `stable` and `window`

Each time the registry shows a different digest for a tag, refresher
restarts that tag's `stable` timer.

- **Pull** happens once the digest has been unchanged for `stable` (the
  smallest `stable` of the projects using the image). Pulls don't wait for
  the window.
- **Redeploy** happens once all of these are true:
  - every outdated image of the project has been unchanged for the project's
    own `stable`;
  - those images are pulled;
  - the project isn't backing off after a failure;
  - the current time is inside the project's `window`.

  Only the start of the redeploy has to fall inside the window. Projects are
  redeployed one at a time.
- `window = "HH:MM-HH:MM"` uses the host's local time zone and may wrap past
  midnight (`"22:00-02:00"`). If a window is missed, refresher waits for the
  next one. On daylight saving time changes, a window that lies entirely in
  the skipped hour doesn't occur that day. A window that only starts in the
  skipped hour opens when the clocks jump. A repeated hour doesn't run twice.

**Example.** `stable = "1h"`, and the tag is re-pushed at 18:13, 18:46
and 19:35:

| `window` | Result |
|---|---|
| `""` (any time) | One pull and one redeploy at 20:35, an hour after the last push. |
| `"00:00-04:00"` | Pull at 20:35, one redeploy at 00:00. |
| `"00:00-04:00"`, plus another push at 23:30 | Pull at 00:30 and redeploy right away (inside the window). |

The pushes are 33 and 49 minutes apart. Each gap is shorter than `stable`,
so all three count as one change. If the gap is longer than `stable`, the
earlier build counts as a change of its own. With pushes at 17:13, 18:46
and 19:35, the 17:13 build has been stable for an hour at 18:13, so it is
deployed then, and the 19:35 build is deployed at 20:35. Choose `stable`
longer than the gaps between pushes you want grouped together.

### Redeploying: `changed` and `full`

Before any change, refresher checks two things:
- the project directory, every compose file and every env file exist;
- `docker compose ... config --quiet` succeeds. Warnings about unset variables
  are logged.

If either check fails, refresher skips the project, logs the reason and backs
off. Otherwise it runs one of these:

- **`changed`** (default): `docker compose ... up -d <running services>`.
  Compose recreates only the services whose image or configuration changed.
- **`full`**: `docker compose ... down <running services>`, then `up -d <running
  services>`. Everything restarts. Volumes and images are never removed.

Before running anything, refresher saves the exact plan. If refresher or the
host dies between `down` and `up`, the next start finishes the redeploy from
that plan.

**Apps that don't reconnect to their database.** In `changed` mode, a new
database image recreates only the database. If your app doesn't reconnect
after its database restarts, use `full`, or let Compose restart the app with
the database:

```yaml
services:
  app:
    depends_on:
      db:
        condition: service_healthy
        restart: true    # restart app when db is recreated
```

After a redeploy, refresher polls for up to `verify_timeout`. The redeploy
succeeds when every redeployed service runs the new image and is `healthy`
(if it has a healthcheck). Otherwise the project is marked `failed` and backs
off (30 min, doubling up to 6 h). There is no automatic rollback.

### Images it removes

refresher never runs a global prune. It only removes these, and only when no
container uses them:

- the image from two redeploys ago (the last replaced image is kept, see
  rollback below);
- images it pulled that were replaced by a newer push before they were ever
  deployed;
- with `keep_previous_image = false`, the replaced image right after a
  successful redeploy.

## Rebuilding images built from a Dockerfile

An image built with `docker compose build` isn't in a registry, so
refresher can't pull a new version of it. It can rebuild it instead when one
of its base images changes. This is off by default. Turn it on per service
with a label, or for every built service with `rebuild = true`:

```yaml
services:
  api:
    build: .
    labels:
      refresher.rebuild: "true"                  # watch the Dockerfile's base images
  frontend:
    build: ./frontend
    labels:
      refresher.rebuild: "node:26, nginx:1.31"   # watch these images instead
```

- **Base images.** With `true`, refresher reads the service's build section
  from `docker compose config` and collects the images its Dockerfile uses:
  `FROM`, `COPY --from=<image>` and `RUN --mount=from=<image>`, in the stages
  up to the build `target`. It fills in `ARG` defaults and the build args of
  the compose file, and skips stage names and `scratch`.
  - Base images matching `exclude_images` (`:latest` by default) or pinned by
    digest aren't watched. Images listed in the label are always watched.
  - If it can't read the Dockerfile (for example a git URL as the build
    context, or `FROM ${BASE}` with no value), `refresher check` says so.
    List the images in the label instead.
- **Noticing a change.** Base images are checked on their registries like
  any other image. refresher remembers which base digests the running image
  was built from. The first time it sees a service, it takes the current
  digests, so an image that is already out of date is rebuilt only at the
  next change. If you rebuild an image yourself, it starts again from yours.
- **Building.** Once a new base digest has stayed unchanged for `stable`,
  refresher runs `docker compose ... build --pull <services>`.
  - Builds don't wait for the `window`, because they don't touch the running
    containers. They run in the background, one at a time, for at most
    `build_timeout`.
  - A build that fails or times out leaves the containers alone, and the
    project backs off (30 min, doubling up to 6 h).
  - Stopping refresher stops a running build; it starts again later.
- **Redeploying.** The new image is then deployed like a pulled one: in the
  project's `window`, with the same checks, and the replaced image is kept
  for rollback. `refresher apply <project> --build` does all of it now.
  - If the build gives the same image (nothing changed for this service),
    there is nothing to redeploy.
  - With Docker's containerd image store (`docker info` shows
    `driver-type: io.containerd.snapshotter.v1`), Docker deletes the old
    image as soon as the build tags the new one, so there is no image to
    keep for rollback.

Keep in mind:

- **A rebuild uses the build context as it is on disk.** Uncommitted changes
  in it are built and deployed too. Package installs in the Dockerfile
  (`apt-get`, `npm install`) get newer packages as well.
- **Builds run as refresher's user** (root for the system service), with no
  terminal and no login session:
  - Build secrets from files work if that user can read them. Secrets from
    environment variables can come from the project's `.env`.
  - An SSH agent (`ssh: [default]`) isn't available to a service. Point to a
    key file without a passphrase instead, ideally a read-only deploy key:
    `ssh: ["default=/home/me/.ssh/deploy_key"]`.
  - Private base images need a `docker login` for that user, like any private
    image.
- **A service with a `build` section is rebuilt, never pulled**, once
  rebuilding is on for it, even if its `image` is in a registry. If the
  server should pull that image instead, label the service
  `refresher.rebuild: "false"`.
- Builds fill BuildKit's cache over time; `docker builder prune` empties it.

## Configuration

The configuration is TOML and is applied in layers; later layers win:

1. built-in defaults
2. `config.toml`
3. `conf.d/*.toml`, in lexical order
4. compose labels (unless `allow_labels = false`)

A missing config file is fine. Unknown keys are an error: the daemon refuses
to start, and a reload keeps the old configuration. Reload with
`systemctl [--user] reload refresher`. Show the merged result, and the files
it was read from, with `refresher config`.

| Key | Default | Meaning |
|---|---|---|
| `check_interval` | `"1h"` | How often each tag is checked against its registry (±10% jitter). |
| `stable` | `"1h"` | How long a new digest must stay unchanged before it is pulled and deployed. |
| `window` | `""` | When a redeploy may start: `""` for any time, or `"HH:MM-HH:MM"` in local time. |
| `mode` | `"changed"` | `"changed"` or `"full"` (see above). |
| `select` | `"all"` | `"all"` projects, or only `"labeled"` ones (any service with `refresher.enable=true` or `refresher.rebuild`). |
| `exclude_projects` | `[]` | Compose project names never managed. |
| `exclude_images` | `["*:latest"]` | Globs on the normalized reference (`docker.io/library/nginx:1.31`; `*` also matches `/`; untagged means `:latest`). A service labelled `refresher.enable=true` is tracked anyway. |
| `rebuild` | `false` | Rebuild services built from a Dockerfile when a base image changes (see above). |
| `keep_previous_image` | `true` | Keep the replaced image for rollback. |
| `allow_labels` | `true` | Let compose labels override `stable`, `window`, `mode`, `exclude_images` and `rebuild`. |
| `command_timeout` | `"10m"` | Maximum run time of one `docker pull` or `docker compose` command, except builds. |
| `build_timeout` | `"1h"` | Maximum run time of one `docker compose build`. |
| `verify_timeout` | `"2m"` | How long to wait for the redeployed services to run and be healthy. |
| `log_level` | `"info"` | `debug`, `info`, `warn` or `error`. |
| `log_format` | `"text"` | `text` or `json`. |

Per-project overrides:

```toml
[projects.myapp]
stable = "2h"
window = "03:00-05:00"
mode   = "full"
rebuild = true
build_timeout = "2h"
enable = false        # same as listing it in exclude_projects
```

`config.example.toml` documents every key.

### Compose labels

Set these on services in your compose file:

```yaml
services:
  web:
    image: nginx:1.31
    labels:
      refresher.enable: "true"        # needed when select = "labeled"
      refresher.stable: "30m"
      refresher.window: "02:00-05:00"
      refresher.mode: "full"
  cache:
    image: redis:8
    labels:
      refresher.enable: "false"       # don't track this service's image
  samba:
    image: ghcr.io/jfhack/samba:latest
    labels:
      refresher.enable: "true"        # tracked although *:latest is excluded
  api:
    build: .
    labels:
      refresher.rebuild: "true"       # rebuilt when a base image changes
```

- `refresher.enable` is set per service:
  - `true` tracks the service's image even if it matches `exclude_images`
    (unless `allow_labels = false`). With `select = "labeled"`, a project is
    managed if any of its services has `true`.
  - `false` stops refresher from tracking the service's image.
- `refresher.rebuild` is set per service and overrides `rebuild`:
  - `true` rebuilds the service when a base image of its Dockerfile changes;
  - a list (`"node:26, nginx:1.31"`) names the base images to watch;
  - `false` turns it off.

  With `select = "labeled"`, `true` or a list also selects the project. A
  label can hold only one value, so put all the images in one list.
- `refresher.stable`, `refresher.window` and `refresher.mode` apply to the
  whole project. If the services of one project disagree, refresher skips the
  project and logs which services disagree.
- Labels can't override `exclude_projects` or `[projects.<name>] enable =
  false`.

### Images refresher doesn't track

- references pinned by digest (`image: nginx@sha256:...`);
- locally built images (no registry digest), unless they are rebuilt (see
  "Rebuilding images built from a Dockerfile"). With Docker's containerd
  image store a built image has a digest too, so refresher can't tell it
  from a pulled one. It checks the registry for it, and if the image isn't
  there it logs a failed check and backs off. Label such a service
  `refresher.rebuild` or `refresher.enable=false`;
- images matching `exclude_images`, unless the service is labelled
  `refresher.enable=true`;
- services labelled `refresher.enable=false`.

refresher logs each of these once, with the reason. `refresher check
<project>` lists them.

### Registries and credentials

refresher reads registry credentials the way the docker CLI does, from
`$DOCKER_CONFIG/config.json`:
- `auths`;
- `credHelpers` and `credsStore`, through the `docker-credential-*` helpers
  in `PATH`.

The system unit sets `DOCKER_CONFIG=/root/.docker`, so `sudo docker login`
works for it. refresher never stores credentials.

Registries that Docker treats as insecure (`insecure-registries`, and
localhost) are reached the same way Docker reaches them.

## CLI

`refresher [global flags] <command> [arguments]`

| Command | Argument | Description |
|-|-|-|
| daemon | | run the service (used by systemd) |
| status | | show tracked images, pending projects, builds, timers, the next window, failures and previous images |
| | `--json` | print the state as JSON |
| check | | show the exact commands a redeploy would run, tracked, rebuilt and untracked services, the pending state and the output of `docker compose ... config`; exits non-zero if the project can't be redeployed |
| | `<project>` | the Compose project name |
| apply | | redeploy now, ignoring `stable`, `window` and backoff |
| | `<project>` | the Compose project name |
| | `--pull` | pull the project's tracked images first |
| | `--build` | rebuild the services refresher rebuilds first (`docker compose build --pull`) |
| reset | | forget the state (timers, failures, rollback image IDs) and start over; keeps the configuration |
| | `--yes` | don't ask for confirmation |
| config | | print the effective merged configuration |
| version | | print the version |
| help | | show the usage; `refresher <command> -h` shows a command's flags |

Global flags go before or after the command:

| Flag | Description |
|-|-|
| `--config <file>` | configuration file |
| `--state-dir <dir>` | state directory |
| `--log-level <level>` | `debug`, `info`, `warn` or `error`; overrides `log_level` |

Without `--config` and `--state-dir`, the paths depend on whether you are root
(see the table under Install). For the user service, run the CLI as that user.

`status`, `check`, `config` and `reset` work while the daemon runs. `apply`
and `reset` wait for a redeploy that is already running.

## Manual rollback

`refresher status` shows the image each project ran before its last
redeploy:

```
previous image of docker.io/library/nginx:1.31: sha256:4f1c...  (rollback: docker tag sha256:4f1c... docker.io/library/nginx:1.31, then docker compose ... up -d)
```

1. Stop refresher from redeploying the project again. It would otherwise see
   that the registry's digest differs from what runs, and redeploy the new
   image. Do one of these:
   - set `[projects.<name>] enable = false` and run
     `systemctl [--user] reload refresher`;
   - better, pin the old version in the compose file
     (`image: nginx:1.31@sha256:<digest>`).
2. Point the tag at the previous image: `docker tag <previous image ID> <reference>`.
3. Recreate the services with the project's usual command, for example
   `docker compose -f ... --env-file ... up -d`. `refresher check <project>`
   prints it.

Re-enable refresher for the project once a fixed image is published.

## Running it

- **Stopping.** `systemctl stop` sends SIGTERM to refresher only
  (`KillMode=mixed`). A `docker compose` command that is already running
  finishes (up to `command_timeout`), then refresher saves its state and
  exits. A running build is stopped instead, since it hasn't changed
  anything yet; it starts again after the restart.
- **Reloading.** `systemctl reload` (SIGHUP) re-reads the configuration.
- **Startup.** refresher waits up to about 2 minutes for Docker, then checks
  that `docker compose version` works. If the docker CLI's current context
  points at a different Docker daemon than the one refresher connects to,
  refresher exits with a message. Set `DOCKER_HOST` in the unit so both use
  the same daemon.
- **State.** The state is one JSON file, `state.json`, written atomically.
  If it is corrupt, refresher sets it aside as `state.json.corrupt-<time>`
  and starts fresh; timers restart, and nothing is lost that Docker doesn't
  know.
- **Removed images and projects.** An image no running service uses is no
  longer checked, and `status` lists it only on a "no longer used" line. Its
  state is kept for a day, and a project's for a week, so timers survive a
  reboot or a `down` / `up`.
- **Starting over.** `refresher reset` clears the state and keeps the
  configuration; a running daemon re-checks every image on its next cycle,
  and `stable` timers start again. It waits for a running redeploy, and keeps
  any project whose services refresher took down, since its saved plan is
  needed to bring them back. Images kept for rollback stay in Docker but are
  no longer tracked; it lists them so you can remove them.
- **One redeploy at a time.** The daemon, `refresher apply` and `refresher
  reset` take turns through lock files in the state directory, so two
  redeploys never run at once. `status` and `check` don't wait for them.
  The daemon's builds run beside redeploys, so a long build doesn't hold up
  the other projects.

## Security

**Access to the Docker socket is equivalent to root on the host.** This
applies to the system service, which runs as root, and to any user in the
`docker` group. refresher reads the compose and env files of every project it
manages and runs `docker compose` on them. Anyone who can edit those files
already decides what runs on the host, with or without refresher.

To limit what refresher touches, use `select = "labeled"`. To isolate a
user's projects, use rootless Docker with the user service.

The units use `NoNewPrivileges=true` and no further sandboxing.
`ProtectHome` and `ProtectSystem` would stop the docker CLI from reading
compose files under `/home` or writing `~/.docker`.

## Development

To build refresher or run its tests, you only need Docker; the toolchain
runs in containers:

```sh
docker compose run --rm dev make lint test       # gofmt, vet, shellcheck, unit tests
docker compose run --rm dev make build           # ./refresher
docker compose run --rm dev make dist            # release archives in dist/
docker compose run --rm integration              # integration tests (use your Docker daemon)
```

The containers run as UID and GID 1000 and join group 998 for the Docker
socket. If your IDs differ, set them:
`HOST_UID=$(id -u) HOST_GID=$(id -g) DOCKER_GID=$(stat -c %g /var/run/docker.sock)`.

- **Unit tests** need no Docker daemon.
- **Integration tests** start a throwaway registry and Compose project on
  your Docker daemon, run the real binary against them, and clean up after
  themselves. They leave other projects alone.
- **Installer tests** run `install.sh` in a container that boots systemd:

  ```sh
  docker compose run --rm dev make build dist VERSION=v0.0.0-test
  docker compose --profile tools up -d --build systemd
  docker compose --profile tools exec systemd sh /src/packaging/test/systemd-install-test.sh /src/refresher /src/dist v0.0.0-test
  docker compose --profile tools down
  ```

## License

MIT. See [LICENSE](LICENSE).
