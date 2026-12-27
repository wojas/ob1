# Running the API as a service

`ob1 api` is meant to run all the time. It starts without a network connection,
reconnects by itself, and stops in order on `SIGTERM`: it takes no new requests,
gives those in progress 10 seconds, and then closes the mirror. That can take up to
25 seconds in all, or 37 with a git journal; the examples allow 40.

## Before the first start

```sh
ob1 login                      # writes ~/.ob1/user.json
mkdir ~/vault && cd ~/vault    # the working directory of the service
ob1 vault list
ob1 vault setup <vault-id>     # writes .ob1/vault.json
```

Search needs [ripgrep](https://github.com/BurntSushi/ripgrep) (`rg`) in the `PATH`
of the service.

`--mirror` is optional. The folder must be empty or not exist yet, and its parent
folder must exist. It has to be outside of the working directory. See "The mirror
folder" below.

## What agents may change

Start with `--read-only`: add it to the command line in the service file. The API then
refuses every change. To allow changes in some folders of the vault only, replace it with one
`--write-path FOLDER` per folder, such as `--write-path inbox --write-path projects/agent`,
and restart. Both flags together are refused. Without either of them, agents can change
everything. `writes` in `GET /api/status` shows the limit, and `GET /api` tells it to agents.

An allowed folder itself cannot be deleted, only what is inside it.

These flags only limit the API. Whoever can run `ob1` in that directory while the API is
stopped, or read `.ob1/`, can still change everything. A user of its own for the service
prevents that, see "A system service with its own user".

## macOS: launchd

Copy [`com.github.wojas.ob1-api.plist`](service/com.github.wojas.ob1-api.plist) to
`~/Library/LaunchAgents/` and replace the paths in it. Then:

```sh
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.github.wojas.ob1-api.plist
launchctl kickstart -k gui/$(id -u)/com.github.wojas.ob1-api   # restart
launchctl bootout gui/$(id -u)/com.github.wojas.ob1-api        # stop
tail -f ~/Library/Logs/ob1-api.log
```

It runs while you are logged in. Nothing rotates `ob1-api.log`, which gets at
least a line per request; empty it now and then, or give it a line in
`/etc/newsyslog.d/`.

## Linux: systemd

There are two examples. The user service below is quicker to set up. The system service
after it is safer, see there.

### A user service

Copy [`ob1-api.service`](service/ob1-api.service) to `~/.config/systemd/user/` and
adjust the paths. Then:

```sh
systemctl --user daemon-reload
systemctl --user enable --now ob1-api
loginctl enable-linger          # also run while you are not logged in
journalctl --user -u ob1-api -f
```

ob1 exits with status 0 after `SIGTERM`, whoever sent it. So the examples have
`Restart=always`: with `Restart=on-failure`, the API stays down after an out-of-memory
helper such as earlyoom has terminated it. `systemctl stop` and `launchctl bootout` stop
it all the same, and nothing starts it again after them.

### A system service with its own user

An agent that runs as the same user as the API can open `.ob1/`, whatever its
instructions say: the account login, the key of the vault, and the token. It can also
change the mirror. If the API has a Unix user of its own, an agent can do neither. It can
read the mirror, and everything else goes through the API with its checks. This holds as
long as the agent cannot become `root` or `ob1`, for example with `sudo` or as a member of
the group `docker`.

As root, with `agent` for the user that the agents run as:

```sh
useradd --system --user-group --home-dir /var/lib/ob1 --shell /usr/sbin/nologin ob1
groupadd --system notes-readers
usermod -aG notes-readers agent          # counts from the next login of agent
install -d -o ob1 -g ob1 -m 0700 /var/lib/ob1 /var/lib/ob1/vault
install -d -o ob1 -g notes-readers -m 0750 /srv/notes-mirror
install -o root -g root -m 0755 ob1 /usr/local/bin/ob1

cd /var/lib/ob1/vault
sudo -u ob1 -H ob1 login                 # writes /var/lib/ob1/.ob1/user.json
sudo -u ob1 -H ob1 vault list
sudo -u ob1 -H ob1 vault setup <vault-id>
```

| Path | Owner | Mode | Who gets in |
|---|---|---|---|
| `/var/lib/ob1` | `ob1:ob1` | `0700` | Only the API. It has the login, and in `vault/.ob1/` the key, the token and the logs. |
| `/srv/notes-mirror` | `ob1:notes-readers` | `0750`, then `0550` | The API, and members of `notes-readers`, who can only read. ob1 takes the write permission away. |
| in `/srv/notes-mirror` | `ob1:ob1` | `0555`, files `0444` | Set by ob1. The mode of the folder itself keeps others out. |
| `/usr/local/bin/ob1` | `root:root` | `0755` | Nobody but root can replace the program. |

Then copy [`ob1-api-system.service`](service/ob1-api-system.service) to
`/etc/systemd/system/ob1-api.service`, and start it:

```sh
systemctl daemon-reload
systemctl enable --now ob1-api
journalctl -u ob1-api -f
```

Give the agents the token in a file of their own, not in `/var/lib/ob1`:

```sh
install -o agent -g agent -m 0600 /dev/null /home/agent/ob1-api.env
{ echo OB1_SAFE_NOTES_URL=http://127.0.0.1:27123
  echo "OB1_SAFE_NOTES_TOKEN=$(jq -r .token /var/lib/ob1/vault/.ob1/api-auth.json)"
} > /home/agent/ob1-api.env
```

Run other `ob1` commands for this vault as `ob1` too, with `sudo -u ob1 -H` in
`/var/lib/ob1/vault`. Some of them need the service to be stopped, see "One instance".

## Giving an agent the token

Every request needs the bearer token from `.ob1/api-auth.json`. That directory also
has the encryption key of the vault, so an agent must never read it. You read the
token once and put it in the environment of the agent:

```sh
# As the operator, in the working directory of the service.
export OB1_SAFE_NOTES_TOKEN="$(jq -r .token .ob1/api-auth.json)"
export OB1_SAFE_NOTES_URL=http://127.0.0.1:27123
start-the-agent
```

Or write the two variables to a file outside of the vault that only the agent reads,
such as an `EnvironmentFile=` of its systemd unit with mode `0600`. The names are a
convention; ob1 does not read these variables.

- An agent that runs as the same user can still open `.ob1/`. Deny that path in the
  permission settings of the agent. Separate user accounts for the agent and the API are
  safer, see "A system service with its own user":
  `.ob1/` has mode `0700`, and the API and a `--mirror` folder keep working.
- To replace the token, stop the API, delete `.ob1/api-auth.json`, start the API, and
  hand out the new one.
- An agent needs only the URL and the token, in its MCP settings: see [`mcp.md`](mcp.md).
- For an agent without MCP, there is the REST API. Tell it to start with `GET /api`, which returns the instructions, or give it
  [`safe-notes-api-agent-guide.md`](safe-notes-api-agent-guide.md). Or give it the command
  [`note`](../contrib/README.md), which reads the two variables from a file.

## Coming from `ob1 get` and `ob1 put`

If agents have worked in a local copy of the vault until now, as in
[`agent-workflow.md`](agent-workflow.md):

1. Bring the old copy in order: `ob1 status` shows what was not uploaded. Upload or drop
   that, because the API never looks at the old copy.
2. Set up the API with a new working directory and a new mirror folder. The old copy cannot
   become the mirror: ob1 refuses a folder with files that it did not put there, also with
   `--mirror-moved`, because it would move away whatever is not in the vault.
3. Take the old way from the agents when you switch. Otherwise they go on using it, and
   nothing checks an ETag there. Remove `~/.ob1/user.json` and the `.ob1/` of the old copy
   from their account, and all instructions, skills and permissions that mention `ob1 put`,
   `ob1 get` or the path of the old copy. Keep the old copy itself, without `.ob1/`, in a
   place that agents do not read, until you are sure that you do not need it.

To go back, stop the API first, and take the token from the agents. The sync server always
has the current vault, so nothing has to be copied back from the mirror: run `ob1 login`,
`ob1 vault setup` and `ob1 pull` in a new, empty folder. Do not go on with the old copy,
which misses every change since the switch.

## Watching it

```sh
curl -s -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" $OB1_SAFE_NOTES_URL/api/status
```

| `state` | Meaning | What to do |
|---|---|---|
| `live` | The mirror is up to date. | |
| `syncing` | Connecting, catching up or downloading. | Wait. |
| `offline` | No connection, for less than `--stale-after`. | Wait. |
| `stale` | The last sync is longer ago than `--stale-after` (2 minutes). | Look at `sync.last_error`. |
| `mirror_error` | Nothing can be stored in the mirror, because its disk is full, not writable or not mounted, or another folder is in its place. Or `.ob1/api-cache/` cannot be written. | Read `mirror.error` and `sync.storage_error` and solve that, see "If the mirror folder is gone". ob1 goes on by itself after its next test, see `mirror.retry_at` and `sync.connections.next_attempt`, or after a restart. |
| `auth_rejected` | The sync server refuses the account token. | Read `sync.last_error`, run `ob1 login`, restart the service. |

Also look at `mirror.unavailable` (files that cannot be downloaded),
`mirror.foreign_changes` (see below), `sync.overwrites` (versions of other devices that a
change of the API replaced, because both came at the same moment; restore them from the
version history in Obsidian unless `merged` is true) and `sync.connections.wait_reason` (why ob1
waits before it connects again; it goes on by itself). With a git journal, look at `journal.stopped`,
`journal.last_error` and `journal.push`.

The files in `.ob1/api-cache/logs/` have a line for everything that the API does. They
are limited to 10 files of 10 MiB and 30 days, see the `--log-*` flags.

## What the daemon does when things go wrong

Whatever fails, ob1 should be a quiet client of the sync server: few connections, few full
listings of the vault, and no download or upload twice. The tests in
`internal/syncengine/gentle_test.go` and `cmd/ob1/gentle_test.go` run every case below against
a test server and check these numbers.

| | What happens | What ob1 does | What the server sees at most | `state`, and where to look | What to do |
|---|---|---|---|---|---|
| a | The network drops every connection. | Waits 2 s, doubling to 1 minute, and after 10 in a row to 10 minutes. Goes on from its cursor. | 11 connections in 6 minutes, then 1 in 10 minutes. One full listing, or one per connection if none was ever complete. | `offline`, `stale`; `sync.connections.wait_reason` | Check the network. A restart does not shorten the wait. |
| b | The server accepts connections but does not answer. | Gives up after 1 minute, then as in a. | As in a. | `offline`, `stale`; `sync.last_error` | Wait. |
| c | The server refuses: an error reply, HTTP 401, 403 or another 4xx. | Waits 1 minute, doubling to 1 hour. | 7 connections in 100 minutes, then 1 an hour. | `auth_rejected`, for other 4xx `offline`, `stale`; `sync.last_error` | `ob1 login`, restart. |
| c | The server is busy: HTTP 429 or 503. | The same, and at least as long as `Retry-After` says, up to 1 hour. | As before. | `offline`, `stale`; `wait_reason` | Wait. A restart does not shorten it. |
| d | The disk of the mirror is full. | Keeps the connection, downloads nothing, tests the disk after 1 minute, doubling to 1 hour. A start on a disk without any room ends with an error. | Nothing new. After a start, 1 connection or none. | `mirror_error`; `mirror.error` | Make room. |
| e | `.ob1/api-cache/` cannot be written. | Keeps an open connection, but opens no new one. Reads go on. Tests the folder as in d. | No connection. | `mirror_error` without a connection; `sync.storage_error` | Make room, or correct owner and mode. |
| f | The `--mirror` folder is deleted, empty or another one. | Downloads nothing. A start ends with an error. | Nothing new, and no connection after a start. | `mirror_error`; `mirror.error` | See "If the mirror folder is gone". |
| f | The same without `--mirror`, in `.ob1/`. | If it is gone, downloads everything again. If it was replaced while ob1 runs, as in d. | Each file once; after a start 1 full listing. | `syncing`; or `mirror_error` | Restart if it was replaced. |
| g | `.ob1/api-cache/` is deleted while ob1 runs. | As in e. The next start is a first start; with `--mirror` it ends with an error, because nothing says any more that this is the mirror. | No new connection. After a start 1 full listing, and each file once. | `mirror_error`; `sync.storage_error` | Restart. With `--mirror`, move the old folder away first. |
| g | The index is missing or corrupt at a start. | Asks for the full listing and finds the files in the mirror. | 1 full listing, no downloads. | `syncing` | |
| h | The login or `vault.json` is missing or unreadable. | Ends with an error before it connects. | Nothing. | The log of the service | `ob1 login`, `ob1 vault setup`. |
| i | One file cannot be downloaded. | Goes on with the others. Tries that one after 1 minute, doubling to 1 hour, also after a restart. | 7 downloads of it in 100 minutes, then 1 an hour; a connection for each one if the server closes it. | `live`; `mirror.unavailable` | Look at the file in Obsidian. |
| i | No file can be downloaded. | After 10 failures, tries one file at a time, at the same intervals. | 10 downloads, then 1 as above. | `syncing`; `mirror.unavailable` | Wait. |
| j | The process is killed and started again, over and over. | Counts connections across starts, and goes on from the saved cursor. | As in a, whatever the pause between the starts is. No full listing within an hour of the last one, no file twice. In the cases d to h as there. | `syncing`, `stale`; `wait_reason` | Find out why in the log. |
| k | The clock jumps between two starts. | Forward: the earlier connections seem to be old. Back: they count as made just now. | Forward: 1 connection and 1 full listing more for each jump. Back: a wait of at most 10 minutes. | `syncing`; `wait_reason` | |
| l | A client repeats a write while there is no connection. | Refuses each one with `503` and `Retry-After`. Nothing is kept for later. | Nothing. | `offline`, `stale` | |

Connections in 24 hours, from `TestConnectionsPerDay`:

| | |
|---|---|
| Normal: one connection stays open, with a new one for the daily listing | 2 |
| Every connection fails at once, with or without restarts | about 155 |
| Every connection lasts just 5 minutes, and then breaks | 288 |
| The worst mix that a test could make up: one connection of 5 minutes after every 10 that fail | about 1,440 |
| The hard limit, 12 in 10 minutes | 1,728 |

- `RestartSec=60`, and `ThrottleInterval` 60 for launchd, fit these numbers: 10 starts in 10
  minutes stay below the limit of 12, so a short series of crashes does not make ob1 wait. The
  limits hold without any pause too, but then each start still reads the whole mirror.
- After a long failure of the network, ob1 can take up to 10 minutes to notice that it is over.
  The same goes for a restart after `ob1 login`, if the token was refused more than 10 times.
- ob1 pings the server every 20 seconds while it is connected, about 4,300 times a day. The
  server closes a connection without messages after 2 minutes.
- What limits connections is in `.ob1/api-cache/connections.json`. If something deletes that
  folder before every start, there is no limit across starts, and each one downloads the vault.
- A program that ends during a download of 8 MiB or more, for example for its use of memory,
  waits before it tries that file again.
- How the real server behaves in these cases is not known, except for what
  [`spec/real-server-probe.md`](../spec/real-server-probe.md) says.

## The mirror folder

With `--mirror DIR`, the notes are in `DIR` under their own names, and agents may read
them there. Nobody may change them:

- The files have mode `0444` and the folders in `DIR` `0555`, whatever the umask is. To keep
  other users out, change the mode of `DIR` itself, for example to `0550`; ob1 only takes
  the write permissions away from it.
- An editor or agent that tries to change something there gets "permission denied" at once.
  After an update from an earlier version, the first start makes the existing mirror read-only.
- Every 5 minutes (`--scan-interval`), and at startup, ob1 looks for changes that it
  did not make. A changed or added file is moved to
  `.ob1/api-cache/rejected/<time>/`, and the version of the vault is restored. Nothing
  there is ever uploaded, and ob1 never deletes it: do that yourself after a look.
  For 24 hours, the replies of the API tell agents about it.
  What cannot be moved, such as a named pipe if `DIR` is on another disk, stays, and
  `mirror.scan_error` in the status names it.
- A change that keeps the size and the modification time of a file is only found when
  the API reads the file or starts again.

Because everything else is moved out of `DIR`, ob1 is strict about it. It refuses a
folder that

- is not empty, unless ob1 has recorded it as the mirror of this vault,
- is at the place of the mirror, but is another folder than before,
- is the working directory, inside it, or around it, or has `.ob1` in its path,
- is a symbolic link, or has no parent folder,
- another `ob1 api` uses.

To move the mirror:

1. Stop the service.
2. Make the folder writable and move it, for example `chmod u+w ~/notes-mirror` and
   `mv ~/notes-mirror /data/notes-mirror`. If that is another disk, use `chmod -R u+w`,
   because `mv` then has to delete the old files; ob1 sets the modes again. A mirror that
   was started without `--mirror` is in `.ob1/api-cache/files`.
3. Start with the new `--mirror` and `--mirror-moved`. ob1 checks that the folder has
   only files that it knows.
4. Take `--mirror-moved` out of the service file again. With it, ob1 also fills an empty
   folder, such as the place of a disk that is not mounted.

To download everything again instead, do the same without step 2. The old folder stays
as it is.

To delete a mirror that is not used any more, or `.ob1/`, stop the service and make the
folders in it writable first: `chmod -R u+w DIR && rm -rf DIR`.

### If the mirror folder is gone

ob1 remembers which folder is the mirror, not only its path. If another one is there, it
changes nothing in it and downloads nothing:

- While the service runs, the state becomes `mirror_error`. If the same folder comes
  back, ob1 goes on after the next scan. After a disk was removed or unmounted by force,
  restart the service too.
- At the start, ob1 ends with an error that says what is wrong. launchd and systemd try
  again every minute, so it goes on by itself once the disk is mounted.

If the mirror really is another folder now, because you restored a backup, copied it to a
new disk, or deleted it to download everything again, start once with `--mirror-moved` as
in steps 3 and 4 above. If ob1 then names a file or folder that was added or changed, move
that away first: a restored mirror must have nothing that is newer than the
`.ob1/api-cache/` that belongs to it. If that takes too long, use an empty folder.

A disk that gets another device number at every mount needs nothing, as long as nothing
else is in the folder. Some network filesystems also give a folder another inode number
each time. There, use a local folder.

## A git journal

Add `--git-repo PATH` to the arguments, and ob1 commits every change of the mirror to that
git repository, for example `--git-repo .ob1/journal.git` or
`--git-repo /Users/you/notes-history.git`. A path that does not exist becomes a bare
repository that only you can read; its parent folder must exist. Look at it with git:

```sh
git --git-dir ~/vault/.ob1/journal.git log --stat --branches='ob1/*'
git --git-dir ~/vault/.ob1/journal.git show ob1/mini:path/to/note.md
```

- The branch is `ob1/<hostname>`, or `--git-branch`. Give the name yourself if the host name
  can change, or if two services use one repository. Never commit to that branch, and
  never give it one that has something else in it: the first commit makes it equal to the
  vault.
- Only text files of at most 5 MiB are committed; `--git-all` adds the rest. That can make the
  repository several times as large as the vault.
- The versions in `sync.overwrites` are not in the journal, because they were never in the
  mirror. They are only in the version history in Obsidian.
- Notes whose names differ only in letter case are all in the repository, but a checkout on
  macOS can only show one of them.
- Files with a `.git` folder in their path are left out, because git cannot have them.
- ob1 stores every version as a file of its own and never packs them. Run
  `git --git-dir PATH gc` now and then, which is safe while the service runs. But do not run it on
  a small machine if the repository has attachments (`--git-all`): git then needs several
  hundred MB of memory. The default, text files only, keeps the journal small.

### Pushing it

With `--git-push REMOTE`, the branch is pushed in the background, at most every
`--git-push-interval` (1 minute). `REMOTE` is a remote from the config of the repository, a URL
or a path. ob1 runs neither git nor ssh for this, so not everything that works for
`git push` works here:

| Remote | What it needs |
|---|---|
| `ssh://git@host/me/notes.git`, `git@host:me/notes.git` | `--git-ssh-key FILE`, or a running ssh-agent that has the key, with `SSH_AUTH_SOCK` in the environment of the service. And the host key in `~/.ssh/known_hosts`. Key files that `~/.ssh/config` names are not read, and only `Hostname` and `Port` in `~/.ssh/config` have an effect. |
| `https://user:token@host/me/notes.git` | The credentials in the URL. Credential helpers, the keychain and `.netrc` are not used. |
| `/path/to/notes.git`, `file://...` | An installation of git in the `PATH` of the service. |

- An ssh push with an ssh-agent was tested by hand against a Gitea server. The automated tests
  push to local repositories, and with a key file to an ssh server that is part of the tests.
- Other users of the machine can see the arguments of a process. Put a URL with a token in
  the config instead, and give the name:
  `git --git-dir PATH remote add nas https://...`, then `--git-push nas`.
- `--git-ssh-key FILE` is for a service without an ssh-agent. ob1 reads the file once, at
  startup, and does not start if the key is encrypted or if anyone but the owner of the file
  has access to it, by its mode; like ssh, it does not look at ACLs. On Windows it always
  refuses this flag. Make a key only for this, and allow it to write to that repository only
  (a deploy key). See the example below.
- ob1 never adds a host key. If the host is not in `known_hosts`, `push.last_error` has
  `knownhosts: key is unknown`, or `unable to find any valid known_hosts file` if there is no such
  file yet. `knownhosts: key mismatch` means that the server has another key than the known one.
- systemd does not set `SSH_AUTH_SOCK` for a service. If your agent has a fixed socket, add
  `Environment=SSH_AUTH_SOCK=%t/ssh-agent.socket` or whatever its path is. On macOS, check
  `launchctl getenv SSH_AUTH_SOCK`, and that `ssh-add -l` lists the key after a reboot.
- A push is never forced. If the branch on the remote has other commits, the state is
  `rejected` and ob1 stops pushing until the next start.
- The remote gets your notes in plain text, and what is in `.obsidian/`, where plugins can
  keep passwords. Obsidian Sync encrypts all of that.

For the system service with its own user, as root:

```sh
sudo -u ob1 ssh-keygen -t ed25519 -N '' -f /var/lib/ob1/journal-key
cat /var/lib/ob1/journal-key.pub          # add this to the git server
# Compare the fingerprint that it asks about. This writes /var/lib/ob1/.ssh/known_hosts.
sudo -u ob1 -H ssh -T -i /var/lib/ob1/journal-key git@nas.example
```

Then use the second `ExecStart=` line in
[`ob1-api-system.service`](service/ob1-api-system.service) instead of the first.

### When it does not work

Trouble with the repository never stops syncing or requests, and does not change `state`.
Look at `journal` in `GET /api/status`:

| | Meaning | What to do |
|---|---|---|
| `stopped`: moved | Something else moved the branch. | Put it back, or restart the service to go on from where it is now. |
| `stopped`: checked out | The branch is checked out in a worktree. | Check out something else there, such as `git checkout --detach`. |
| `stopped`: a part is missing | The repository or the branch was there before, and is missing now or only partly there, such as during a restore or without its disk. ob1 writes nothing to it. | Put all of it back; ob1 goes on by itself. To begin a new history instead, delete `.ob1/git-journal.json` and what is left of the repository. |
| `last_error` | The repository cannot be read or written. | ob1 tries again after 5 seconds, doubling to 5 minutes, and then commits all that it missed. |
| `push.state`: `failing` | The last push failed. | Read `push.last_error`. ob1 tries again after the push interval, doubling to 1 hour. |

ob1 only refuses to start if a setting can never work, such as a repository in the
mirror folder, a folder with something other than a repository, or an unknown remote.

## One instance

Only one `ob1 api` can run per working directory; a second one stops with an error. Where
the system has no file locks that end with a process (anything but macOS, Linux and the
BSDs), delete `.ob1/api-cache/lock` after a crash.

While the service runs, `ob1 put`, `rm`, `experimental mv`, `get` and `pull` are refused in its
directory. Stop it first, or use another directory. While one of these commands runs, the
service cannot start: it ends with an error, and systemd or launchd tries again. On Windows,
that is not checked, so wait for the command yourself.
