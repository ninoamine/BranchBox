# BranchBox

BranchBox gives every Git branch its own disposable environment: a running app,
its own URL and its own databases. Test branches side by side, and try a
migration before it reaches a database you care about.

```
$ branchbox up feature/login
feature/login is up: http://feature-login.localhost:8080

$ branchbox list
BRANCH          COMMIT    STATUS    URL
feature/login   a24dc2c   running   http://feature-login.localhost:8080
new-schema      547b698   failed    -

$ branchbox logs new-schema         # see why it failed
$ branchbox exec feature/login postgres psql -U app    # look into its database

$ branchbox down feature/login      # remove the containers, keep the databases
$ branchbox delete feature/login    # remove everything, databases included
```

BranchBox runs on your own machine, with Docker only. There are two ways to use it:
the command line, described first, and a [web version](#web-version), which is
being built.

## Install

You need Git, Docker with Compose (Docker Desktop with WSL integration works),
and Go 1.26 or later to build it. On Windows, run it inside WSL.

```
go install github.com/ninoamine/branchbox/cmd/branchbox@latest
```

## Set up a project

BranchBox uses the `docker-compose.yml` you already have. Add a `branchbox.yml`
next to it:

```yaml
web:
  service: app          # the Compose service that serves HTTP
  port: 3000            # the port it listens on inside the container
  health: /healthz      # optional: wait until this path answers below 400
databases: [postgres, valkey]
```

Optional settings:

```yaml
migrate:                # for apps that do not migrate when they start
  service: app          # a new container of this service, which needs a shell
  command: npm run migrate
seed:                   # runs once, when the databases are new and no dump is given
  service: postgres     # inside this running service
  command: psql -v ON_ERROR_STOP=1 -U app -d app
  file: db/seed.sql     # optional: given to the command as its input
compose: [compose.yml, compose.dev.yml]   # default: what docker compose finds
timeout: 2m             # how long the app may take to answer
```

If a branch has no `branchbox.yml`, the one in your repository's root is used.

## Start with real data

An empty database does not show that a migration breaks on existing rows. Copy the
PostgreSQL database of another branch that is running:

```
branchbox up feature/login --from master
```

Or give a branch a PostgreSQL dump, for data that comes from anywhere else:

```
pg_dump -Fc my_database > my.dump     # a full dump, not --data-only
branchbox up feature/login --data my.dump
```

- `--from` runs `pg_dump` in the other branch's container and then works like
  `--data`. The other branch is only read. Large databases take a while to copy.
- `up` restores the dump first, then runs the branch's migrations. A full dump
  includes the table in which your migration tool records what it has applied,
  so only the newer ones run.
- Each branch has its own data: give every branch the same dump, a different one,
  or none to start empty.
- Running `up` again, without `--data` or `--from`, keeps the branch's database.
  `up --fresh` restores the same dump and runs the migrations again. To change the
  data of a branch that already has databases, or to take a new copy of the other
  branch, add `--fresh` to `--data` or `--from`. To go back to empty, `delete` the
  branch first.
- BranchBox keeps a copy of the dump in `BRANCHBOX_HOME`, outside your repository,
  until you `delete` the branch. With `--data`, it never connects to the database
  the dump came from. Remove personal data before you dump a production database.
- The dump goes into the first PostgreSQL listed under `databases`, whose
  version must not be older than the one it came from. All tables belong to
  `POSTGRES_USER`; the original owners and permissions are not restored. Valkey
  starts empty, and the `seed` does not run.

## Look inside a branch

```
branchbox logs feature/login                      # all services
branchbox logs feature/login app --tail 50 -f     # one service, and keep following
branchbox exec feature/login app sh               # a shell in the app
branchbox exec feature/login postgres psql -U app -c 'select count(*) from users'
branchbox exec feature/login postgres psql -U app < query.sql
```

- Services have the names from your Compose file.
- `logs` also works for a service that stopped, until you run `down`. The output
  of a `migrate` command is only shown by `up`.
- `exec` needs a running service. Everything after the service's name is the
  command, options included. `exec` exits with the command's exit code, so it can
  be used in scripts.

## How it works

- **Code:** `up` runs the branch's latest *local commit*, from a clone of its
  own. Your checkout is not touched, and uncommitted changes are not included.
  The `.env` file in your repository's root is copied along.
- **Databases:** they start empty, or with the data you give, and are filled by
  your migrations and seed.
  Running `up` again rebuilds the app and keeps the data; `up --fresh` wipes the
  branch's volumes first. Services listed under `databases` always get a volume
  per branch. BranchBox refuses to start if one would write to storage that
  other branches share. PostgreSQL and Valkey are the tested ones.
- **Migrations:** if one fails, `up` fails, prints the logs and exits with 1.
  The databases stay as they are, so you can look at them.
- **Isolation:** each branch has its own containers, network, volumes and image
  tags. Published `ports` are dropped, so branches never compete for one. To
  reach a database, use `branchbox exec`.
- **URLs:** one small nginx container listens on `127.0.0.1:8080` and forwards
  `<branch>.localhost` to the right app. It is removed when no branch runs.
  Two repositories cannot both use the same branch name at the same time.

What is outside the Compose project is not isolated: a cluster, a cloud account
or a folder outside the repository that your app uses is the same for all
branches.

| Variable | Meaning |
| --- | --- |
| `BRANCHBOX_PORT` | Port of the URLs (default `8080`) |
| `BRANCHBOX_HOME` | Where clones, state and dumps are kept (default `~/.local/share/branchbox`) |

## Web version

BranchBox runs in a container: you connect repositories and deploy their branches
from the page, into the same Docker. You choose which branches
update themselves when you push.

In a clone of this repository:

```
docker compose up -d --build
```

Open http://localhost:8090, create your account and connect a repository by its
HTTPS address. Then choose a branch and click Deploy. The repository needs the same
`branchbox.yml` as for the command line. If a branch has none, the one of the default
branch is used.

- **Private repositories** need an access token that can read them. On GitHub,
  create a [fine-grained token](https://github.com/settings/personal-access-tokens/new)
  for only that repository, with the permission *Contents: Read-only*.
- **Settings** are what you have in the `.env` file on your machine. A branch gets
  them each time you deploy it. On its page, a branch can have settings of its own,
  which are added to those of the repository or replace them.
- **Pushes:** BranchBox looks for them every minute. For each branch you choose, when
  you deploy it or later on its page, whether new commits are deployed automatically.
  It is off at first. The data is kept, so new migrations run on it. A branch that you
  stopped waits for your click. When a branch with automatic deployment is deleted from
  the repository, it is stopped, and its data stays until you delete it.
- **Databases** keep their data when you deploy again or stop a branch. A new branch
  starts empty, with a copy of the PostgreSQL data of a branch that is running, or
  with a dump file that you upload (`pg_dump -Fc my_database > my.dump`). *Redeploy
  with other data* replaces the data of a deployed branch in the same ways. *Download
  data* gives you the PostgreSQL database of a running branch as such a file. Dumps are
  not encrypted.
- **Restarts:** after your machine or Docker restarts, BranchBox starts the branches
  again that were running, as they were. Those that you stopped stay stopped.
- **Terminal:** on a branch's page you can open a shell in one of its services, for
  example to run `psql`. Leaving the page ends it, with what was started from it. An
  image that contains only its program has no shell.
- **Files outside the repository:** a Compose file that mounts something from your
  home folder, such as `~/.kube`, gets an empty folder instead.
- **Secrets:** the token and the settings are encrypted, and the page never shows them
  again. BranchBox creates the key in its volume, so a copy of the whole volume can be
  read. To keep the key apart, put a `BRANCHBOX_SECRET_KEY` of at least 16 characters
  in the `.env` file before you start BranchBox, for example from
  `openssl rand -hex 32`. Then do not lose it: with another key, you have to enter the
  secrets again. The settings of a deployed branch are also in the clear in
  BranchBox's volume and in the branch's containers, because the app reads them there.
- **Password:** click your name to change it. If you forgot it, run
  `docker compose exec branchbox branchbox reset-password` to get a new one.
- **Address:** one port serves everything, the UI on `localhost` and each branch on
  `<repository>-<branch>.localhost`. Choose another port with `BRANCHBOX_PORT`.
- **Access:** BranchBox controls Docker through `/var/run/docker.sock`, and whoever
  controls Docker controls the machine. The port is only open to your own machine;
  do not publish it on a network. Code from the branches you deploy has the same
  power, because a Compose file can mount any folder.
- **Data:** accounts and branches are kept in the volume `branchbox_data`.
  `docker compose down` keeps it, `docker compose down -v` deletes it.
- **Command line:** it goes on working next to the web version. The two do not see
  each other's branches.

## Develop

```
go test ./...
BRANCHBOX_E2E=1 go test ./...   # also runs a real app in Docker
```
