# Configuration

Non-secret settings live in YAML. Secrets live in AWS Secrets Manager (or Infisical) and are fetched on every run. Unknown
YAML keys are an error, and every problem in a file is reported at once.

## Environment variables

`BACKSTASH_HOST_CONFIG` and `BACKSTASH_APP_CONFIG` hold the `config.yml` and one app document inline, for pods
that take config from a ConfigMap. See [Kubernetes](kubernetes.md).

## Example

```
~/.config/backstash/
  config.yml               host-wide defaults: S3 endpoint, Slack channel, SMTP host, alert email
  identity.env             provider credentials, if no role is used (the only secret on disk, 0600)
  apps.d/myapp-prod.yml  one file per app and environment
```

```yaml
# apps.d/myapp-prod.yml
app: myapp
bucket: myapp-backups
secrets_path: /backstash/myapp-prod
retention_days: 30
postgres: {mode: docker, container: myapp-prod-postgres-1, user: myapp, database: myapp}
redis:    {mode: docker, container: myapp-prod-redis-1}
files:    {mode: docker, container: myapp-prod-myapp-1, path: /var/lib/myapp/data, label: myapp-uploads}
```

## `config.yml` (host-wide defaults)

| Key | Default | Meaning |
|---|---|---|
| `s3.endpoint` | AWS S3 | R2: `https://<account-id>.r2.cloudflarestorage.com` |
| `s3.region` | `auto` | Use a real region such as `us-east-1` for AWS S3 |
| `slack.channel` | | Channel id (`C0123456789`, survives renames) or name |
| `smtp.host` / `smtp.port` | / `587` | Port 465 uses implicit TLS |
| `smtp.tls` | `true` | STARTTLS on any port other than 465 |
| `smtp.from` | `SMTP_USER` | Must be an address your provider lets you send as |
| `alert_email_to` | | Who gets failure emails. Required if `smtp.host` is set, unless a topic has email subscribers |
| `retention_days` | `30` | Host default. `0` turns pruning off |
| `shared_secrets_path` | `/backstash/shared` | Secret (AWS) or folder (Infisical) every app reads first |
| `staging_dir` | `~/.local/state/backstash/staging` | Private (0700) local folder backups are written to before upload |
| `secrets_provider` | `infisical` | `aws` (Secrets Manager), `infisical`, `env` (the process environment) or `kubernetes` (a Secret read with the pod's ServiceAccount). See [Kubernetes](kubernetes.md) |
| `check_backups` | `false` | Prove every dump is readable right after it is taken (`pg_restore --list`, RDB header, archive read). A dump that fails is not uploaded. Overridable per app |
| `heartbeat_url` | | Dead-man's-switch URL pinged after every backup; `/fail` is appended on failure. Overridable per app |
| `age_recipient` | | [age](https://age-encryption.org) public key (`age1...`). Encrypts every backup before upload. Overridable per app |
| `metrics_dir` | | Writes Prometheus textfile metrics here (node_exporter textfile collector) |
| `secrets_cache_days` | `0` (off) | If the secrets provider is down, reuse the last good secrets up to this many days old |
| `max_prune` | `10` | Most backups one prune may delete before it refuses. `0` = no limit |
| `topics.<name>.email` | | Email subscribers of a topic; each gets its own copy. Needs `smtp` |
| `topics.<name>.webhook` | | Webhook subscribers; each gets a JSON POST |
| `alarm.topics` | | Topics told when the backup alarm changes state. Unset = no alarm. See [Alerts](alerts.md#backup-alarm) |
| `alarm.threshold` | `1` | Consecutive failed backups that put the alarm in `ALARM` |
| `alarm.state_dir` | `~/.local/state/backstash/alarms` | Private folder holding each alarm's state |

## `apps.d/<app>-<env>.yml`

| Key | Required | Meaning |
|---|---|---|
| `app` | yes | Lowercase letters, digits, dashes. Part of the storage path |
| `environment` | no (`prod`) | Same rules. Selected with `--env` |
| `bucket` | yes | One bucket per app |
| `secrets_path` | yes | Secret (AWS) or folder (Infisical) for this app. Wins over the shared one |
| `retention_days` | no | Overrides the host value. `0` disables pruning for this app |
| `slack_channel` | no | Overrides the host channel |
| `heartbeat_url`, `age_recipient`, `check_backups` | no | Override the host values |
| `labels.<name>.retention_days` | no | Retention for backups taken with `--label <name>` (e.g. `predeploy`), which live in their own folder `<kind>-<name>/`. Falls back to `retention_days` |
| `alarm_topics` | no | Overrides `alarm.topics` for this app. `[]` turns the alarm off for it |

### `postgres`

| Key | Meaning |
|---|---|
| `mode` | `docker` runs `pg_dump` inside the container (no host client or published port needed). `tcp` runs the host's `pg_dump` against `host:port`, for host-local or remote servers; its major version must **match the server's** (a newer client writes dumps an older server cannot restore). Docker mode always matches, because it uses the container's own tools. `kubernetes` runs `kubectl exec` into the pod and uses the pod's own `pg_dump`, so it matches too, and needs only `kubectl` on the host. If a password secret exists it is sent over stdin to a small `sh` wrapper in the pod (never in argv, so `ps` never shows it); without one the pod's local socket must trust connections, as the official Postgres image does. The pod needs `sh`. Kubernetes mode is for Postgres only |
| `container` | Container name (docker mode); in kubernetes mode, the optional container inside the pod |
| `namespace`, `pod` | Required in kubernetes mode |
| `kubeconfig` | Kubernetes mode, optional: passed to `kubectl --kubeconfig`. Leave it out inside a pod: kubectl then uses the pod's ServiceAccount |
| `host`, `port` | tcp mode; port defaults to `5432` |
| `user`, `database` | Required |
| `password_secret` | Secret holding the password, default `POSTGRES_PASSWORD`. Required in tcp mode, optional in docker mode, optional in kubernetes mode (sent over stdin when set; otherwise the socket inside the official image must trust local connections) |

### `redis`

| Key | Meaning |
|---|---|
| `mode`, `container`, `host`, `port` | As above; port defaults to `6379`. tcp mode needs `redis-cli` on the host |
| `password_secret` | Default `REDIS_PASSWORD`. Optional |

A snapshot is taken with `redis-cli --rdb`, which does not touch the server's own data directory.

### `files`

| Key | Meaning |
|---|---|
| `mode` | `docker` (tar inside a running container, which needs `tar` in the image) or `path` (a folder on this host) |
| `container` | Docker mode |
| `path` | Absolute folder to archive |
| `label` | Archive name prefix, default `files`. Letters, digits, `_ . -` |

## Secrets

Set `secrets_provider` in `config.yml`: `aws` (AWS Secrets Manager, see [Secrets](secrets.md)) or `infisical`
(the default when the key is unset). Read from `shared_secrets_path` and then the app's `secrets_path`; the app's value wins on a clash.

| Secret | Used for |
|---|---|
| `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY` | The bucket. Needs read, write and delete |
| `POSTGRES_PASSWORD`, `REDIS_PASSWORD` | Database passwords (names overridable per target) |
| `SLACK_BOT_TOKEN` | Bot User OAuth Token (`xoxb-...`). Slack is skipped without it |
| `SMTP_USER`, `SMTP_PASSWORD` | Failure email login |

With Infisical, the identity comes from `INFISICAL_UNIVERSAL_AUTH_CLIENT_ID`, `INFISICAL_UNIVERSAL_AUTH_CLIENT_SECRET`
and `INFISICAL_PROJECT_ID` (optionally `INFISICAL_URL`, `INFISICAL_ENV`, default `prod`). If they are
not in the environment they are read from `<config-dir>/identity.env`. Give this identity **read-only
access to `/backstash/**` and nothing else**.

Optional secret `BACKUP_AGE_IDENTITY` (the `AGE-SECRET-KEY-1...` private key) is needed only to restore or
verify encrypted backups. Keep it out of the shared folder the backup identity reads if you want a stolen host
to be unable to decrypt old backups: put it in a folder only operators can read, or pass it for the restore only.

### AWS Secrets Manager

Set `secrets_provider: aws` in `config.yml`. `shared_secrets_path` and each app's `secrets_path` are then
Secrets Manager secret names (e.g. `/backstash/shared`), each a key/value secret whose JSON holds the
names in the table above. `AWS_REGION` is required. Credentials are either `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY` (optionally `AWS_SESSION_TOKEN`) from the environment or `identity.env`, or, if you set
neither, the AWS default chain (instance or task role, SSO, `~/.aws`). `AWS_ENDPOINT_URL` is optional. Grant it
`secretsmanager:GetSecretValue` on `/backstash/*` only. The secrets cache is unavailable with role credentials.

## Bucket layout

```
<bucket>/<app>/<env>/postgres/<database>-YYYYmmdd-HHMMSS.dump
<bucket>/<app>/<env>/redis/redis-YYYYmmdd-HHMMSS.rdb
<bucket>/<app>/<env>/files/<label>-YYYYmmdd-HHMMSS.tar.gz
<bucket>/<app>/<env>/postgres-predeploy/<database>-YYYYmmdd-HHMMSS.dump   (backup --label predeploy)
```

Retention only ever looks inside one `<app>/<env>/<kind>/` folder.
