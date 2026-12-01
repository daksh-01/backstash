# Usage

```sh
backstash --config-dir ~/.config/backstash validate myapp   # checks everything, writes nothing
backstash backup myapp                                     # all configured targets
backstash backup myapp --only postgres --keep
backstash list myapp
backstash restore myapp postgres                           # pick from a list, type the DB name
backstash restore myapp postgres myapp-20261122-020000.dump --yes
backstash prune myapp
```

| Command | What it does |
|---|---|
| `backup <app> [--env prod] [--only a,b] [--keep]` | Dump, upload, prune each target. Exit 1 if any failed. |
| `restore <app> <postgres\|redis\|files> [NAME] [--yes]` | Download and restore. Redis prints manual steps instead of overwriting. |
| `list <app>` | Stored backups per target, newest first. |
| `prune <app> [--dry-run] [--force]` | Apply retention without taking a backup. `--dry-run` lists what would go and deletes nothing. A prune that would delete more than `max_prune` backups refuses unless `--force`. |
| `verify <app>` | Download the newest backup of each target and prove it is readable. Alerts on failure. |
| `validate [app]` | Config, secrets, installed tools, running containers, bucket access. |
| `alarms` | Backup alarm of every app: state (`OK`, `ALARM`, `INSUFFICIENT_DATA`), since when, last run, topics. Reads local state only. |
| `version` | Print the version. |

`--env` defaults to `prod`. `--config-dir` defaults to `$BACKSTASH_CONFIG_DIR`, else `~/.config/backstash`.
Flags can go before or after the positional arguments. Exit codes: `0` success, `1` a target or
setup step failed, `2` bad arguments.

See [Operations](operations.md) for restoring safely and [Configuration](configuration.md) for the files
the commands read.
