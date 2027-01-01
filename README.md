# Khnum

Khnum runs trusted, locally defined HTTP health checks and measures disk space
from the CLI or through a panel backed by SQLite. Local use needs no external database,
account or cloud service.

## Try it locally

### From a release archive

Download `khnum-<platform>.tar.gz` and `SHA256SUMS` from the GitHub Releases page,
verify the digest, unpack, and start the bundled demo probe:

```sh
sha256sum --ignore-missing -c SHA256SUMS
tar xzf khnum-linux-amd64.tar.gz
./khnum version
./examples/khnum-probe
```

### From source

From the repository root, build the binary, run the tests and start the demo
probe server:

```sh
go build -trimpath -o khnum .
go test ./...
go run ./examples/probe
```

### Run one check from the CLI

In another terminal, run either command from the same directory:

```sh
./khnum examples/check.json
./khnum -json examples/check.json
```

Each invocation makes a fresh GET. To try the failure cases, change the path
in a copy of [examples/check.json](examples/check.json). Stop the demo with
Ctrl+C.

| Path | HTTP status | Outcome | Exit |
| --- | --- | --- | --- |
| `/health` | 200 | `ok` | 0 |
| `/bad` | 200 | `unexpected_body` | 1 |
| `/gateway` | 502 | `unexpected_status` | 1 |
| `/slow` | No response within 1s | `timeout` | 1 |

### Validate a machine declaration

A declaration assigns built-in roles to machines. Validate the example with:

```sh
./khnum validate examples/declaration.json
```

`khnum validate FILE` reads a local file without contacting any machine or
writing any state. It exits 0 for a valid declaration and prints each machine,
resource kind and name, and owning role with its `line:column` in the file. An
invalid declaration exits 2.

The file is a single YAML document. JSON works too, as in
[examples/declaration.json](examples/declaration.json). The same declaration in
YAML follows.

```yaml
version: 1
machines:
  lab-01:
    roles:
      disk_health:
        arrays: [md0]
        drives: [/dev/nvme0n1]
      caddy:
        routes:
          - listen: '127.0.0.1:8080'
            upstream: '127.0.0.1:9000'
```

- `version` must be `1`.
- `listen` and `upstream` take a literal IP address and a port from 1 to 65535.
  Caddy's admin API keeps `127.0.0.1:2019`.
- `caddy` also takes an optional `version`, the exact version of its Debian
  package, such as `version: '2.11.4'`. Khnum then installs that version and
  holds it, so system upgrades leave it alone. Without it any version will do.
- For a single local etcd member, put `etcd: {port: 2379}` under `roles`.
  Supply a decimal client port from 1 to 65535. Port 2380 is reserved for peers.
  [services.yaml](services.yaml) supplies the reviewed package, systemd unit,
  environment file template and JSON health check. Adding another service with
  this lifecycle takes a data entry and a rebuild. Host parameters cannot
  change these definitions.
- Machine IDs start with a lowercase ASCII letter or digit and may also contain
  dots, underscores and hyphens.
- Supply both device lists with at least one device between them. Use array names
  like `md0` and drive paths like `/dev/sda`, `/dev/vda` or `/dev/nvme0n1`.
- Unknown fields, duplicate keys, repeated devices or listeners and YAML aliases
  are rejected.
- Roles are trusted definitions built into Khnum. They claim the packages, files and systemd units
  they own on each machine. A declaration cannot supply commands or override files.
  If roles claim the same file or unit, validation reports both roles and their
  source locations before printing any results.

### Preview local machine changes

On a Debian or Ubuntu system with systemd, run `./khnum plan FILE` with a
trusted declaration. The machine ID must match the local hostname exactly.
The command uses the caller's permissions. It never installs packages, updates
files or tells systemd or Caddy to change state.

Read the JSON `changes` for actual and desired values, source locations,
effects and risk. `evidence` lists observations, including package versions,
systemd state, file owners, modes and SHA-256 digests. File contents and
admin responses stay out of the report. An unreadable file goes into
`missing_checks`. Only a confirmed absence calls for creation.

- Caddy uses an HTTP site per route with an explicit bind and reverse proxy. It
  answers any `Host` that reaches the listener.
  The planner compares `/etc/caddy/Caddyfile` and independently compares
  `caddy adapt` of the declaration with the live JSON at `127.0.0.1:2019/config/`.
  A disabled admin API leaves that check unresolved. The installed Caddy also
  validates the declared configuration. A rejected one blocks the role.
- Disk health expects `smartmontools`, the probe supplied by Khnum at
  `/usr/local/libexec/khnum-disk-health`, a JSON device list and a systemd
  socket on `127.0.0.1:9000` with a per-connection service. The probe needs
  Python 3. A Caddy listener cannot claim this address or a wildcard on that
  port on the same host. The address is valid as an upstream. Since socket
  activation runs the probe as root, the planner expects a regular file owned
  by root:root with mode 0755 in a directory that only root can change. If that
  check fails, it skips the request to the probe and proxied HEAD requests,
  including routes that may still use an older upstream.
- The probe answers `GET /` with `raid` and `smart`. Each is `ok` or names
  every affected device, such as `md0 degraded`. Anything else than `ok`
  appears under `problems` and never under `changes`, because installing the
  probe again cannot repair a drive.
- The plan asks APT to simulate the `smartmontools`, `etcd-server` or `caddy` install. It is
  routine only if APT would install that one package and change no other. The
  package starts its service. Another version of an installed Caddy restarts it
  and is disruptive. A downgrade is refused. If APT cannot resolve a package, run
  `apt-get update` first. Khnum does not add package sources.
- Other HTTP checks send `HEAD /` to loopback listeners only, without redirects
  or proxies. Use endpoints safe to probe. A non-2xx response appears under
  `problems` independently of configuration changes. Other addresses and
  failed requests leave missing checks.

Exit 0 means no changes, missing checks or problems. Exit 1 means at least
one of those lists is nonempty. Exit 2 indicates a usage or input error.

#### Protect local edits with observe

`changes` includes blocked differences. Check `observe` for each target.
Only `create` and `update` pass this check. The exit code describes the
comparison and never grants permission to apply. File contents, owner, group
and mode form one target. The running Caddy configuration is tracked separately
so a successful file write cannot certify a failed reload. If Caddy later loads
the file that Khnum wrote, after a restart or a reload by hand, that is no drift.

Use `./khnum plan --basis STATE.json FILE` to supply a trusted local list of
last verified values. For example, after verifying the installed package:

```json
[{"machine":"lab-01","role":"caddy","target":"package caddy","applied":"installed"}]
```

- `base` is the last verified `applied` value, `live` is the current reading
  and `desired` comes from the new declaration. Any departure from `base`,
  including deletion, blocks writes as `drift` unless `live` already equals
  `desired`. Compare both `live` and `desired` with `base` to distinguish a
  local edit from a requested change.
- Without an entry, only confirmed absence permits `create`. For an existing
  target, review the exact `live` value and explicitly supply it under `adopt`
  instead of `applied` to take ownership. A changed reading invalidates that
  adoption. Never seed `applied` from an unverified snapshot.
- Unknown readings or ownership block that target. Independent targets keep
  their own decisions. Keep the basis writable only by the trusted operator.
  Advance each entry to `desired` only after successful execution and a matching
  readback. Planning never updates the basis or applies changes.

#### Choose what happens to local edits

Khnum observes every resource by default. To choose otherwise, name its
`target` from `observe` in the trusted policy file described below. The
declaration in Git cannot set this.

```json
{
  "machine": "lab-01",
  "drift": {"/etc/khnum/disk-health.json": "reconcile", "/etc/caddy/Caddyfile": "ignore"}
}
```

- `observe` shows the edit as `drift` and blocks the role until somebody decides.
- `reconcile` puts the declared value back, shown as `restore`. The risk decides
  when, as for any other change. Undoing an edit of the Caddyfile waits for a window.
  A process that took up the edit is a separate target, such as `running config`.
