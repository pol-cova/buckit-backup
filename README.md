# Buckit

Buckit backs up databases to storage you control. No daemon, Docker, or hosted account required.

## Install

On Linux, macOS, or Windows with Git Bash:

```sh
curl -fsSL https://raw.githubusercontent.com/pol-cova/buckit-backup/main/install.sh | sh
```

Add `~/.local/bin` to your PATH if prompted. For native Windows, download the matching `buckit_windows_*.exe` from [Releases](https://github.com/pol-cova/buckit-backup/releases), compare its SHA-256 with `checksums.txt`, and rename it to `buckit.exe`.

## Quickstart

1. **Set up:** Run `buckit init`. Choose your database and where to store backups. For a first test, use an existing SQLite database and a writable local directory such as `file:///var/backups/buckit`. The wizard runs a trial backup.
2. **Back up now:** Run `buckit backup`.
3. **Try a restore:** Run `buckit restore latest --output recovered.sqlite` for SQLite. For other engines, choose a filename for the unpacked dump. The output file must not already exist. If you encrypted with an age recipient, add `--identity /path/to/age-key.txt` and keep that private key safe.
4. **Check the schedule:** A new job suggests 3 a.m. daily (host time). Enter `-` during setup for manual backups only. The wizard installs the schedule with systemd or cron; to install a saved schedule later, run `buckit schedule install`. On Windows, use Task Scheduler to run `buckit backup`. Run `buckit status` to check when backups run.

## Google Drive

Use Buckit **v0.2.0 or later** for built-in Google sign-in. You don't need a Google Cloud project or OAuth credentials of your own.

1. In `buckit init`, enter **Google Drive** or `gdrive://` for storage.
2. Press Enter to use **Buckit Backups** in My Drive. To use an existing folder, choose option **2**, open the picker link, choose a folder you can write to, and paste the folder ID into the terminal.
3. Open the Google sign-in link, enter the displayed code, and approve access. Use the same Google account as in the picker. No public sharing link is needed.

If access is revoked, run `buckit init --reauthorize-drive`. [Google setup for project maintainers](docs/GOOGLE_SETUP.md) is separate.

## Databases

Install the client tools on the machine running Buckit. Enter passwords in the wizard, not in command-line URLs.

| Database | Example source | Backup / restore tools |
|---|---|---|
| SQLite | `/srv/app.sqlite` | Built in; snapshot held in memory |
| PostgreSQL | `postgres://backup@db.example:5432/app` | `pg_dump` / `psql` |
| MySQL / MariaDB | `mysql://backup@db.example:3306/app` | `mysqldump` or `mariadb-dump` / `mysql` or `mariadb` |
| MongoDB | `mongodb+srv://backup@cluster.example/app` | `mongodump` / `mongorestore` |

## Storage

Create cloud buckets first. Limit credentials to the backup location and grant delete access only if you use retention.

| Destination | Example | What you need |
|---|---|---|
| Local disk | `file:///var/backups/buckit` | Writable directory on a filesystem with hard links |
| Google Drive | `gdrive://` | [Google sign-in](#google-drive) |
| Google Cloud Storage | `gs://bucket/backups` | Application Default Credentials or service-account JSON |
| AWS S3 | `s3://bucket/backups` | AWS credentials |
| Cloudflare R2 | `r2://bucket/backups` | Account ID and bucket-scoped S3 keys |
| Backblaze B2 / Wasabi / DigitalOcean Spaces | `b2://bucket/backups`, `wasabi://bucket/backups`, `spaces://bucket/backups` | Region and S3 keys |
| MinIO / other S3-compatible storage | `minio://bucket/backups` or `s3://bucket/backups` | HTTPS API endpoint and S3 keys |
| SFTP | `sftp://backup@files.example:22/srv/backups` | Verified host key in `known_hosts`, plus an SSH key or agent |

## Retention

Retention rules combine, but the age limit can override them. Buckit protects the newest intact backup. Run `buckit prune --dry-run` to preview deletions.

| Setting | What it keeps | New wizard default |
|---|---|---|
| `keep_last` | Latest N backups | Off |
| `daily` | One backup per UTC day with backups | 7 days |
| `weekly` | One backup per ISO week with backups | 4 weeks |
| `monthly` | One backup per UTC month with backups | 6 months |
| `max_age_days` | Limits how old backups can be | Off |

Run `buckit --help` for more commands or `buckit init --help` for scripted setup.
