# Buckit

Buckit backs up a database directly to storage you control. Run it on the database server, on another machine that can reach the database, or deploy it over SSH. It does not need Docker, a running Buckit daemon, or a hosted account.

## Quickstart

1. **Install.** On Linux, macOS, or Windows with a POSIX shell (Git Bash/MSYS2), run:

   ```sh
   curl -fsSL https://raw.githubusercontent.com/pol-cova/buckit-backup/main/install.sh | sh
   ```

   The installer checks the release SHA-256 and places Buckit in `~/.local/bin`. Set `BUCKIT_BIN_DIR` to use another directory and `BUCKIT_VERSION=vX.Y.Z` to select a release. Add the install directory to `PATH`. On native Windows, download the matching `buckit_windows_amd64.exe` or `buckit_windows_arm64.exe` from [Releases](https://github.com/pol-cova/buckit-backup/releases), compare `Get-FileHash -Algorithm SHA256` with `checksums.txt`, and name it `buckit.exe`. The install line needs the first release; until then build the checked-out code with Go 1.26+, for example `CGO_ENABLED=0 go build -o buckit .` on Unix.

2. **Connect.** Run `buckit init`. Choose the database, its connection, a destination such as `file:///var/backups/buckit`, a schedule such as `0 2 * * *`, retention, and optional encryption. The wizard tests both ends with a trial backup and installs the schedule if supplied. For SQLite, give the path to an existing database: no additional client is needed.

3. **Check.** Run `buckit list`, `buckit verify latest`, and `buckit status`. Run `buckit backup` for a backup outside the schedule. For a recipient-encrypted backup, include `--identity /path/to/age-key.txt` when verifying or restoring.

### Scripted or one-off jobs

```sh
buckit init --non-interactive --job app --from /srv/app.sqlite --db sqlite \
  --to file:///var/backups/buckit --schedule '0 2 * * *' --keep-last 7

buckit backup --job app --db sqlite --from /srv/app.sqlite --to file:///var/backups/buckit
```

Flags override environment variables and config. Use `BUCKIT_JOB`, `BUCKIT_DB`, `BUCKIT_FROM`, and `BUCKIT_TO` instead of flags. Set a distinct job name per source sharing a destination. On Linux, root defaults to `/etc/buckit/config.yaml`; non-root uses `$XDG_CONFIG_HOME/buckit/config.yaml` or `~/.config/buckit/config.yaml`. macOS and Windows use their OS user config directories. `--config` or `BUCKIT_CONFIG` selects a different file; `secrets.yaml` is adjacent to a file named `config.yaml`, or uses the suffix `.secrets.yaml` for other names. The wizard keeps passwords and tokens in the separate private file (mode 0600 on Unix). On Windows, keep the files under a private user profile with appropriate ACLs.

## Databases

Buckit connects to hostnames and IPs reachable from wherever it runs. Install the database client tools where Buckit runs, not necessarily on the database server.

| Engine | Example source (`--from`) | Requirement |
|---|---|---|
| SQLite | `/srv/app.sqlite` or `file:///srv/app.sqlite` | Embedded online snapshot API reads the live database, including WAL transactions. The snapshot is serialized in memory; size the host for several times the database file size. |
| PostgreSQL | `postgres://backup@db.example:5432/app?sslmode=verify-full` | `pg_dump` for backup and `psql` for database restore. Use a dump client at least as new as the server. The default verifies TLS hostnames; set `PGSSLROOTCERT` or `sslrootcert` as needed. `PGDATABASE`/libpq variables or `PGSERVICE` also work. A dump covers one database, not server roles/privileges. |
| MySQL / MariaDB | `mysql://backup@db.example:3306/app?ssl-ca=/etc/db-ca.pem` | `mysqldump` or `mariadb-dump`; restore uses `mariadb` or `mysql`. Remote TLS verification is on by default, and a consistent online backup needs transactional tables with no concurrent schema changes. |
| MongoDB | `mongodb+srv://backup@cluster.example/app` | `mongodump` and `mongorestore` from MongoDB Database Tools; enter the full URI in the wizard or set `BUCKIT_MONGO_URI`. Mongo credentials are given to the vendor tool via a private temporary options file, never on its command line. |

Enter the password in `init`, use `BUCKIT_DB_PASSWORD` for an ad hoc run, or use existing client authentication (e.g. `PGPASSFILE`). Avoid putting passwords in CLI URLs or shell history. For a local development database with no TLS only, use `sslmode=disable` in a PostgreSQL URL or `tls=disable` for MySQL. Use a read-only backup user with permission for the objects you intend to export.

## Storage

The target URL identifies storage and an optional prefix, not credentials. Create the target bucket in advance and scope credentials to the chosen backup bucket/prefix. For Google or S3, allow create, list, and get as needed; allow delete only if retention is enabled. For scheduled jobs enter secrets in `init`, use standard on-host provider credentials, or make them available to the scheduler account explicitly; your interactive shell exports are not inherited automatically.

| Destination | Example | Setup |
|---|---|---|
| Local | `file:///var/backups/buckit` | Private writable folder on a filesystem supporting hard links. Use a separate disk when possible. |
| Google Cloud Storage | `gs://my-bucket/postgres` | Use ADC (e.g. a VM service account), set `GOOGLE_APPLICATION_CREDENTIALS`, or enter a service-account JSON path in `init` (`BUCKIT_GCS_KEY`). |
| Google Drive | `gdrive://` | Sign in from any browser. Buckit creates or reuses a **Buckit Backups** folder in My Drive, or you can choose an existing folder. |
| AWS S3 | `s3://my-bucket/postgres` | Use an AWS environment credential, profile in `~/.aws/credentials`, supported workload credentials, or enter an access key pair. Set `AWS_REGION` if needed. |
| Cloudflare R2 | `r2://my-bucket/postgres` | Create an R2 Object Read & Write token scoped to the bucket. Copy its **Access Key ID** and **Secret Access Key**; in `init` enter those and your **Cloudflare account ID**, or set `BUCKIT_R2_ACCOUNT_ID`. Custom jurisdictions can use `BUCKIT_S3_ENDPOINT`. |
| MinIO | `minio://my-bucket/postgres` | Set the HTTPS S3 API endpoint in `init` or `BUCKIT_S3_ENDPOINT`, not the web console URL. For a loopback emulator only, HTTP is accepted. |
| Backblaze B2 | `b2://my-bucket/postgres` | Enter your regional S3 location (e.g. `us-west-004`) and a bucket-scoped application key ID/key. |
| Wasabi | `wasabi://my-bucket/postgres` | Enter your bucket region (e.g. `us-east-1`) and access key pair. |
| DigitalOcean Spaces | `spaces://my-space/postgres` | Enter the Space's region (e.g. `nyc3`) and a Spaces access key pair. |
| Other S3-compatible | `s3://my-bucket/postgres` | Set `BUCKIT_S3_REGION`, `BUCKIT_S3_ENDPOINT`, and the AWS credentials or enter provider settings in `init`. |
| SFTP | `sftp://backup@files.example:22/srv/backups` | Verify the host fingerprint and add it to OpenSSH `known_hosts` first. Use an SSH agent or enter a private key path (`BUCKIT_SSH_KEY`). A scheduled job needs either a dedicated readable key or persistent agent access. Set `BUCKIT_SSH_KNOWN_HOSTS` for a separate trust file. |

### Google Drive in 60 seconds

1. Run `buckit init`. Choose **Google Drive** (or enter `gdrive://`).
2. Press Enter for **Buckit Backups**. To use an existing folder instead, choose option 2, follow the picker link, and paste the folder ID it returns. Use the same Google account in both screens and choose a folder you can write to. A public sharing link is not needed and doesn't grant Buckit access.
3. Open the Google sign-in URL (or scan the QR code), enter the code, and authorize Buckit. The wizard runs a trial backup. Check it with `buckit verify latest`.

A configured release requires no Google Cloud setup from you. Buckit requests only `drive.file` and saves its refresh token in `secrets.yaml` (0600 on Unix). Existing Buckit-created folders are reused, even if named **Buckit** by an older release. Use `buckit init --reauthorize-drive` if access is revoked. Development builds with no built-in Google client need `BUCKIT_GOOGLE_CLIENT_ID` and `BUCKIT_GOOGLE_CLIENT_SECRET` (the old `BUCKIT_DRIVE_CLIENT_*` environment variables still work). See the [maintainer setup](docs/GOOGLE_SETUP.md) for the OAuth clients and picker.

## Scheduling and retention

- `buckit schedule install` installs the saved five-field cron expression as a systemd timer when the system/user manager is available, or in the user's crontab otherwise. Use `--backend cron` to choose explicitly. The host's time zone applies. Linux user timers need a live user manager (or lingering enabled by the administrator). On Windows, use Task Scheduler to run `buckit.exe backup`; automatic installation only supports systemd and cron.
- `buckit status` reports the last run and next configured run. `buckit schedule logs` shows recent output; `buckit schedule remove` removes Buckit's own timer/job without deleting backups. For failure notifications, set `failure_webhook` in `secrets.yaml` or `BUCKIT_FAILURE_WEBHOOK` for a Slack/Discord-compatible HTTPS webhook.
- For a new interactive job, Buckit suggests 03:00 daily (host time) and retains the latest backup in each of 7 days, 4 weeks, and 6 months with backups. Enter `-` at the schedule prompt for manual backups only. Existing jobs and scripted init keep their previous behavior. `keep_last`, `daily`, `weekly`, and `monthly` are additive: the newest backup in each of the most recent N distinct UTC days/ISO weeks/months with backups is kept. `max_age_days` caps those rules, but the newest intact backup is protected. Once a new backup is uploaded, Buckit checks that at least one stored backup matches its manifest before deleting anything. Review with `buckit prune --dry-run`; then run `buckit prune` to apply manually. Drive moves objects to Trash; versioning or lifecycle policies on other providers may affect actual reclamation.

```yaml
retention:
  keep_last: 5
  daily: 7
  weekly: 4
  monthly: 6
  max_age_days: 190
```

## Encryption, integrity, and restore

The backup pipeline streams the database dump through zstd (use `init --compression gzip` to opt out), optional age encryption, and directly to the target. No plaintext dump is written to disk during backup; SQLite holds its snapshot in RAM. Local/SFTP targets stage the **final encoded bytes** at the destination before publishing. Each completed backup has a separate manifest with its stored SHA-256, size, database, engine and available version information.

- Prefer an age public recipient: generate keys with `age-keygen -o identity.txt` elsewhere and enter only the recipient on the server. Keep an offline copy of the identity and supply it with `--identity` for verify/restore. Passphrase mode stores the backup passphrase in the restricted secrets file; retain it separately. Loss of either key prevents recovery.
- `buckit verify latest` reads the entire object, decrypts/decompresses it, and compares the stored bytes to the manifest. A SHA-256 sidecar detects corruption, not a malicious storage operator who can replace both files; use age and protect storage write access.
- `buckit verify latest --restore-test 'postgres://user@host/new_scratch_db'` also imports into a separate, existing empty scratch database; it does not provision or delete that database. Do not point it at production.
- `buckit restore latest --output recovered.sql` downloads and verifies an unpacked dump, refusing to overwrite the output. With `buckit restore latest --to 'postgres://user@host/new_db'`, the tool verifies the dump before importing into an existing empty database. Set `BUCKIT_RESTORE_PASSWORD` if needed. Use `--output recovered.sqlite` or `--to /path/to/new.sqlite` for SQLite. Restores need temporary space for the unpacked data. On ad hoc restore, `--target` selects **backup storage** and `--to` selects the **restore destination**.
- MongoDB direct restore remaps the original database to a named empty database in the destination URI. To recover an archive containing more than one database, use `--output recovered.archive` and import it with the vendor tool.

## Manage backup agents over SSH

Put a job's configuration on the control machine with `buckit --config ./remote.yaml init --no-trial`. The database URL and any local target/database paths are interpreted **on the remote host**, so URLs can use a loopback-only database on that host. Include a schedule; install the needed vendor dump tools and cron/systemd on the remote host. Confirm the remote SSH fingerprint and load your key in OpenSSH or ssh-agent on the control machine, then run:

```sh
buckit --config ./remote.yaml remote add backup@server.example --name server-a
buckit --config ./remote.yaml remote list
buckit --config ./remote.yaml remote status server-a
buckit --config ./remote.yaml remote run server-a
buckit --config ./remote.yaml remote logs server-a
buckit --config ./remote.yaml remote remove server-a
```

Buckit checks the SSH host key, detects the platform, copies the appropriate binary and private config into the remote user's `~/.config/buckit/agents/`, performs a trial backup and installs the timer. It records the agent in an adjacent inventory on the control machine. Use a dedicated SSH account and key rather than root. Automatic deployment targets Linux/macOS amd64/arm64; cross-platform installs from an unreleased build need `remote add --binary ./path/to/remote-buckit`. `remote remove` removes installed configuration and the schedule, not stored backups. For remote Drive jobs use `init --no-trial --reauthorize-drive` on the control machine; Buckit transfers the saved token at deployment.

## Development

```sh
CGO_ENABLED=0 go test ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go build -trimpath -o buckit .
```

CI cross-builds Linux, macOS, and Windows on amd64 and arm64. Tagging a release publishes the binaries and `checksums.txt`. Docker is optional: `docker build -t buckit .`; mount the config and data and pass `--config /mounted/config.yaml`. Let a host scheduler invoke the container rather than trying to install cron inside it.