- `ignore` stops reading and writing the resource. A change that would affect it
  through another one is blocked as `affects_ignored`. Caddy's or etcd's package,
  file, unit and process count as one service here. A package hold depends only
  on its package, and a systemd unit file only on its unit.
  Installing a package or changing a unit reloads systemd, which loads the
  definitions of all units. If an ignored unit has an edit that systemd has not
  loaded yet, such a change of any role is blocked as `loads_ignored`. Run
  `systemctl daemon-reload` yourself to take up the edit, or revert it. This is
  the only thing Khnum asks about an ignored unit. After `systemctl enable` or
  `disable` with `--no-reload`, systemd reports every unit as waiting.

To settle a `drift`, pick one of these.

- To keep the edit, commit the same value to the declaration. Once `live`
  equals `desired`, `khnum follow` builds on it. `khnum apply` records this only
  for the role whose change you accept, and a refused one records nothing.
- To undo it, replace the target's entry in `/var/lib/khnum/basis.yaml` with one
  that has the reported `live` value under `adopt` instead of `applied`. The next
  run replaces exactly that value.
- To restore something that was removed, where `live` is `absent`, delete only
  that target's entry from `basis.yaml`. The next run confirms that it is still
  missing and creates it.

Switching to `reconcile` never undoes an edit that is already there, nor one
made while the resource was ignored. Khnum starts to undo edits once `follow` has
seen the resource without one, or `apply` has for the accepted role, and marks it
with `reconcile` in `basis.yaml`. Run `follow` right after changing the policy, and
pass the same `--policy` to every command, because a run without it ends `reconcile`.

The plan's `policy` array summarizes each changed role on this machine.
Steps in a role share activation, so drift in the Caddyfile blocks a reload
even when the running configuration has its own valid basis. Check `blocked_by`
first. Unknown effects require investigation and cannot be approved away.
Other roles retain their own decisions.

Routine actions need neither approval nor a window by default. Disruption
requires a maintenance window. Destruction, new costs and possible loss of
access require explicit approval. A mixed role keeps the highest risk and
both requirements when applicable. To add restrictions, use
`./khnum plan --policy POLICY.json FILE` with a trusted local file such as

```json
{"machine":"lab-01","require_approval":false,"require_window":true}
```

Both switches default to false. Keep this file separate from proposed changes.
Add `--proposed-policy NEW.json` to compare a candidate for the same machine.
Removing either restriction or changing `drift` requires explicit approval
under the active rules.
The candidate never governs the plan that introduces it.

The planner only reports requirements. The internal approval check binds one
attempt to the installation, machine identity, actor, current permissions,
conditions, active policy, observed targets and ordered actions with their
effects. Recompute these after merging. Source locations and revision IDs
may change without changing the outcome. An explicit apply-now approval
can waive the window for that attempt during its validity interval. Use the local schedule below to give that approval to `khnum follow`. `khnum apply --now` only waives the
window.

#### Apply one accepted change

`khnum apply` runs as root on the machine it changes. It accepts a role whose
changes need no approval. Add `--now` to apply a disruptive change outside a
maintenance window. It covers that attempt only and never replaces a required
approval. `disk_health` needs no window unless the definition of its existing
socket changes, which apply does not support yet. `test_file` owns `/var/lib/khnum/test-file` and
affects no service, so you can try the whole path with a declaration such as

```yaml
version: 1
machines:
  lab-01:
    roles:
      test_file:
        content: first
```

Plan first and copy `scope` from the role's entry in `policy`. Then choose a
new attempt ID and keep it, because it is the way back to the result.

```sh
sudo ./khnum plan FILE
sudo ./khnum apply --id change-1 --role test_file --accept sha256:... FILE
sudo ./khnum attempt change-1
```

After the first successful change, plan with
`--basis /var/lib/khnum/basis.yaml`. Apply always reads this file and updates it
only after reading the written file back. To adopt an existing file, add its
`adopt` entry there. Pass the same `--policy` to both commands.

The usual order for a role with several resources is package, its hold, files with
their missing directories, systemd units, then the running Caddy configuration. Each step is read back and recorded
before the next one begins. Repairing permissions replaces only that file and
reloads systemd if it is a unit file. It does not restart the socket. Changed
permissions count as `drift`, so put the reported `live` value under `adopt`
first. After `disk_health` is in place, apply asks the probe and reports the
answer in `checks` and `problems`. A failing drive or a missing answer there
does not change `effect` or the exit code.

For `etcd`, Khnum writes `/etc/default/etcd` before installing Ubuntu's
`etcd-server`. Both client URLs use `127.0.0.1`. The package supplies the
peer defaults, member name and data directory. Use this role only with the
stock single-member unit and data layout. For an existing installation, review
the package, file, unit and listener and adopt their exact live values.
Khnum accepts the commented defaults or its own two-line template. It refuses
to replace a file with additional settings.

A client port change is disruptive and restarts `etcd.service`. Plan as root
so `ss` can match the listening socket to systemd's main PID. A busy port
blocks the change. Plan checks the current listener. After apply, look for
`health=true` from `GET /health` on the new port and a refused connection
on the old one. As with the disk probe, check `problems` separately from
the write result.

For `caddy`, a changed route replaces the Caddyfile and reloads the running
process, which keeps its PID.

- The installed Caddy validates the file before it is replaced. A rejected file
  never reaches the disk. On a clean machine there is no Caddy to ask yet, so
  the file goes first and the package starts with it instead of its default site.
- A reload can fail after the file was written, for example when another program
  holds the new port. Caddy then keeps serving the old routes, and the attempt
  ends as `partial` with `running config` in `left`. Fix the cause, plan again
  and apply. It reads the running configuration first and reloads only if it
  still differs. If the file was edited in the meantime, it refuses to load it.
- After success `checks` shows a request to every loopback listener, with the
  `via` header of a proxied answer, and that each removed listener refuses connections.
  `problems` names a listener that still answers or an upstream that fails.

- The digest covers the installation from `/etc/machine-id`, the policy, the
  planned actions and the observed state. A local edit after the review, or
  another installation under the same hostname, changes it and apply refuses.
  Cloned machines need their own machine ID.
- A kernel lock on the target covers the check, the write and the readback.
  Local shells and callers connecting over SSH share it. It cannot stop an
  administrator or tool that bypasses Khnum. Apply compares the file again
  immediately before replacing it, which leaves only a very short gap.
- Losing the SSH session does not stop a running attempt. Never send the change
  again to find out what happened. Ask with `khnum attempt ID`.

| `state` | `effect` | Meaning |
| --- | --- | --- |
| `running` | | The process is still working |
| `finished` | `written` | Every step is in place and was read back. A file is the one Khnum prepared |
| `finished` | `not_written` | Nothing was changed, or the target still has its earlier value |
| `finished` | `partial` | The steps in `done` are in place, those in `left` are not. Plan again to continue |
| `finished` | `unknown` | `target` has another value, or somebody else may have put the same content there. Inspect it before planning again |
| `not_found` | | No write began under this ID. A delayed request may still arrive |

`reason` explains a failed step. Output of APT and systemd is kept in
`/var/lib/khnum/attempts/ID.log`. A package install that outlives a killed
apply keeps the lock until it ends.

If the process is gone, `khnum attempt` reads the target and records the effect.
It never repeats the change. Until that is done, apply refuses every new
attempt on the machine. An ID works once. `attempt` and a completed `apply`
exit 0 only for `written`. A refused apply exits 1 and explains why on stderr.

[examples/apply-vm.sh](examples/apply-vm.sh) cuts SSH and kills the process
before and after the write in a disposable guest.
[examples/disk-health-vm.sh](examples/disk-health-vm.sh) installs `disk_health`
on a clean guest, repairs permissions, degrades an array and kills apply during
the package install. [examples/caddy-vm.sh](examples/caddy-vm.sh) puts Caddy in
front of the probe on one guest, moves its port, rejects a configuration, fails
a reload and replaces the package. [examples/etcd-vm.sh](examples/etcd-vm.sh)
installs etcd, repeats the operation, adopts the stock configuration and
checks that a stored key survives a port change. Use the same tools and image
as the planner check below and Ubuntu 24.04 packages for smartmontools and etcd:

```sh
bash examples/etcd-vm.sh noble-server-cloudimg-amd64.img etcd-server.deb
bash examples/disk-health-vm.sh noble-server-cloudimg-amd64.img smartmontools.deb
bash examples/caddy-vm.sh noble-server-cloudimg-amd64.img smartmontools.deb caddy.deb
```

