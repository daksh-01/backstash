# Alerts

Every run (except a cancelled or mistyped restore) posts **one** Slack card. A run where anything
failed also sends an email with the run log attached. Both are best effort: they can never make a
good backup fail.

## Slack card

```
| Backup Successful
|
| Application   Environment   Host
| myapp       prod          server-1
|
| Size          Duration      Old backups removed   Completed
| 85.2 MB       1m 15s        2                     November 23, 2026, 07:01:20 UTC
|
| ✅ postgres: myapp-20261123-020005.dump (84.2 MB)
| ✅ redis: redis-20261123-020030.rdb (1.0 MB)
```

A failed run says `Backup Failed`, drops Size, and shows `❌ <kind>: <error>` for each failed target
while still listing the targets that worked. Error text is escaped, so a message containing
`<!channel>` cannot ping anyone.

## Failure email

To `alert_email_to`, plain text, with `run.log` attached (everything logged during that run).

```
Subject: [backstash] backup FAILED: myapp/prod (redis)

Backup failed for myapp (prod) on server-1 after 1m 15s.

[postgres] ok: myapp-20261123-020005.dump (84.2 MB)
[redis] FAILED: redis-cli failed (exit 1): NOAUTH Authentication required.

The full run log is attached as run.log.
```

## Backup alarm

The Slack card and failure email fire on every run. The alarm is quieter: it works like a CloudWatch
alarm on an SNS topic and only speaks when the state **changes**. Each app has one alarm, named
`<app>-<env>-backup`:

| State | When |
|---|---|
| `INSUFFICIENT_DATA` | No backup recorded yet, or fewer failures than the threshold since the first run |
| `ALARM` | The last `alarm.threshold` backups all failed (including startup failures such as secrets being down) |
| `OK` | The latest backup succeeded |

Subscribers hear about `-> ALARM` and `ALARM -> OK`. A run that fails while already in `ALARM` sends
nothing more, so a broken nightly job does not mail you every night. Only `backup` runs move the alarm;
restore, prune and verify do not. State lives in `alarm.state_dir`, one JSON file per alarm;
`backstash alarms` prints it.

```yaml
# config.yml
smtp: {host: smtp.example.com}
topics:
  backup-alerts:
    email: [ops@example.com, oncall@example.com]
    webhook: ["https://hooks.example.com/backstash"]
    unsubscribe_url: https://example.com/unsubscribe   # optional
alarm:
  topics: [backup-alerts]
  threshold: 2          # two failed backups in a row
```

### Alarm email

One per email subscriber, so the unsubscribe line names only that address:

```
Subject: ALARM: "myapp-prod-backup" on server-1

You are receiving this email because your backstash alarm "myapp-prod-backup" on host "server-1"
has entered the ALARM state, because "Threshold Crossed: 2 datapoints [failed (02/12/26 02:00:05),
failed (01/12/26 02:00:04)] were failed backups, reaching the threshold (2 consecutive failed
backups)." at "Wednesday 02 December, 2026 02:00:05 UTC".

Alarm Details:
- Name:                       myapp-prod-backup
- Application:                myapp
- Environment:                prod
- State Change:               OK -> ALARM
- Reason for State Change:    Threshold Crossed: 2 datapoints [...]
- Timestamp:                  Wednesday 02 December, 2026 02:00:05 UTC
- Host:                       server-1

Threshold:
- The alarm is in the ALARM state when a backup fails for at least 2 of the last 2 run(s).
- It returns to OK on the next successful backup.

Monitored Run:
- Action:                     Backup
- Duration:                   1m 15s
- postgres:                   ok: myapp-20261202-020005.dump (84.2 MB)
- redis:                      FAILED: redis-cli failed (exit 1): NOAUTH Authentication required.

State Change Actions:
- OK: [backup-alerts]
- ALARM: [backup-alerts]
- INSUFFICIENT_DATA:

--
If you wish to stop receiving notifications from this topic, remove ops@example.com from
topics.backup-alerts.email in config.yml on server-1.
```

With `unsubscribe_url` set, the footer links `<unsubscribe_url>?endpoint=<address>&topic=<name>` instead
and the email carries a matching `List-Unsubscribe` header. backstash does not host that page: point it
at whatever handles your list (a form, a ticket queue), and remove the address from `config.yml`.

### Webhook

Each webhook gets a JSON POST shaped like an SNS notification carrying a CloudWatch alarm. A 5xx or
429 is retried twice; a 4xx is not. Error logs name only the webhook's host, never its path or query.

```json
{
  "Type": "Notification",
  "TopicName": "backup-alerts",
  "Subject": "ALARM: \"myapp-prod-backup\" on server-1",
  "Message": "myapp-prod-backup entered ALARM: Threshold Crossed: ...",
  "Timestamp": "2026-12-02T02:00:05Z",
  "AlarmName": "myapp-prod-backup",
  "NewStateValue": "ALARM",
  "OldStateValue": "OK",
  "NewStateReason": "Threshold Crossed: ...",
  "App": "myapp", "Environment": "prod", "Host": "server-1",
  "Threshold": 2,
  "FailedTargets": ["redis"],
  "StateChangeTopics": ["backup-alerts"]
}
```

Like every other alert, a failed alarm notification is logged and never fails the backup. One
subscriber failing does not stop the others.

## Create the Slack app

You need a bot with the `chat:write` scope. Create the app from this manifest:

```yaml
display_information:
  name: Backup Alerts
  description: Posts database backup and restore results.
features:
  bot_user:
    display_name: Backup Alerts
    always_online: false
oauth_config:
  scopes:
    bot:
      - chat:write
settings:
  org_deploy_enabled: false
  socket_mode_enabled: false
  token_rotation_enabled: false
```

1. Go to <https://api.slack.com/apps>, choose **Create New App**, then **From a manifest**, pick the
   workspace and paste the YAML.
2. Open **Install App**, install it, and put the **Bot User OAuth Token** (`xoxb-...`) in Infisical as
   `SLACK_BOT_TOKEN` (in `/backstash/shared`).
3. In the alerts channel run `/invite @Backup Alerts`. Without this, posting fails with `not_in_channel`.
4. Put the channel id (or name) in `config.yml` under `slack.channel`.

Treat the token as a secret. If it leaks, reinstall the app and update the Infisical secret.
