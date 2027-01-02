# Backups and disaster recovery

Switchboard can back up its control plane (the "planner": projects, chats, memory,
settings, keys) to S3-compatible storage you own, encrypted on the server before anything
leaves it, and bring it back on a new server.

**Backups are off until you turn them on.** A new server never uploads anything, on a
schedule or otherwise. Restoring a backup from the app's first screen works whether or not
the new server has backups set up.

## Turning backups on

1. Create a bucket at any S3-compatible storage: AWS S3, Cloudflare R2, Backblaze B2,
   Wasabi, or MinIO. Create an access key that can list, read, write and delete in it.
   A lifecycle rule that removes incomplete multipart uploads after a few days is a good
   idea (Switchboard aborts its own failed uploads, but a crash can leave parts behind).
2. In the app, open **Settings → Backups → Set up backups**. Enter:
   - the endpoint, for example `https://s3.eu-central-1.amazonaws.com`,
     `https://<account>.r2.cloudflarestorage.com`, or `http://10.0.0.5:9000` (plain http
     only for this computer, your LAN or your tailnet);
   - the region (`us-east-1` when empty; `auto` for R2), the bucket and an optional folder;
   - the access key and secret;
   - path-style addresses: on for MinIO and most self-hosted storage, off for AWS, R2, B2
     and Wasabi.
3. **Test connection** writes, lists, reads and deletes a small object there.
   **Continue** tests again and saves the settings.
4. The app shows your **backup key** (`sbk1-…`) once. Store it in your password manager,
   away from the server. You need it, and the storage details, to restore. Nothing else is
   needed.
5. Tick **I've saved the key** and press **Turn on backups**. The first backup starts within
   a minute. After that one runs every day at 03:00 (server time; you can change it), and
   the newest 14 are kept (you can change that too). **Back up now** runs one at any time.

**Turn off** stops backups. The destination, the key and the backups already in the bucket
are kept. **Turn on backups** starts them again.

The sidebar warns when backups are on but the last one failed, when the last success is more
than two days old, or when they're paused after a restore.

**Verify** (next to each stored backup) downloads that backup, decrypts it and checks every
file against its manifest. It restores nothing.

## What a backup holds

| In the backup | Why |
|---|---|
| `switchboard.db` | Projects, chats and their transcripts, artifacts, settings, providers and model keys, Git connections, automations, machines (their token hashes, and those of removed machines), usage, inbox. A consistent copy (`VACUUM INTO`), taken while the server runs. |
| `projects/<id>/memory/` | Each project's memory and its git history. It's copied under the memory lock. |
| `projects/<id>/skills/` | The project's skills and their git history. It's copied under the skills lock. |
| `projects/<id>/repos/*.git` | The shared repositories: every chat's published branch, and the only copy of repositories without a URL. |
| `blobs/` | Attachments and media. |
| `machine-id`, `instance` | The identity chats see, and the label of this server's containers. |

| Left out | Why |
|---|---|
| `vault.key` | The key that opens the database's sealed credentials is **not** in the backup: a destination (often off-machine) holding it would hand over every secret with the archive. Keep it offline — **Settings → Security → Export vault key** downloads a `.sbvk` file (Owner, confirm); a restore matches the archive's key id against it. Archives from before the key left them carry their own copy. |
| A ChatGPT plan's sign-in | OpenAI wants its tokens kept on the user's own server. Sign in again after a restore; the provider and its settings are there. |
| A Grok plan's API key | It is the user's personal key. Connect the plan again after a restore; the provider and its settings are there. |
| `threads/` (chat workspaces and homes) | Scratch space. Committed work is in the shared repositories. **Work a running chat hasn't committed is not in a backup.** |
| `projects/<id>/upstream` | A copy of the Git host's repository. It's cloned again when needed. |
| `projects/<id>/stage` | Push staging. Pending push approvals are denied on restore, so ask again. |
| Project and base images, `build/` | Rebuilt from each project's bootstrap on first use. |
| `assets/`, `tmp/`, `update/`, `*.damaged-*` | Written at start, temporary, or damaged copies set aside. |

**Consistency.** The database is copied first, then the files, so the files are at least as
new as anything the database refers to. Shared repositories are written by agents (pushes,
`git gc`) while a backup runs. They're copied without running git:

- HEAD and the refs come first, then loose objects, then packs;
- the pack directory is listed again at the end, and a repack meanwhile starts that copy over;
- object files are hard-linked from the open file rather than copied, which is quick and
  can't be redirected by a link.

A test backs up in a loop while another process commits, pushes and runs `git gc`. Every
copy passes `git fsck --strict`.

Agents can also leave things in a shared repository that a copy must not trust: links,
FIFOs, names an archive can't hold, or a repository directory swapped for a link. Files
are opened without following links and without waiting, and only plain files are taken.
A repository that still can't be copied is left out and named. The rest of the backup goes
ahead, and the app warns which repositories were left out.