[examples/follow-vm.sh](examples/follow-vm.sh) takes the files of
`caddy-vm.sh` followed by `etcd-server.deb` and checks the next section with real pushes and the panel.

To reproduce the integration check on Linux with KVM, QEMU, `genisoimage`
and Go, supply a clean Ubuntu 24.04 amd64 cloud image (qcow2) and the official
Caddy 2.11.4 amd64 package. From the source tree run

```sh
bash examples/plan-vm.sh noble-server-cloudimg-amd64.img caddy.deb
```

QEMU uses a disposable overlay and restricted networking. Inside the guest
`nobody` runs the planner. The test compares package, file, process and
live configuration snapshots across reads, including a stale upstream that
still answers HTTP 200.

#### Apply changes from the accepted branch

`khnum follow` reads the declaration from a branch of a bare Git repository on
the same machine, plans it and applies routine changes by default. It
does not matter who moved the branch, an editor with `git push` or the panel.

```sh
sudo khnum follow --repository /srv/git/machines.git --path machines.yaml
```

To run it by itself, put `khnum` in `/usr/local/bin`, set the repository, branch
and file in the units from `examples` and install them:

```sh
sudo cp examples/khnum-follow.* /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now khnum-follow.path khnum-follow.timer
```

The path unit starts it after a push and the timer makes up for missed events
every five minutes. Any other trigger can start the same service. An event
carries no change: each run reads the newest commit, so late and repeated
events do nothing. If the branch moves while a change is planned, the run
starts over with the new commit.

Whoever can move this branch changes the machine within the built-in roles,
so protect it in the receive hooks. Root reads the repository with the rights of its
owner. Add `--policy POLICY.json` to the service to restrict the machine further.

To schedule disruptive work, add `--schedule /etc/khnum/schedule.json` to
the service. Keep the file and its parent writable only by trusted administrators,
outside the repository. Use the same options on every invocation. Replace the
file atomically. A missing or invalid configured file stops the run.

```json
{
  "machine": "lab-01",
  "windows": [{"from": "2027-05-01T02:00:00+02:00", "until": "2027-05-01T03:00:00+02:00"}]
}
```

A window allows starts on this host from the first instant up to but excluding
the last. Use RFC 3339 with an explicit offset or Z. The timer must run during
the window. Start `khnum-follow.service` yourself for an immediate check.
A closing window never interrupts an installation. A window alone cannot
satisfy a separate approval requirement.

To approve one attempt, review the plan and use its full role `scope` as
the key in `decisions`. Copy the reviewed commit into `revision`. For example,
replace the sample digest, revision and dates below with the actual values.

```json
{
  "machine": "lab-01",
  "approvers": {"ann": "grant-1"},
  "decisions": {
    "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": {
      "action": "apply_now", "id": "move-proxy-1",
      "actor": "ann", "grant": "grant-1",
      "revision": "0123456789abcdef0123456789abcdef01234567",
      "from": "2027-04-30T14:00:00Z", "until": "2027-04-30T14:15:00Z"
    }
  }
}
```

- `apply_now` also waives the window. Use `approve` to keep the window
  requirement and include `windows` in the same file. Give each approval a
  fresh attempt ID. The journal consumes it before the first step, even if
  the attempt fails or the machine restarts.
- The administrator maintains the current grants in `approvers`. Remove an
  actor to revoke access. Give a new grant ID when permissions change. The
  runner checks the plan, policy, decision, grant and time again before starting.
- To pause, reject or cancel a pending start, replace its decision with
  `{"action":"hold"}`, `{"action":"reject"}` or `{"action":"cancel"}`.
  Each stops that exact scope even inside a window. A used, revoked or
  expired approval also holds that scope. Remove the entry to return to
  the normal rules. A different plan gets its own evaluation.

The result is printed and kept in `/var/lib/khnum/follow.json`. **Machines →
Configuration** and `followed` in `GET /api/declaration` show it on the panel of
the same machine, as three separate facts. `revision` is the newest commit that
was read, `state` is what happened to the change of a role and `health` is what
its service answers now (`ok`, `failing` or `unknown`).

| `state` | Meaning |
| --- | --- |
| `in_place` | The machine matches the branch |
| `pending` | The change is being applied |
| `waiting` | Check `reasons` for the missing window or approval, a hold, rejection or cancellation |
| `blocked` | A local edit, a resource set to `ignore` that the change would affect or load, an existing resource without an owner, an unreadable value or an unknown effect stops it. `reasons` names it as in `blocked_by` |
| `failed` | The attempt changed nothing or only a part. One commit gets three attempts at the same change, one in each run. After that fix the cause and push a commit or apply by hand |
| `unknown` | The effect of the last attempt is not established. Nothing is tried again until you look at the machine and apply the role by hand |

- Roles are independent. One that waits or is blocked does not hold up others.
- `ignored` lists the resources of a role that the policy leaves alone. They
  do not count for `in_place`.
- `since` and `scope` of a waiting change stay the same when a new commit does
  not change its effect, so nobody has to decide about it twice.
- The branch has to continue from the last commit that was read. A rewritten or restored
  older branch stops everything with a `problem` and never takes the machine
  back. To revert, push a new commit. To accept a rewritten branch, remove
  `/var/lib/khnum/follow.json`.
- Removing a role from the declaration leaves its files and services in place.
- It exits 0 when every role is in place, 1 when one is not and 2 when it could
  not finish.

### Edit a machine declaration in the panel

Keep the declaration in a bare Git repository on the machine that runs the
panel, and name it in the panel configuration:

```json
"declaration": {"repository": "/srv/git/machines.git", "branch": "main", "path": "machines.yaml"}
```

Khnum needs `git` and write access to the repository. People push to the same
branch as usual. **Machines → Configuration** shows the file and a form for the
addresses of Caddy routes and the lists of arrays and drives.

- **Show changes** displays the difference in the file and what it means for
  the machine. For the machine Khnum runs on it also compares the edited
  declaration with the present state, like `khnum plan`, but sends no requests
  to the declared listeners. Set `basis` and `policy` to the absolute paths of
  the `--basis` and `--policy` files to use the last verified values and the
  choices for local edits.
