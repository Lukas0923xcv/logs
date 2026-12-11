# Changelog

All notable changes are listed here. Versions follow
[Semantic Versioning](https://semver.org/). New or changed configuration
variables are listed under "Configuration" for each version, so you can
compare your files in `/etc/logs/` after an upgrade.

## [0.4.0] - 2026-12-11

### Added

- `logs-analyze` can open GitHub issues for open problems: one issue per
  problem of at least a minimum severity (default `high`), a "still open"
  comment on later days instead of a duplicate, a last comment when the
  problem is no longer reported. Issues are never closed automatically.
  Labels per issue, per severity and per host. The state is kept in
  `/var/lib/logs-analyze/issues.json`; the settings page shows whether it is
  on. A GitHub error is noted in the run history and does not fail the run.

### Configuration

`/etc/logs/analyze.env`: `LOGS_ANALYZE_GITHUB_REPO`,
`LOGS_ANALYZE_GITHUB_MIN_SEVERITY`, `LOGS_ANALYZE_GITHUB_LABELS`,
`LOGS_ANALYZE_GITHUB_SEVERITY_LABELS`, `LOGS_ANALYZE_GITHUB_HOST_LABELS`.
`/etc/logs/analyze.secrets.env`: `LOGS_ANALYZE_GITHUB_TOKEN`. All optional;
without repository and token nothing changes. The installer does not change
existing files: copy the new lines from the examples in
`/usr/local/share/logs/`.

## [0.3.0] - 2026-12-11

### Added

- **Claude log review** (`logs-analyze`): a new service with its own web UI on
  `127.0.0.1:8485`. Every evening (default 20:00) Claude reviews the newest
  collected day and reports the problems that were not resolved by the end of
  the day, with severity, hosts, evidence lines and a suggestion; problems
  that recovered are listed briefly. Issues that stay open carry an "open
  since" date across days. "Start review" runs it on demand for any raw day.
- Claude starts from a digest of all error and warning lines grouped into
  patterns and checks the outcome with three read-only tools (`list_sources`,
  `grep`, `read_lines`).
- Settings in the web UI: model (Claude Fable 5.2, Opus 5.5, Sonnet 5.5,
  Haiku 5.5), reasoning effort (`low` to `max`), schedule time, cost limit per
  run, request limit, digest size, secret masking.
- Server-side refusal fallback on the models that support it; prompt caching
  for the conversation; streamed requests.
- Installer: downloads, verifies and installs `logs-analyze`, creates the user
  `logs-analyze`, `/etc/logs/analyze.env` and `/etc/logs/analyze.secrets.env`
  (0600 root), installs and starts `logs-analyze.service`. New option
  `--no-analyze`. `--uninstall --purge` also removes the user and
  `/var/lib/logs-analyze`.
- Release files: `logs-analyze-linux-amd64` and `logs-analyze-linux-arm64`.

### Configuration

New file `/etc/logs/analyze.env` (see `analyze.example.env`):
`LOGS_DATA_DIR`, `LOGS_ANALYZE_LISTEN`, `LOGS_ANALYZE_BASE_PATH`,
`LOGS_ANALYZE_WEBUI_URL`, `LOGS_ANALYZE_TITLE`, `LOGS_ANALYZE_BASIC_AUTH_FILE`,
`LOGS_ANALYZE_TRUSTED_ORIGINS`. New file `/etc/logs/analyze.secrets.env`:
`ANTHROPIC_API_KEY`. Without a key the service starts and runs no reviews.

## [0.2.1] - 2026-11-13

### Fixed

- `rsyslog_receiver` role: with `logs_syslog_udp_port` or
  `logs_syslog_tcp_port` set to `0`, the template still loaded `imudp` and
  `imtcp`. `rsyslogd -N1` then failed with "module loaded, but no listeners
  defined", and so did the task "Check the complete rsyslog configuration".
  Now a module is loaded only for a protocol whose port is above 0, and the
  `$AllowedSender UDP` / `TCP` lines are written only for enabled protocols.
- The role stops with a clear message, before it changes anything, if both
  ports are `0`.
- New test `tests/rsyslog-template-test.sh` (also run in CI) renders the
  template for UDP only, TCP only and both, and checks each with
  `rsyslogd -N1`.

### Configuration

No new variables. Documented: a port of `0` turns that protocol off.

## [0.2.0] - 2026-11-13

### Added

- Web UI: zip downloads of a day. "Download all as zip" on the day page, a
  checkbox per source and per host with "Download selected as zip", and
  "Download host as zip". Works for raw days and for archived days (the
  `.tar.zst` is read once and only the selected files are written). Streamed
  with fast deflate, so memory stays flat (measured: 29 MiB resident while
  zipping a day with a 1 GiB file). Missing selected files are listed in
  `<day>/MISSING.txt`; an empty selection is refused. Endpoint:
  `GET /zip/<day>` with optional `f=<host>/<file>` and `h=<host>` parameters.
- Web UI: an optional script, `/static/select.js`, for select all/none, host
  toggles and a running size. The page works without it. The content security
  policy now allows scripts from the UI itself (`script-src 'self'`).

### Configuration

Web UI (`/etc/logs/webui.env`): `LOGS_ZIP_STREAMS` (default `2`). The existing
`LOGS_ARCHIVE_STREAMS` now also limits zips of archived days.

## [0.1.1] - 2026-11-12

### Changed

- **SMB mounts are configured in one file, `/etc/logs/install.conf`.** The
  first install creates it from the new `install.example.conf` (mode 0600,
  owner root) and never overwrites it. Running the installer again, or
  `sudo logs-install --apply`, writes `/etc/logs/smb-rw.cred` and
  `smb-ro.cred`, replaces the `# logs-archive` lines in `/etc/fstab` and
  remounts. The file is parsed, never sourced: only the known keys are
  accepted, optional surrounding quotes are removed, and unknown keys,
  duplicates and malformed lines stop the run with a message that names the
  line (and never shows a value). A bad file is detected before anything is
  changed. Passwords may contain any character except a line break.
- `install.sh` is installed as `/usr/local/sbin/logs-install`. New option
  `--apply` applies `install.conf` only (no download, no reinstall) and exits
  with 1 if a mount failed.
- `--no-mount` now means "do not touch `install.conf` and the mounts".
  `--non-interactive` still works but does nothing: the installer never asks.
- The release bundle now contains `install.sh` and `install.example.conf`.
- `/etc/fstab` is only backed up when the lines really change.

### Removed

- The interactive mount questions and the `LOGS_SMB_*`, `LOGS_RW_OWNER`,
  `LOGS_RW_MOUNT` and `LOGS_RO_MOUNT` environment variables of the installer.
  Put the values in `/etc/logs/install.conf` instead.

### Fixed

- `install.sh` failed on real systems with `--version vX.Y.Z` and without it:
  `/etc/os-release` overwrote the script's `VERSION` variable, so the download
  URL was built from the distribution version. The installer test now also
  covers the real download path and a tampered download.
- The question "Set up the SMB mounts?" always read an empty answer (a `local`
  variable shadowed the caller's variable). The questions are gone.

### Configuration

New file `/etc/logs/install.conf` with the keys `LOGS_SMB_SHARE`,
`LOGS_SMB_DOMAIN`, `LOGS_SMB_RW_USER`, `LOGS_SMB_RW_PASSWORD`,
`LOGS_SMB_RO_USER`, `LOGS_SMB_RO_PASSWORD`, `LOGS_RW_OWNER` (default
`logs-collector`), `LOGS_RW_MOUNT` (default `/mnt/logs-rw`) and
`LOGS_RO_MOUNT` (default `/mnt/logs-ro`). No collector or web UI variables
changed.

Upgrading from 0.1.0: a first run creates `install.conf`; copy your share,
users and passwords into it and run `sudo logs-install --apply`.

## [0.1.0] - 2026-11-12

First release.

### Added

- Collector playbook `ansible/collect.yml`: exact daily window for journald
  and `docker logs`, offset-tracked extra log files, per-day manifest,
  unreachable hosts recorded without stopping the run, idempotent re-runs,
  optional mail on failure.
- Retention playbook `ansible/retention.yml`: raw days to verified
  `.tar.zst` archives, optional expiry by age and total size, manifests kept.
- Web UI `logs-webui`: statistics from manifests, browse, paged viewer,
  streamed text filter, raw downloads, single-file extraction from archives,
  `/healthz`, optional basic auth. Read-only, no JavaScript.
- `install.sh` for Ubuntu Server 24.04 and 26.04: install, upgrade in place,
  `--uninstall`, `--purge`, optional SMB mounts.
- Helper `helpers/logs-push.sh` and the `rsyslog_receiver` role for machines
  that Ansible cannot reach.
- Release binaries for amd64 and arm64 with `SHA256SUMS`.
- gitleaks and public-repository checks as git hooks and in CI.

### Configuration

Web UI (`/etc/logs/webui.env`): `LOGS_DATA_DIR`, `LOGS_LISTEN`, `LOGS_TITLE`,
`LOGS_BASIC_AUTH_FILE`, `LOGS_INDEX_REFRESH`, `LOGS_FILTER_MAX_RESULTS`,
`LOGS_FILTER_TIMEOUT`, `LOGS_PAGE_BYTES`, `LOGS_ARCHIVE_STREAMS`,
`LOGS_ZSTD_MAX_WINDOW_MB`.

Collector (`/etc/logs/group_vars/all.yml`): `logs_root`, `logs_root_fstypes`,
`logs_targets`, `logs_collect_localhost`, `logs_localhost_name`,
`logs_localhost_become`, `logs_day`, `logs_timezone`, `logs_force`,
`logs_journal`, `logs_journal_format`, `logs_docker`, `logs_extra_files`,
`logs_extra_files_by_host`, `logs_count_levels`, `logs_remote_tmp`,
`logs_remote_state_dir`, `logs_push_hosts`, `logs_syslog_spool`,
`logs_syslog_names`, `logs_syslog_keep_days`, `logs_raw_days`,
`logs_archive_days`, `logs_archive_max_gb`, `logs_zstd_level`,
`logs_zstd_window_log`, `logs_zstd_threads`, `logs_fail_on_host_failure`,
`logs_notify_on_failure`, `logs_smtp_host`, `logs_smtp_port`,
`logs_smtp_security`, `logs_smtp_user`, `logs_smtp_from`, `logs_smtp_to`.
Environment: `LOGS_SMTP_PASSWORD`.

Syslog receiver role: `logs_syslog_spool`, `logs_syslog_udp_port`,
`logs_syslog_tcp_port`, `logs_syslog_listen_address`,
`logs_syslog_allowed_senders`, `logs_syslog_spool_group`,
`logs_syslog_spool_max_age`.

[0.2.1]: https://github.com/Lukas0923xcv/logs/releases/tag/v0.2.1
[0.2.0]: https://github.com/Lukas0923xcv/logs/releases/tag/v0.2.0
[0.1.1]: https://github.com/Lukas0923xcv/logs/releases/tag/v0.1.1
[0.1.0]: https://github.com/Lukas0923xcv/logs/releases/tag/v0.1.0