## Format and encryption

`switchboard-<UTC time>-s<schema>-<version>.sbbk` in the bucket. The name says when the
backup was made and by which version, without downloading it.

- A gzip-compressed **tar**. `backup.json` (version, schema, time, counts) comes first.
  `manifest.json` comes last and lists every file's size and SHA-256.
- **Encrypted** with AES-256-GCM in 1 MiB chunks (the STREAM construction):
  - Each chunk's nonce is its counter plus a last-chunk flag, so reordered, repeated,
    dropped or cut-off chunks fail to decrypt.
  - The header (magic, version, time, key id, salt) is authenticated with every chunk.
- **The key** is a random 256-bit recovery key, not a password:
  - Each backup's data key is HKDF-SHA256 of it with that backup's random salt.
  - No password hashing is needed. A password would be the weak point of an archive that
    holds every secret.
  - A typo in the key is caught by its checksum, and a wrong key is reported as such,
    before anything is downloaded in full.
- Uploads use multipart for anything over 16 MiB, each part signed with SigV4. Switchboard
  has its own small S3 client and needs no AWS SDK.

## Security

- Everything is encrypted on the server before it is uploaded. The storage never sees what's
  in a backup. The S3 secret and the backup key stay on the server, sealed with `vault.key`
  like other credentials. The app sends them once and never gets them back. Logs show the
  bucket and endpoint, never credentials.
- **A backup holds every secret on the server.** Whoever has both a backup and its key has
  everything: chats, model keys, Git tokens and project secrets.
- A stolen Owner device could try to send the server's backups to someone else's bucket.
  To prevent that, **changing the destination needs the
  current backup key** once the setup is finished. So does forgetting the settings.
  Changing the schedule, turning backups off and on, and testing don't need the key:
  they can't send a backup anywhere new. Testing uses the saved secret only for the saved
  destination. Turning backups on to finish a setup names the key the user was shown, so a
  setup someone restarted meanwhile isn't turned on with a key nobody saved.
- **What the key gate doesn't cover:** an Owner device can still lower how many
  backups are kept and press Back up now, which prunes older backups at the same
  destination. Retention removes only Switchboard's own backups, never other objects.
- Every connected app shows a notice when backups are set up, turned on or off, or sent to a
  new destination.
- **Lost the key?** Old backups can't be opened without it. On the server, run
  `swbctl backup-reset` (it needs shell access to the server, which proves it's
  you). Then set backups up again to get a new key.
- **Restoring never runs anything from the archive.**
  - Only known paths are accepted, as plain files: no links, devices or `..`.
  - Files are written through `os.Root` into a new directory and checked against the
    manifest.
  - Git directories come back without hooks, alternates or worktree links. Their config is
    rewritten, keeping only the object and ref formats.
- A restore through the API is accepted only by an empty server: no projects, chats,
  providers, connections or machines. A server in use can only be replaced from its own
  shell with `swbctl restore --force`.

## Restoring

Restore is for when the server is gone (a dead disk, a deleted data directory) or when you
move to another machine. Have three things ready:

- the storage details: endpoint, region, bucket, folder, access key and secret;
- the backup key;
- the vault key (the `.sbvk` file from **Settings → Security → Export vault key**) for a
  backup taken since the key left the archives: the restore matches the archive's key id
  against it, and refuses without it unless you say the credentials are discarded
  (`swbctl restore -discard-credentials`: the sealed columns blank, every sealed setting row
  deleted with them — the backup destination and its key, web-search credentials, any sealed
  value — and the kept old keys drop; the restored server makes a fresh key at its start and
  its backup configuration is set up again).

### From the app (a new computer or server)

1. Install Switchboard and start the app. On the first screen choose **Restore from a
   backup**.
2. Choose where it runs:
   - **This computer**: Switchboard starts here.
   - **A server already running**: a new, empty one on your tailnet. To set one up first,
     use **On a server → Set it up**, then go to its **Settings → Backups → Restore**.
3. Enter the storage details and the backup key, then press **Find backups**.
4. Pick a backup (the newest is selected) and press **Restore this backup**. The server
   downloads it, checks every file, swaps it in and restarts. The app then connects to it.

### From the command line

```sh
systemctl --user stop switchboard           # if one is running on this data directory
                                            # (one set up before the single binary: switchboardd)
export SB_BACKUP_ENDPOINT=https://s3.eu-central-1.amazonaws.com SB_BACKUP_REGION=eu-central-1 \
       SB_BACKUP_BUCKET=my-switchboard-backups SB_BACKUP_PREFIX=switchboard \
       SB_BACKUP_ACCESS_KEY=… SB_BACKUP_SECRET_KEY=…    # SB_BACKUP_PATH_STYLE=1 for MinIO
read -rs SB_BACKUP_KEY && export SB_BACKUP_KEY        # paste the key; it isn't echoed
swbctl restore -list                                  # what's there
swbctl restore                                        # the latest, into ~/.local/share/switchboard
systemctl --user start switchboard
```