- **Send for review** publishes a Git pull request. **Save to main** commits
  directly to the configured branch. Both go through receive hooks, record
  the caller as author and the preview revision as parent. Neither changes a
  machine, unless it [follows the branch](#apply-routine-changes-from-the-accepted-branch).
- Only the edited values change in the file. Comments, formatting and entries
  this version does not know keep their bytes. If a value is written in a way
  that rules this out, such as with an anchor, Khnum asks you to edit it in Git.
- Changes pushed to Git since the form was opened stay. Different fields are
  combined. The listener and the upstream of a route are separate fields, and
  each device list is one field. The same field changed on both sides stops
  the save and shows both values. If the branch moves after the preview,
  nothing is saved until you have seen the new difference.
- An edit cannot add a machine or a role, or change a policy, a role definition
  or any other entry. `khnum validate` and `khnum plan` still reject
  files with unknown entries.

The local session token is an owner credential. Keep it out of automation and
[give an agent its own access](#give-an-agent-its-own-access).
Remote editors need `edit` to preview and propose changes, plus `commit`
to save directly. Give a reviewer or agent no `commit` grant. Everyone who
can sign in can read the declaration, so keep secrets out of it. In
`POST /api/declaration`, omit `save_on` for a preview. Set it to the preview
revision and include `"review": true` for a pull request. Omitting `review`
on a save requests a direct commit and requires the corresponding permission.

#### Review in a bare Git repository

The repository itself is the inbox. Each proposal is a fetchable ref under
`refs/khnum/pulls/<target branch>/<path digest>/`. Keep these refs immutable,
including after review. Repeating the same edit by the same caller on the same
base returns the existing commit. A different edit gets its own request.

An external workflow can watch new refs in `hooks/post-receive`. For example,
this prints a standard Git pull request for each new proposal. Replace the
output destination with the review queue used by your installation.

```sh
#!/bin/sh
while read -r old new ref; do
  case "$ref" in
    refs/khnum/pulls/*) git request-pull "$new^" "$PWD" "$ref" ;;
  esac
done
```

To catch up after downtime, list `git for-each-ref refs/khnum/pulls/` and
deduplicate by commit ID. Fetch the full ref and review the diff against its
parent. The trusted workflow writes a note in the bare repository, for example
`git notes --ref=khnum-review add -f -m approved <commit>`. The panel and
`GET /api/declaration` show the latest 20 requests and their external status:
`pending` (no note), `approved`, `rejected`, `merged` or `unknown`. A note
never moves the branch or authorizes execution. Merging and reporting the
merge remain separate actions of the external workflow.

### Give an agent its own access

An agent, or any other program, gets a token of its own instead of the session
of a person. Khnum works the same without any agent. Name each one in the panel
configuration:

```json
"agents": [
  {"id": "watcher", "token_file": "/etc/khnum/agents/watcher"},
  {"id": "keeper", "token_file": "/etc/khnum/agents/keeper", "recheck": true, "propose": ["lab-01"]}
]
```

```sh
(umask 077 && openssl rand -hex 32 > /etc/khnum/agents/keeper)
```

- Every agent can read what a signed-in person can. `recheck` lets it start
  declared checks and `propose` lets it send changes of the listed machines for
  review.
- No agent can save to the accepted branch, sign in to the panel, approve a
  change, move a maintenance window or change the configuration of Khnum.
  History and proposals name it as `agent:<id>`.
- Khnum reads the token file for every request. Remove the file to revoke the
  access at once, or replace it to rotate the token. A recheck that waits to
  start is checked again. Two agents with the same token are both refused.
- The tokens also work on a [remote panel](#remote-panel-with-zitadel), without
  the sign-in provider. Keep the files readable only by the user that runs Khnum.

The same permissions apply to all three ways in:

| | CLI | API | MCP tool |
| --- | --- | --- | --- |
| Configuration and proposals | `khnum change show` | `GET /api/declaration` | `get_configuration` |
| Plan an edit | `khnum change plan EDIT.json` | `POST /api/declaration` | `plan_change` |
| Send it for review | `khnum change propose -preview REVISION EDIT.json` | the same with `save_on` and `"review": true` | `propose_change` |
| Follow the result | `khnum change result REVISION` | `GET /api/declaration/changes/REVISION` | `get_change` |
| Events | `khnum change events -after POSITION` | `GET /api/events?after=POSITION` | `list_events` |
| Run a check | `khnum recheck CHECK_ID` | `POST /api/rechecks` | `run_check`, `get_check_run` |
| Health | | `GET /api/overview` | `get_overview` |

The CLI takes `-server` and `-token-file` (or `KHNUM_TOKEN`) before other
arguments. MCP clients connect over Streamable HTTP to `/mcp` with the header
`Authorization: Bearer <token>` and see only the tools the agent may use.

An edit is the entry of one machine from `machines` with new values, and the
`revision` it came from as `base`:

```json
{"base": "<revision>", "machine": "lab-01", "disk_health": {"arrays": ["md0"], "drives": ["/dev/nvme0n1"]}}
```

The plan returns the difference, the effects and the `revision` to propose it
on. The result then tells each step apart: `review` is the external verdict,
`in_branch` whether the accepted branch has the change (also squashed or
rebased), `on_machine` whether `khnum follow` has read it, and `followed.roles`
what the machine did and whether its service works.

#### Send events to a webhook

Events report each new state of a proposal (`review`, `in_branch`) and each new
result on the machine that [follows the branch](#apply-routine-changes-from-the-accepted-branch).
Khnum looks every five seconds and reports the newest state, so a proposal
merged at once may have a single event. Agents can read events as above. To
have them delivered, add:

```json
"events": {"url_file": "/etc/khnum/events-url", "secret_file": "/etc/khnum/events-secret"}
```

Khnum sends one JSON object in each `POST`:

```json
{"id": "5b0e…", "type": "proposal", "at": "2027-01-02T10:00:00Z",
 "proposal": {"revision": "…", "base": "…", "actor": "agent:keeper", "subject": "Edit lab-01", "review": "approved", "in_branch": false}}
```

`type` is `proposal` or `machine`. The latter has the same content as
`followed` under `machine`. Without a successful answer the delivery is
repeated in order, at growing intervals up to ten minutes, also after a restart.
A repeated event keeps its `id`, so the receiver can skip one it has handled.
With `secret_file`, `X-Khnum-Signature-256` holds `sha256=` and the
hexadecimal HMAC-SHA256 of the body. The address must use HTTPS or loopback. It
stays in a file because it often contains a secret. Events are kept for 90 days.

### Run the local health panel

Start the loopback panel with periodic checks and SQLite persistence:

```sh
./khnum serve -config examples/panel.json -db /tmp/khnum.db -listen 127.0.0.1:8090
```

Khnum prints the listening address and a random session token to stderr (or
writes the token to a mode-0600 file with `-token-file PATH`, and an optional
read-only token with `-read-only-token-file PATH`). Open
`http://127.0.0.1:8090/` in your browser and sign in with the token, or query
the JSON API directly with a Bearer token:

```sh
curl -H "Authorization: Bearer <token>" "http://127.0.0.1:8090/api/overview?scope=public-services"
```

Use the star in Machines or Services to pin resources to Overview. Overrides stay
in this browser. The Overview chart compares hourly averages for 24 hours,
7 days or 30 days. The numbers above it are the latest readings. Disk usage
shows the fullest measured mount. Open a machine to see individual mounts.
The menu selects a check scope. Other failures are listed separately,
including those on unpinned machines. Use / to search across scopes.

### Trigger a fresh recheck and return to the result

From the panel, open a machine or service and click **Check now** to run a fresh
measurement (distinct from **Refresh**, which only reloads stored results). Repeated
clicks while a recheck is running join the same operation, and the operation
persists in SQLite after closing the tab.

From the CLI or API:

```sh
./khnum recheck -server http://127.0.0.1:8090 -token-file /tmp/khnum.token web-readiness
./khnum recheck -server http://127.0.0.1:8090 -token-file /tmp/khnum.token -list
./khnum recheck -server http://127.0.0.1:8090 -token-file /tmp/khnum.token -id <operation-id>
```

```sh
curl -X POST -H "Authorization: Bearer <token>" -H "Content-Type: application/json" \
  -d '{"check_id":"web-readiness"}' "http://127.0.0.1:8090/api/rechecks"
curl -H "Authorization: Bearer <token>" "http://127.0.0.1:8090/api/rechecks"
```

On-demand rechecks enforce declared targets only (rejecting client-supplied URLs
and unknown fields), no redirects, DNS-resolved target address validation
(blocking unspecified, multicast and link-local addresses, plus optional
`allowed_cidrs`), timeout/body-size/concurrency limits (`recheck` config block),
optional `response_fields` extraction for JSON probes, and read-only token
enforcement (`403 Forbidden`).

The example configuration in [examples/panel.json](examples/panel.json) defines
five scopes:

- `public-services` — 4 checks hitting `/health`, `/gateway`, `/bad` and `/slow`, plus 2 declared unmonitored items
- `core-web` — 1 healthy check (`/health`) plus 1 unmonitored item
- `small-office` — a failing machine with a dependency cycle between its
  services, and a sleeping laptop that needs no attention
- `disk-space` — two mounts that wait for a report from `khnum disk`
- `new-site` — an empty scope (`0` checks), which never reports healthy

## Scope health rules

- **Healthy** requires a non-empty scope, zero open problems, and a fresh `ok`
  observation for every required check in the selected scope.
- **Empty scopes, stale samples, late out-of-order samples and re-fetched
  samples** never produce a healthy verdict. `valid_until` is computed from the
  measurement time (`measured_at + valid_for`), never extended by re-fetching.
- **Restart and source loss**: observations, last confirmed results and open
  problems persist in SQLite. Losing the source (`timeout` / `read_error`) or
  restarting Khnum keeps the last confirmed state, timestamp and any open
  problem until a newer, fresh `ok` observation arrives.
- **Expected outages**: a scope whose only missing or failing results are
  explained by sleep or maintenance reports `expected`. Nothing needs
  attention, but the scope is not `healthy` either.
- **Loopback and browser protection**: `khnum serve` refuses non-loopback
  listen addresses. Local mode requires a valid `HttpOnly; SameSite=Strict` session cookie
  or `Authorization: Bearer` token. It rejects foreign `Host`, `Origin` and
  cross-origin/same-site `Sec-Fetch-Site` requests, never follows redirects and
  never accepts target URLs from the browser or API.

### Remote panel with Zitadel

Keep the listener on loopback behind a trusted HTTPS reverse proxy. Preserve
the original Host, serve the panel at the root of a dedicated origin, and
exclude callback query strings, cookies and authorization headers from logs.
Register a confidential web client with authorization code flow, PKCE (S256),
client secret basic and the exact callback `https://panel.example.org/oidc/callback`.
Use a dedicated project with role keys `read` and `recheck`. To edit a
[machine declaration](#edit-a-machine-declaration-in-the-panel), add `edit` and grant `commit` only for direct saves.
Grant `apply` separately to request changes from an operation catalog.

Set `KHNUM_ISSUER` (e.g. `https://id.example.org`), `KHNUM_CLIENT_ID`,
`KHNUM_CLIENT_SECRET_FILE` (path to a protected file), `KHNUM_SUBJECT`
(the allowed user's immutable subject) and `KHNUM_ORG_ID` (the organization
granting roles). Use HTTPS origins without a trailing slash.

```sh
khnum serve -config examples/panel.json -remote-origin https://panel.example.org
```

Remote mode disables local session tokens and uses a secure, HTTP-only session cookie.
Every API request of a person requires an active token with the `read` grant in Zitadel's
introspection response. Starting a recheck also requires `recheck`, verified
again immediately before the probe. A failed verification blocks access.
Only operators with filesystem access can change sources via the trusted
configuration file and restart. No role grants access to that file. `edit`
covers only the supported fields of the machine declaration.

Tokens stay in memory. History identifies the caller by OIDC subject.
Sessions end at the earlier ID or access token expiry, at panel sign-out
or on restart. Panel sign-out leaves the provider's SSO session intact.
For emergency checks use `khnum -json examples/check.json` with a trusted
check file on the host. This works independently of the server and Zitadel.

## Define a check

Use a trusted local JSON file. All fields are required.

- `host` identifies the machine. Give each new installation its own
  `installation` ID. `service` and `check` identify what you are testing.
- `url` is the HTTP or HTTPS source printed in both formats. Keep secrets
  out of the file. Credentials, query strings and fragments are unsupported.
  Khnum does not follow redirects.
- `expect` is the exact text to match after trimming surrounding whitespace
  from a 200 response. The body limit is 64 KiB before trimming.
- `timeout` covers the entire request including reading the body.
  `valid_for` sets how long the observation stays current after measurement.
  In panel configurations, `interval` sets how often Khnum polls the check.
  All take positive Go durations such as `500ms` or `20s`.

In panel configurations, leave out `service` to check the machine itself.

Exit 1 from the single-check CLI also covers `read_error`, `certificate_error`
and `body_too_large`.
Exit 2 indicates a usage, configuration or output error. Diagnostics go to
stderr.

## Native HTTP and TCP checks

Panel `checks` and standalone runners also accept the following definitions.
Use `statuses` to accept any listed code or inclusive range. With no body
condition, the response headers suffice (including a 204 or an expected 401).
Redirects are evaluated in place. `expect_json` requires every named top-level
scalar to match its trimmed string representation. It defaults to HTTP 200.
Use either `expect_json` or the existing `expect` rule. Only names explicitly
listed in `response_fields` are saved and exposed in the latest attempt,
including on a mismatch. Choose non-sensitive fields. A TCP check connects
and closes without sending application data. HTTP options do not apply to TCP.
HTTPS verifies certificates with the system trust store. Install private CAs
on the machine running the check.

### Standalone runner

Save this trusted local file as `probes.json` on both machines. For local
panel checks alone, copy the entries into `checks` and include their IDs in
a scope instead.

```json
{
  "version": 1, "runner": "west", "revision": "r1",
  "checks": [
    {"id":"web", "host":"edge", "installation":"main", "check":"route",
     "url":"https://www.example.org/", "statuses":["200-399","401"],
     "timeout":"5s", "interval":"1m", "valid_for":"3m"},
    {"id":"api", "host":"app", "installation":"main", "check":"health",
     "url":"https://api.example.org/health",
     "expect_json":{"db":"ok","queue":"ok"}, "response_fields":["db","queue"],
     "timeout":"5s", "interval":"1m", "valid_for":"3m"},
    {"id":"mail", "host":"mail", "installation":"main", "check":"listener",
     "url":"tcp://mail.example.org:25",
     "timeout":"5s", "interval":"1m", "valid_for":"3m"}
  ]
}
```

Provision the same dedicated random bearer token in a private `runner.token`
file on each machine. Use separate databases. Replace the documentation
networks below with the target networks. The panel config may be `{}` if
only the generated `runner/west` scope is needed.

```sh
./khnum serve -config panel.json -db panel.db \
  -probe-list probes.json -probe-token-file runner.token
./khnum runner -list probes.json -db runner.db -token-file runner.token \
  -allow 192.0.2.0/24,2001:db8::/32 -panel https://monitor.example.org
```

Use the HTTPS reverse proxy and remote origin described above for a remote
panel. Plain HTTP is supported only on loopback. Omit `-panel` and `-token-file`
together to run probes and optional local alerts locally without forwarding
results to a panel. `POST /api/probes/v1` accepts
one configured runner with its own token. The panel verifies the list revision
and check definitions, derives targets and lifetimes locally, and never runs
these probes itself. A panel token cannot submit results.

Replace the list atomically with a new revision and restart the panel with
the matching file. When a program generates the list, let the runner send it
instead. Declare the runner in the panel configuration, without
`-probe-list` and `-probe-token-file`:

```json
"runners": [
  {"name": "deployer", "label": "Routes", "token_file": "/run/khnum/deployer-token"}
]
```

Each runner needs its own token. The runner sends its list to
`PUT /api/probes/v1/list` when it loads a new revision and whenever the panel
has another one. The panel checks the list, saves it, and replaces that
runner's checks at once. A bad list leaves the last good one in place.
Trust such a runner to name the targets it reports on. The panel still
never runs its probes. A check with the `host` of a resource's `target`, or
with the `service` and `installation` of its `deployment` (`service/installation`),
belongs to that declared machine or service.

Give each check a unique stable ID. A v1 list holds up to
1024 checks and may be empty. Per-check `allowed_cidrs` can narrow the runner
allowlist. Every resolved address must be allowed. The runner checks the file
every two seconds and saves the accepted list atomically in `<db>.loaded.json`
(mode 0640, readable by the file's group). Compare its `runner` and `revision` with the requested values
to confirm loading. Check process liveness and fresh observations separately.
A missing or invalid update leaves the last good list active across restarts.

During a panel outage the runner keeps measuring. It retries in order from
SQLite, retaining original measurement times and skipping retired definitions.
A result keeps counting until its `valid_for` ends, even when the next attempts
end in `timeout` or `read_error`. With an interval of 1m and `valid_for` of 3m,
one or two lost connections, for example during a proxy reload, are no outage.
Retries cannot renew freshness or duplicate a measurement. Each database
retains the latest 100,000 new observation rows across checks, trimming every
256 inserts. Older undelivered results beyond that window expire. Existing
history from before this upgrade and current check state are preserved.

### Local runner alerts

Add `-alerts alerts.json` to the runner command. This private file stays on
the runner and is read at startup. Restart the runner after changing rules
or incoming tokens. Use one process per database. Probe list reloads must
still provide the checks named here.

```json
{
  "listen": "127.0.0.1:8098",
  "rules": [
    {"id":"site", "check":"web", "failures":3, "successes":2,
     "reminder":"24h", "resolve":true},
    {"id":"import", "signal_token_file":"/run/khnum/import.token",
     "silence":"9h", "failures":1, "successes":1, "resolve":true}
  ]
}
```

With no `email`, the runner logs comparison decisions locally. To deliver,
add a top-level `email` object with the same SMTP fields as the backup
example below. Use separate credentials for each purpose. Comparison and
mail have independent counters and queues. Keep rule IDs stable across
restarts and use new IDs for unrelated replacements.

Give a rule a `description` to say in its messages what the problem means and
what to do. Messages also carry the check's `response_fields`.

A rule opens after `failures` consecutive failures and closes after
`successes` consecutive successes. Set `resolve` to send a recovery and
`reminder` for the minimum time between messages about an open incident.
Both are optional. Set `paused` to true to freeze a rule's counters and
delivery. Incoming signals still advance the last measurement time.
Neither a pause nor a missing reading counts as success.

The runner persists transitions and sends queued mail in order per rule
even when the panel is down. After a failed delivery, all rules sharing the SMTP
account wait one minute before retrying. Each failure doubles the delay up
to 30 minutes. Success or a runner restart resets the delay. Checks and
silence detection continue while mail waits. SMTP acceptance
and the local acknowledgement cannot be atomic. A crash between them can
repeat a message.

**Job reports.** Use a distinct random bearer token file per job. The
listener requires a loopback address. For remote senders put it behind an
HTTPS reverse proxy. POST to `/api/signals/v1/import` with
`Authorization: Bearer <job token>` and just these two JSON fields
(maximum 4096 bytes), using the actual completion time in RFC 3339:

```json
{"measured_at":"2030-01-10T12:00:00Z","success":false}
```

A 204 confirms storage. Unknown sources and wrong tokens return 401,
malformed or future reports 400, and expired, repeated or out-of-order
reports 409. Both modes share the replay check. Silence opens an incident
once the last measurement reaches the configured age, starting at first
monitoring if no report has arrived. Only actual successes can resolve it.

To show a job in the panel, add a check for it to the runner's list. It has no
`timeout` or `interval`:

```json
{"id":"import-job", "host":"app", "installation":"main", "service":"import",
 "check":"import", "url":"signal:import", "valid_for":"9h"}
```

A reported failure is `job_failed`. Without a report the last one expires.

**Dependent probes.** For example, with a `summary` HTTP check accepting
status 200 and a separate `worker` check at the same interval, add these
rules to evaluate a single summary response per cycle:

```json
[
  {"id":"availability","check":"summary","failures":2,"successes":1,
   "require":{"status":["ok","late"],"lists":["pending"]},"resolve":true},
  {"id":"backlog","check":"summary","failures":2,"successes":1,
   "when":{"status":["ok","late"],"lists":["pending"]},
   "require":{"empty":["pending"]},"resolve":true},
  {"id":"worker-health","gate":"summary","check":"worker",
   "when":{"status":["ok","late","paused"]},"failures":2,"successes":1}
]
```

A gate must pass its probe. `when` further restricts the gate or, without
a gate, the check itself. A skipped step keeps its counters and incident
without retries, reminders or recovery until a fresh eligible reading.
`require` adds conditions to the check's success criteria. `status` matches
the JSON status string, `lists` requires arrays and `empty` requires empty
arrays. Only declared scalar response fields are forwarded. A dependent
check can have one direct gate and runs once if any of its rules needs it.
Name the gate as `gate` on the check in the list too, so readers of
`/api/checks` can tell that nobody makes it while the gate is closed.
For authenticated GETs, map exact HTTPS URLs to bearer token file paths in
the top-level `bearer_files` object.


## Poll Gatus status feeds

A panel configuration can declare read-only Gatus `/api/v1/endpoints/statuses`
feeds under `gatus_feeds`. Each binding maps an exact Gatus endpoint `key` to a
check ID, target (`host`, `installation`, `service`, `check`), and `valid_for`
duration, and can be listed in any scope's `checks`:

```json
"gatus_feeds": [
  {
    "url": "https://monitor.example.org/api/v1/endpoints/statuses",
    "timeout": "5s",
    "interval": "1m",
    "bindings": [
      {
        "id": "web-gatus",
        "key": "apps_web",
        "host": "edge-01",
        "installation": "edge-01-a",
        "service": "web",
        "check": "gatus",
        "valid_for": "3m"
      }
    ]
  }
]
```

The newest result by source timestamp determines the sample; re-fetching the
same snapshot never renews `valid_for`. A failed check without details reports
`gatus_failed` without guessing a cause. Missing endpoints, empty histories,
incomplete results, and unreachable feeds produce gaps while keeping the last
confirmed failure visible. Feed-backed checks are read-only and do not support
on-demand rechecks. Run `go test -run Gatus -v .` to exercise the adapter and
feed polling offline.

## Show which data really has a copy

`backups` polls one JSON list of required copies, shows it in the panel and,
with `email`, reports a late copy once:

```json
"backups": {
  "url": "https://backups.example.org/coverage",
  "token_file": "/run/khnum/backup-reader",
  "timeout": "10s",
  "interval": "5m",
  "overdue_after": "26h",
  "names": { "mail": "Mail", "mail/inbox": "Messages", "offsite": "Off-site storage" },
  "email": {
    "host": "smtp.example.org", "port": 587,
    "username": "khnum", "password_file": "/run/khnum/smtp-password",
    "from": "Khnum <khnum@example.org>", "to": "admin@example.org",
    "panel_url": "https://panel.example.org"
  }
}
```

The source lists every copy that must exist, also one that was never made:

```json
{
  "observed_at": "2030-01-10T12:00:00Z",
  "backup_coverage": [
    {
      "target": "app-01", "deployment": "mail", "unit": "main", "backup": "inbox",
      "destination": "offsite",
      "outcome": "succeeded", "completed_at": "2030-01-10T00:12:00Z",
      "last_success_at": "2030-01-10T00:12:00Z",
      "last_verified_at": "2030-01-02T09:00:00Z",
      "last_readback_at": "2030-01-02T09:00:00Z", "last_readback_outcome": "succeeded"
    }
  ]
}
```

- Data of an application has `deployment`, `unit` and `backup`. Data of the
  platform itself has `source` instead. Leave out times that do not exist.
- `outcome` (`succeeded` or `failed`) and `completed_at` describe the latest run, `last_success_at` the
  latest copy that exists. `last_verified_at` is the latest restore test that
  succeeded and `last_readback_at` the latest one that finished.
- A copy is late when its last success, or for a new copy the moment Khnum
  first saw it, is older than `overdue_after`. The default of 26 hours leaves
  daily copies room to start and finish at slightly different times.
- A late copy makes the verdict `degraded`. A failed run beside a copy that is
  still fresh and a restore that was never tested are shown, but need no
  attention by themselves.
- As soon as the list cannot be read, is empty, incomplete or old, Khnum keeps
  the last one and reports the state as unknown. It never calls a copy late
  because the source is gone.
- One message goes out per late copy, also across restarts, and another one
  only after that copy succeeded again and became late once more. Losing the source for longer than
  `overdue_after` is reported once as well. The mail server must offer STARTTLS.
- `names` maps `deployment/unit`, `deployment`, `deployment/backup`, `source`,
  `target` and `destination` values to what people call them.

## Show pending updates on a machine

Set `updates` to a read-only JSON feed and add `"update_host": "edge"` to
the corresponding machine in `resources`. Each feed name maps to one machine.

```json
"updates": {
  "url": "https://scanner.example.org/hosts",
  "token_file": "/run/khnum/scanner-read",
  "timeout": "20s", "interval": "5m"
}
```

The scanner returns a snapshot like this one.

```json
{
  "staleAfterHours": 24, "checksPaused": false,
  "hosts": [{
    "host": "edge",
    "checks": [{"name": "packages", "observedAt": "2030-01-10T12:00:00Z", "gap": null}],
    "updates": [{"component": "example", "installed": "1", "candidate": "2"}],
    "rebootRequired": true
  }]
}
```

Include every required check with its own observation time and `gap`
(`missing`, `failed`, `incomplete`, `stale` or `null`). Use `null` for an
unknown restart requirement. An empty update list is conclusive only with
fresh, complete checks. A failed poll or three missed intervals invalidate
the snapshot. Khnum only reads the report. It never installs updates or
restarts the machine.

## Tell a deployment from a working service

`deployments` polls one JSON list of deployed units and shows it beside the
checks:

```json
"deployments": {
  "url": "https://deployer.example.org/fleet",
  "token_file": "/run/khnum/fleet-reader",
  "timeout": "10s",
  "interval": "1m",
  "names": { "mail": "Mail", "app-01": "Application server" }
}
```

```json
{
  "observed_at": "2030-01-10T12:00:00Z",
  "deployments": [
    {
      "deployment": "mail", "desired_at": "2030-01-10T11:00:00Z",
      "units": [
        {
          "unit": "main", "target": "app-01", "state": "active",
          "desired_sha": "5f0c…", "live_sha": "81ab…", "revision_drift": true, "frozen": false,
          "current_health": { "status": "healthy", "observed_at": "2030-01-10T11:59:40Z" }
        }
      ]
    }
  ],
  "problems": [{ "code": "operation_failed", "deployment": "mail", "resource": "unit/main" }]
}
```

- Add `"deployment": "mail/main"` to a service under `resources` to show the
  unit on its page and the result of its checks with the unit.
- The chosen version, the started version, the state of the containers and
  whether the service can be used stay separate. Only checks answer the last
  one. For a unit without a checked service Khnum says that it does not know.
- `revision_drift` says that the chosen version changes the unit and does not
  run yet. A differing `live_sha` alone does not.
- Containers that are `degraded` make the verdict `degraded`. Any other status
  than `healthy` means nobody knows and makes it `incomplete`. A version that
  waits or failed to start is shown, but is no outage.
- Units with the state `retired` are left out.
- As soon as the list cannot be read, is empty, incomplete or old, Khnum keeps
  the last one and reports the state as unknown.
- `names` maps `deployment/unit`, `deployment` and `target` values to what
  people call them.

## See operations and what they reach

`operations` polls one JSON catalog of administrative operations. **Machines →
Operations** shows what each one reaches, which steps are allowed and the last
recorded run of every step. Khnum starts none of them, unless you let it
[request a check or change](#request-a-check-or-change-from-the-panel).

```json
"operations": {
  "url": "https://runner.example.org/operations",
  "token_file": "/run/khnum/operations-reader",
  "run_url": "https://runner.example.org/run",
  "machines": { "app-01": "h1" },
  "timeout": "10s",
  "interval": "5m"
}
```

```json
{
  "catalog_at": "2030-01-10T12:00:00Z", "revision": "5f0c…",
  "operations": [
    {
      "name": "disk-probe", "summary": "Install the disk probe", "target": "disk_nodes",
      "hosts": ["app-01", "app-02"], "risk": "low", "executor": "ansible", "sources": ["probe.yml"],
      "steps": [
        { "mode": "check", "inputs": [] },
        { "mode": "apply", "blocked": "Uses local credentials", "reason": "local_credentials" },
        { "mode": "verify", "inputs": [] }
      ]
    }
  ],
  "procedures": [],
  "latest_runs": [
    { "name": "disk-probe", "mode": "apply", "status": "succeeded", "hosts": ["app-01"],
      "started": "2030-01-09T11:00:00Z", "finished": "2030-01-09T11:01:00Z" }
  ]
}
```

- `check` looks at a change before it is made, `apply` makes it and `verify`
  reads whether the result works. Each has its own history, so an installed
  probe never counts as a checked one.
- `hosts` names every machine that one run covers. Without it Khnum shows
  `target` as it is. `machines` maps these names to machine IDs, apart from the
  `target` names of other lists, which can mean another machine. A host input with `hosts` takes one of them for each run.
- An allowed step links to `run_url` with the parameters `select` and `mode`.
  A step with `blocked` has no link and shows why. `procedures` are done by
  hand or in a terminal, so each of their steps must be blocked.
- `latest_runs` holds the newest run per operation and mode. A run that names
  only a `playbook` belongs to the operations with it in `sources`. Khnum says
  so when there are several. Without a run Khnum says that none was recorded.
- As soon as the catalog cannot be read, is invalid or is older than three
  intervals, Khnum keeps the last one and removes every link. `valid_until` in
  the view says when that happens, so an open page does it without contact too.
- `GET /api/operations` returns the same view to a signed-in reader.

### Request a check or change from the panel

`requests.checks` adds **Check now** to listed `check` and `verify` steps.
The system behind the catalog runs them with its own permissions.

```json
"requests": {
  "url": "https://runner.example.org/checks",
  "token_file": "/run/khnum/operations-requester",
  "history_url": "https://runner.example.org/history",
  "checks": [
    { "operation": "disk-probe", "mode": "verify", "state": ["app-01-raid", "app-02-raid"] }
  ]
}
```

To allow a change, add `changes` inside `requests`. Each operation may name
one machine and one exact catalog revision. Its `apply` step must take just
one host input with that machine among the choices. For example:

```json
"changes": [
  { "operation": "set-marker", "machine": "app-01", "revision": "0123456789abcdef0123456789abcdef01234567", "state": ["app-01-marker"] }
]
```

Only configure this with an executor that enforces a separate grant for that
operation, revision and host, serializes execution with other writers, checks
expiry and permissions before starting, and durably deduplicates by UUID.
Khnum never writes to the machine itself. The remote panel requires `apply`
in addition to `read`. Locally use the full token. Agents cannot request changes.

Khnum saves a UUID and sends the operation to `url/<UUID>` with `PUT`.
It reads the result there with `GET`, with the `timeout` and `allowed_cidrs` of
the catalog. Both answer with the same document:

```json
{
  "id": "3f0c1f2e-7c55-4f0e-9a51-0f1f6f3c2b11",
  "name": "disk-probe", "mode": "verify", "revision": "5f0c…", "parameters": {},
  "status": "rejected", "reason": "revision_changed", "finished_at": "2030-01-10T12:00:09Z"
}
```

The request holds `revision`, `name`, `mode`, `parameters` and `expires`, up to five
minutes ahead. A step can take at most one input, the machine, and the catalog
must give that input a `name`. Repeating a request must never start a second run.

- Only `status` tells how the operation went: `queued`, `running`, `succeeded`,
  `failed` or `rejected`. HTTP 200 alone means nothing. An answer about another
  run or with another status counts as no answer.
- A run goes on without the page, and Khnum returns to it after a restart. While
  nothing answers, the panel shows the last known state and says so. After 24
  hours the result stays `unknown`.
- A lost answer never leads to a second run. For checks Khnum sends the same UUID again
  while the person who asked is still signed in and allowed to. Otherwise it
  only reads, also when the permission to start the check was withdrawn. A
  request that did not arrive before it expired is `refused`.
- `state` lists checks of Khnum that measure the same thing. Their newest result
  stands beside the run, with a note when it is older than the run.
- `history_url` links a run to `history_url?name=<operation>#run-<UUID>`.
- Starting a check needs the same permission as **Check now** elsewhere. Agents can
  only read the runs.

`GET /api/operations/runs` lists the last 50, `GET /api/operations/runs/<UUID>`
returns one and `POST /api/operations/runs` with the shown
`revision`, `operation`, `mode` and `machine` starts one. For `apply` include
`id` (a new lowercase UUIDv4 per action) and `expires` (RFC 3339, whole seconds,
at most five minutes ahead). Redelivering an identical body
returns the recorded run even after expiry or a catalog change. A different
request with the same ID conflicts. For a new ID, an expired request returns
410 and a stale or changed catalog returns 409.

The panel saves the ID and deadline in browser storage before sending. If it
cannot save them, it sends nothing. After a lost response **Retry** reuses them
for the same person, operation, machine and revision, even across sign-in.
Once the result appears, **Apply** starts a new request. Between Khnum and
the executor, an uncertain write leads only to reads. Khnum can send again
after an explicit busy response that guarantees nothing was queued. Khnum
never reads or keeps the output of commands.

## Measure disk space

`khnum disk` measures the mounts named in a file on Linux or macOS. It needs
no server and no root:

```sh
./khnum disk examples/disk.json
./khnum disk -json examples/disk.json
```

On Linux compare with `df -B1 --output=target,avail,size,iavail,itotal`.
On macOS use `df -k / /System/Volumes/Data` and multiply blocks by 1024.
Replace `/dev/shm` in the example with `/System/Volumes/Data` on macOS.
`free_bytes` also counts the space reserved for root. Every mount has one of
these outcomes:

| Outcome | Meaning | Exit |
| --- | --- | --- |
| `ok` | The filesystem mounted at exactly this path was measured | 0 |
| `not_mounted` | Nothing is mounted there. An empty mount point would show the space of another disk, so there are no numbers | 1 |
| `unmeasured` | The mount did not answer within 5 seconds, or gave no usable numbers | 1 |

Exit 2 means that the file is wrong or that the report could not be sent.

### Send it to the panel

The panel declares what each machine must report:

```json
"filesystems": [
  {
    "host": "demo-01",
    "installation": "demo-01-main",
    "token_file": "/run/khnum/demo-01-report",
    "valid_for": "5m",
    "mounts": ["/", "/srv"]
  }
]
```

Every mount becomes a check of its machine with the ID
`host/installation:mount`, here `demo-01/demo-01-main:/srv`. List it in the
`checks` of a scope. On the machine, name the panel and the token in the file:

```json
{
  "host": "demo-01",
  "installation": "demo-01-main",
  "mounts": ["/", "/srv"],
  "server": "https://panel.example.org",
  "token_file": "/etc/khnum/report-token"
}
```

`khnum disk -send FILE` measures once and sends the result. Run it from a timer
a few times within `valid_for`. To try it on one machine, use the scope "Disk
space" of the example panel:

```sh
(umask 077 && openssl rand -hex 32 > /tmp/khnum-report.token)
./khnum serve -config examples/panel.json -db /tmp/khnum.db
./khnum disk -send examples/disk.json   # in another terminal
```

- Give every machine its own random token. It only lets that machine report
  about its own installation, and opens nothing else. A token used for two
  machines is refused. Khnum reads the token file for every report, so
  replacing or removing the file revokes access at once.
- The machine connects to the panel. The panel never connects to the machine
  and sends it no commands.
- A mount that is gone is a problem. A mount that was not measured, that the
  report leaves out or whose last reading is older than `valid_for` is a gap.
  None of them shows free space as current.
- A report with a duplicate or undeclared mount or with impossible numbers is
  refused as a whole. A late or repeated one never replaces or prolongs a newer
  reading. Keep the clocks in sync: more than 30 seconds ahead counts as wrong.
- Give a reinstalled machine a new `installation`, so it starts without the
  history of the old one.
- Khnum shows how much is free and does not yet warn when it is little. A
  sleeping machine shows up as a gap once its last reading expires.

### Resource history

Add `-resources` to each scheduled report to see load and trends on the
machine page. Upgrade the panel first. Older panels accept the disk readings
and ignore the additional fields. Disk-only reports also contribute to
free-space history and establish contact after sleep.

```sh
./khnum disk -resources -json examples/disk.json
./khnum disk -resources -send examples/disk.json
```

- CPU is the busy percentage across all cores over at least half a second,
  longer when the system has not updated its counters yet. RAM used
  is total minus available (on macOS, free and inactive pages). Uptime is
  in seconds since boot. Missing readings are omitted.
- Network rates use the change in received and sent bytes on non-loopback
  interfaces divided by elapsed seconds. This includes virtual interfaces,
  so traffic crossing a bridge or tunnel can appear on multiple interfaces.
  A first reading, a reboot, a decreasing counter or a gap of `valid_for`
  or more leaves the affected rate blank.
- Disk trends show bytes available at each mount. APFS volumes on the same
  container and Linux ZFS datasets in the same pool share space. Khnum
  labels them by container device or pool name and never adds their free
  space. Dataset quotas and reservations affect `statfs`. It cannot tell
  you pool health, physical allocation or redundancy. Check `zpool status`
  and `zpool list` on the host for those.

The authenticated `GET /api/resources?host=demo-01` returns the last reading
and hourly arithmetic means for the configured installation, or `{}` before
its first report. Each metric has its own sample count. Missing hours stay
empty. The panel retains the latest counters and up to 30 days of UTC hours.
New disk observations expire after 24 hours or earlier at the shared
observation limit. Pre-upgrade history and the latest check state are preserved. Cleanup runs at startup and hourly. Repeated and out-of-order
reports cannot change a mean.

To let another program, such as a dashboard, read these numbers, name a token
file in the panel configuration as `"metrics_token_file": "/run/khnum/metrics-token"`.
The token opens `GET /api/machines` and `GET /api/resources` and nothing else,
also when people sign in through OIDC. Khnum reads the file for every request.
Name a token file as `checks_token_file` to let a program read `GET /api/checks`
and nothing else. It may be the same file. The answer lists every check except
mounts with its URL, resource, declared response fields, last outcome and
`state`. `ok` and `failing` rest on a current result, `unknown` means there is
none and `expected` that sleep or maintenance explains it. Without any answer a
check is `failing` after three attempts in a row. Treat a result as old once
`valid_until` has passed.

`GET /api/machines` lists every machine under `filesystems` with its last
report: `state`, `measured_at`, `valid_until`, CPU, memory, uptime and the
space on each mount. Numbers stay after they expire, so compare `valid_until`
with `now` before showing them as current. A machine without `measured_at`
has not reported.

Silence alone never proves a shutdown. Set `sleeps` on a machine that
regularly sleeps. A sleep or shutdown hook can explicitly report the
transition with `khnum disk -state sleeping -send FILE` or
`khnum disk -state stopped -send FILE`. The panel shows when the machine
reported it. Resume `-resources` reports on wake. These events break the
network baseline and add no values to the trends.

## Describe dependencies and planned outages

A panel configuration can add `resources` and `maintenance`. Machines and
services named by checks or `unmonitored` items exist already. Declare one
under `resources` only to add something to it:

```json
"resources": [
  {
    "host": "app-01",
    "installation": "app-01-main",
    "service": "api",
    "name": "Customer API",
    "depends_on": ["db-01/db-01-main/db"],
    "diagnostics": [{ "label": "Logs", "url": "https://logs.example.com/api" }]
  },
  { "host": "app-01", "parent": "hypervisor-01", "pinned": true },
  { "host": "hypervisor-01" },
  { "host": "laptop-01", "sleeps": "The laptop sleeps when its lid is closed" }
],
"maintenance": [
  {
    "reason": "Replace the disk",
    "starts": "2035-01-14T22:00:00+01:00",
    "ends": "2035-01-15T01:00:00+01:00",
    "resources": ["db-01"]
  }
]
```

- A machine's ID is its `host`. A service's ID is `host/installation/service`,
  or `host/service` when no installation is known.
- `name` is what the panel shows for a machine or service, so the IDs can stay
  stable and technical. Without it the panel shows `service` or `host`.
  `description` adds one sentence, for example what a check does not prove.
- `depends_on` lists IDs. Every service also depends on its machine. Cycles
  are allowed.
- `parent` on a virtual machine is the ID of the machine that hosts it. It
  must be known, and parents cannot form a loop. It only describes placement.
  To group problems as well, add the host to `depends_on`.
- `pinned` marks a machine or service as pinned by default.
- `target` on a machine is its name in the `backups` and `deployments` lists,
  such as `"target": "app-01"`. One name belongs to one machine.
- `GET /api/overview` returns `parent` and `pinned` with each resource in every
  scope. Deployed units and services with backups carry the ID of their service
  as `resource`, known from its `deployment`, and of their machine as `host`,
  known from that service or from `target`. Application backups also include
  the `deployment/unit` key in `unit`. Unknown links are omitted.
- The panel groups problems and gaps under the resource they depend on and
  lists everything else that may be affected. The group is not a diagnosis,
  because Khnum does not know the cause.
- `sleeps` belongs to a machine. It explains a check without an answer while
  no other check gets an answer from that machine. A wrong answer is still a
  problem. When a machine with several checks falls asleep, a gap can show
  until each of them has run again.
- A maintenance window covers the listed resources and every service on a
  listed machine. It explains gaps and problems that opened during the window.
  When it ends, whatever is still missing or failing needs attention. To
  prolong it, change `ends`. Services that only depend on a covered resource
  are shown as possibly affected and still need attention when they fail.
- `diagnostics` takes a `label` with an optional `url`. The panel shows it
  where Khnum has no details of its own. A service without any uses those of
  its machine.

Set `"language": "pl"` at the top level to show the panel in Polish. The default
is English.

Khnum reads the configuration at startup, so restart it after a change.
