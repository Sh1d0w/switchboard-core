---
title: Back up and restore
description: Protect the control plane's state with encrypted backups to S3-compatible storage, and restore it after a disaster.
sidebar_position: 11
tags: [how-to, operations, data-safety, backup]
---

# Back up and restore

Your **code** is safe on GitHub or GitLab once it's pushed. Everything else lives only on the
control plane, and a backup keeps it. That means:

- projects and their settings, chats and transcripts, project memory and skills, artifacts
  and attachments;
- provider keys and secrets, and Git connections (a [ChatGPT sign-in](chatgpt-plan.md) and a [Grok plan's key](grok-plan.md) are left out: connect them again after a restore);
- every chat's published branch and the branches nobody pushed yet, in the shared
  repositories;
- automations and machine enrolments.

The full reference, with the format, what is left out and why, and the security model, is
[Backups and disaster recovery](../../disaster-recovery.md).

<!-- source: internal/core/backup.go (what goes in), internal/core/restore.go, internal/backup/ -->

## Turn backups on

Backups are **off by default**. Nothing is uploaded until you finish the setup.

1. Create a bucket at any S3-compatible storage (AWS S3, Cloudflare R2, Backblaze B2,
   Wasabi or MinIO), and an access key that can list, read, write and delete in it.
2. **Settings → Backups → Set up backups.** Enter the endpoint, region, bucket, an optional
   folder, the access key and the secret. Turn on path-style addresses for MinIO.
3. **Test connection**, then **Continue**. Switchboard tests the storage again and saves it.
4. Your **backup key** (`sbk1-…`) is shown **once**. Store it in your password manager, away
   from the server. To restore, you need it and the storage details, nothing else.
5. Tick **I've saved the key** and press **Turn on backups**. The first backup runs within a
   minute. After that, one runs every day at the hour you choose, and the newest 14 are kept.
   **Back up now** and **Verify** are there whenever you want them.

Backups are encrypted with AES-256-GCM on the server before they leave it, so the storage
only ever sees ciphertext. **Whoever has both a backup and its key has every secret on the
server.** Changing where backups go needs the key.

The sidebar warns when backups are on but failing, more than two days old, or paused after a
restore.

## Restore

- **From the app:** on a fresh install, the first screen offers **Restore from a backup**.
  Choose this computer or a new server, enter the storage details and the key, pick a
  backup, and watch it restore. The app then connects to the restored server.
- **From the command line**, on the new server with the daemon stopped:

  ```sh
  export SB_BACKUP_ENDPOINT=… SB_BACKUP_BUCKET=… SB_BACKUP_PREFIX=… \
         SB_BACKUP_ACCESS_KEY=… SB_BACKUP_SECRET_KEY=…
  read -rs SB_BACKUP_KEY && export SB_BACKUP_KEY
  swbctl restore                  # the latest backup, into the default data directory
  ```

- **After a restore:**
  - Chats come back stopped, and start again from their branches when you message them.
  - Project images rebuild on first use.
  - Scheduled backups wait until you resume them.
  - Machines reconnect if the server kept its address. A machine that rotated its token
    after this backup was taken can't (the restored server doesn't know its new token):
    `swbctl machine rotate <id>` and put the new token on it, or `swbctl machine add`.
    `swbctl restore` lists the machines the backup holds. Otherwise, update `SB_SERVER` in
    `~/.config/switchboard-machine/env` on each one.
  - The restored server has no paired devices: the first client claims it again with the
    bootstrap secret printed at its first start (`<data>/bootstrap-secret`).

```mermaid
flowchart LR
  subgraph cp[Control plane]
    db[(Database + vault key)]
    mem[Memory and skills]
    mir[Shared repositories]
    blobs[Attachments]
  end
  cp -->|daily or Back up now| arc[tar + gzip]
  arc -->|AES-256-GCM, your backup key| enc[Encrypted archive]
  enc -->|upload| s3[(S3-compatible bucket)]
  s3 -->|keep the newest N| s3
  s3 -->|Verify: download, decrypt, check| ok[OK]
  s3 -->|Restore: CLI or first screen| new[New control plane]
  new -->|machines reconnect| pool[Machines]
```

## Without the backup feature

You can also copy the data directory by hand, with the server stopped
(`systemctl --user stop switchboard`). Always include `vault.key`: without it, the
database's secrets can't be read. Keep such a copy as private as the server: together, the
two files reveal every secret.

## Related

- [Backups and disaster recovery](../../disaster-recovery.md): the full reference
- [Data directory reference](../reference/data-directory.md)
- [Security model: keys and secrets](../concepts/security-model.md#keys-and-secrets)
