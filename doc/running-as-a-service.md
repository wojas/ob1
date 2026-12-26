# Running the API as a service

`ob1 api` is meant to run all the time. It starts without a network connection,
reconnects by itself, and stops in order on `SIGTERM`: it takes no new requests,
gives those in progress 10 seconds, and then closes the mirror. That can take up to
25 seconds in all; the examples allow 40.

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

Copy [`ob1-api.service`](service/ob1-api.service) to `~/.config/systemd/user/` and
adjust the paths. Then:

```sh
systemctl --user daemon-reload
systemctl --user enable --now ob1-api
loginctl enable-linger          # also run while you are not logged in
journalctl --user -u ob1-api -f
```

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
  permission settings of the agent. A separate user account for the agent is safer:
  `.ob1/` has mode `0700`, and the API and a `--mirror` folder keep working.
- To replace the token, stop the API, delete `.ob1/api-auth.json`, start the API, and
  hand out the new one.
- Tell the agent to start with `GET /api`, which returns the instructions, or give it
  [`safe-notes-api-agent-guide.md`](safe-notes-api-agent-guide.md).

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
| `mirror_error` | Nothing can be stored in the mirror, because its disk is full, not writable or not mounted, or another folder is in its place. | Read `mirror.error` and solve that, see "If the mirror folder is gone". ob1 goes on by itself after its next test, see `mirror.retry_at`, or after a restart. |
| `auth_rejected` | The sync server refuses the account token. | Read `sync.last_error`, run `ob1 login`, restart the service. |

Also look at `mirror.unavailable` (files that cannot be downloaded),
`mirror.foreign_changes` (see below) and `sync.connections.exhausted` (too many
connections; ob1 waits by itself).

The files in `.ob1/api-cache/logs/` have a line for everything that the API does. They
are limited to 10 files of 10 MiB and 30 days, see the `--log-*` flags.

## The mirror folder

With `--mirror DIR`, the notes are in `DIR` under their own names, and agents may read
them there. Nobody may change them:

- The files have mode `0444` and the folders `0755`, whatever the umask is. To keep
  other users out, change the mode of `DIR` itself; ob1 leaves that alone.
- Every 5 minutes (`--scan-interval`), and at startup, ob1 looks for changes that it
  did not make. A changed or added file is moved to
  `.ob1/api-cache/rejected/<time>/`, and the version of the vault is restored. Nothing
  there is ever uploaded, and ob1 never deletes it: do that yourself after a look.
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
2. Move the folder, for example `mv ~/notes-mirror /data/notes-mirror`. A mirror that
   was started without `--mirror` is in `.ob1/api-cache/files`.
3. Start with the new `--mirror` and `--mirror-moved`. ob1 checks that the folder has
   only files that it knows.
4. Take `--mirror-moved` out of the service file again. With it, ob1 also fills an empty
   folder, such as the place of a disk that is not mounted.

To download everything again instead, do the same without step 2. The old folder stays
as it is.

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

## One instance

Only one `ob1 api` can run per working directory; a second one stops with an error. Where
the system has no file locks that end with a process (anything but macOS, Linux and the
BSDs), delete `.ob1/api-cache/lock` after a crash.