- **Choosing what and where:**
  - `-backup NAME` restores another backup than the latest.
  - `-data DIR` restores into another directory.
  - `-file backup.sbbk` restores a backup you downloaded yourself.
- **Settings from a file:** `-config FILE` reads the storage settings and key from a JSON
  file (`endpoint`, `region`, `bucket`, `prefix`, `access_key`, `secret_key`, `path_style`,
  `key`). `-key-file FILE` reads the key alone.
- **The key is never a command-line argument:** others on the computer could read it in
  the process list.
- **The data directory must be empty.**
  - With `-force`, what's there is moved to `<dir>.before-restore-<time>`, never deleted.
  - Restore refuses to run while a server uses the directory. The server holds a lock on
    `<dir>.lock`, beside the directory, so the lock is the same file when a restore swaps
    the directory.

### After a restore

- **Back as they were at the backup:**
  - Projects, chats and transcripts, memory with its history, artifacts and attachments;
  - settings, models and keys, Git connections, automations, machines and usage.
- **Chats come back stopped.**
  - Their workspaces weren't in the backup. A chat starts again from its branch when you
    message it.
  - Messages that were being handed over are queued again, and push permissions are
    ended. Pending push approvals are denied, so ask again.
  - A restored server gets a new instance id. Containers of the server it replaces are
    never taken for its own. At the first start, those whose workspaces are gone are
    removed. One whose workspace still exists elsewhere is left alone: it belongs to
    another Switchboard, such as the original during a test restore on the same computer.
  - A test restore beside the original on one Docker host is safe for the original. The
    restored server finds containers by their `switchboard.host` label (`local@<instance>`)
    and never stops, removes or reuses the original's. Whichever starts a chat second names
    its container `sb-<chat>-<suffix>` (the first has the usual `sb-<chat>`). Each prunes only
    project images it built (labelled with its instance); with the same bootstrap they may
    share an image tag, and one pruned by the other is built again when needed. The two still
    share the project's repositories on GitHub or GitLab, so don't push from both.
  - A chat whose workspace was kept because it had unsaved work loses that work: the
    workspace isn't in the backup.
- **Scheduled backups are paused** until you press **Resume backups** in Settings →
  Backups. A test restore then can't prune the backups of the server it came from. Don't run
  two servers restored from the same backup with backups on: they share a folder and its
  retention.
- **Project images rebuild** on first use from each project's bootstrap. Repositories with
  a URL are cloned again from their Git host when a chat needs them.
- **Older and newer backups:**
  - A backup from an **older Switchboard** is migrated when it's restored.
  - One from a **newer** Switchboard is refused with the versions in the message. Update
    Switchboard first.
- **Machines** reconnect by themselves when the restored server has the same address (the
  same tailnet name). Their tokens are in the backup — except a machine that **rotated its
  token after this backup was taken** (they rotate about every 83 days): the restored server
  doesn't know its new token, and the machine waits with "doesn't know this machine's token".
  Rotate it on the restored server (`swbctl machine rotate <id>`) and put the new token on it,
  or enrol it again (`swbctl machine add`). `swbctl restore` lists the machines the backup
  holds.
  - If the address changed, set `SB_SERVER` in `~/.config/switchboard-machine/env` on each
    machine and run `systemctl --user restart switchboard-machine`.
  - A new, empty server answers machines it doesn't know with "try again later" rather
    than "removed", so they wait for the restore instead of uninstalling themselves.
  - A machine added after the backup was taken isn't known to the restored server: add it
    again.
  - A machine removed after the backup was taken shows up again, offline: it uninstalled
    itself when it was removed. Remove it again.
- **The app:** other computers connect to the restored server by its address (Settings →
  Server → Change server). A restore resets the server's auth state: the paired devices are
  gone, and the first client to connect claims the server again with the bootstrap secret it
  prints at the restored server's first start (kept in `<data>/bootstrap-secret`).

## Checking it works

`go test ./internal/backup/ ./internal/core/` covers:

- the encryption round trip and tampering: truncation, flipped bytes, reordered and
  repeated chunks, a wrong key;
- SigV4 against AWS's published test vectors;
- multipart uploads, aborts and paged listing against a fake S3;
- manifest checks and restore path safety: traversal, links, devices, hooks and config;
- snapshots of repositories while they change;
- a full backup and restore of a populated server;
- older and newer schemas;
- a fresh server that never uploads anything.
