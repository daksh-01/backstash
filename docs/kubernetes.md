# Kubernetes and Argo CD

Run backstash inside the cluster, for example as an Argo CD **PreSync** hook that backs up Postgres before
database migrations. Everything below uses one example: app `resume-builder`, Postgres in pod `postgres-0` of
namespace `resume-builder`.

How a sync goes:

1. Argo CD starts the PreSync Job (the image below).
2. `backup --require-fresh 10m` succeeds if a cron backup is newer than 10 minutes, and the Job ends.
3. Otherwise `backup --label predeploy --wait --check` waits for the Postgres pod, dumps through `kubectl exec`,
   proves the dump is readable, and uploads it.
4. If the Job fails, Argo CD does not apply the sync, so migrations never run without a backup.

## The image

`ghcr.io/daksh-01/backstash:<tag>-pg<N>` holds `backstash`, `kubectl`, `pg_dump` and `pg_restore`. Pick the
tag whose `pg<N>` is the **major version of your Postgres server**: a newer `pg_dump` writes dumps an older
server cannot restore. Majors 15, 16 and 17 are built from every release; the newest also carries the bare
`<tag>` (pre-releases have only the `-pg<N>` tags). Pin an exact version, never a moving tag:

```yaml
image: ghcr.io/daksh-01/backstash:v0.4.0-pg16
```

Build one yourself with `make image PG_MAJOR=16`. The image runs as user `10001` and stores nothing it
needs to keep.

## Config from environment variables

Give the pod config without writing files, from a ConfigMap:

| Variable                 | Holds                                                                                |
| ------------------------ | ------------------------------------------------------------------------------------ |
| `BACKSTASH_HOST_CONFIG`  | The `config.yml` document. When set, `config.yml` is not read                        |
| `BACKSTASH_APP_CONFIG`   | One app document, added to any files in `apps.d/`. Errors name the variable          |

Both are strict, like the files: an unknown key is an error. A ConfigMap mounted as a normal config
directory (`BACKSTASH_CONFIG_DIR`, with `config.yml` and `apps.d/`) works too.

```yaml
apiVersion: v1
kind: ConfigMap
metadata: { name: backstash, namespace: resume-builder }
data:
  host.yml: |
    secrets_provider: kubernetes
    s3: { endpoint: "https://<account-id>.r2.cloudflarestorage.com", region: auto }
    staging_dir: /staging
  app.yml: |
    app: resume-builder
    environment: prod
    bucket: resume-builder-backups
    secrets_path: resume-builder/backstash   # <namespace>/<Secret name>
    retention_days: 30
    check_backups: true                      # pg_restore --list on every dump
    labels:
      predeploy: { retention_days: 7 }       # pre-deploy backups age out sooner
    postgres:
      mode: kubernetes
      namespace: resume-builder
      pod: postgres-0
      container: postgres                    # optional
      user: resume
      database: resume
```

## Secrets without a cloud credential

`secrets_provider: kubernetes` reads a Kubernetes Secret through the API with the pod's ServiceAccount.
`secrets_path` is `<namespace>/<name>` (or just `<name>` for the pod's own namespace); `shared_secrets_path`
is optional and has no default. The Secret holds the usual keys:

```sh
kubectl -n resume-builder create secret generic backstash \
  --from-literal=S3_ACCESS_KEY_ID=... --from-literal=S3_SECRET_ACCESS_KEY=... \
  --from-literal=POSTGRES_PASSWORD=...
```

If you would rather not give the ServiceAccount `get` on a Secret, use `secrets_provider: env` and mount the
same Secret with `envFrom`: every variable of the process is then a candidate and `secrets_path` is ignored.
Neither provider uses the secrets cache (there is no stable credential to seal it with).

## RBAC

kubernetes mode needs no kubeconfig: leave `kubeconfig` out and `kubectl` uses the pod's ServiceAccount.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata: { name: backstash, namespace: resume-builder }
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: { name: backstash, namespace: resume-builder }
rules:
  - apiGroups: [""]
    resources: [pods]            # kubectl wait, and `validate` checking the pod
    verbs: [get, list, watch]
  - apiGroups: [""]
    resources: [pods/exec]       # pg_dump and pg_restore run inside the pod
    verbs: [create]
  - apiGroups: [""]
    resources: [secrets]         # only with secrets_provider: kubernetes
    resourceNames: [backstash]
    verbs: [get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: { name: backstash, namespace: resume-builder }
roleRef: { apiGroup: rbac.authorization.k8s.io, kind: Role, name: backstash }
subjects:
  - { kind: ServiceAccount, name: backstash, namespace: resume-builder }
```

`pods/exec` lets this ServiceAccount run commands in every pod of the namespace. Keep it in its own
ServiceAccount and namespace-scoped Role, as above.

## The PreSync Job

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: backstash-presync
  namespace: resume-builder
  annotations:
    argocd.argoproj.io/hook: PreSync
    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation
spec:
  backoffLimit: 0                       # a failed backup must stop the sync, not be retried quietly
  activeDeadlineSeconds: 1800
  template:
    spec:
      serviceAccountName: backstash
      restartPolicy: Never
      containers:
        - name: backup
          image: ghcr.io/daksh-01/backstash:v0.4.0-pg16
          command: ["sh", "-c"]
          args:
            - >-
              backstash backup resume-builder --require-fresh 10m ||
              backstash backup resume-builder --label predeploy --wait --check
          env:
            - { name: HOME, value: /tmp }
            - name: BACKSTASH_HOST_CONFIG
              valueFrom: { configMapKeyRef: { name: backstash, key: host.yml } }
            - name: BACKSTASH_APP_CONFIG
              valueFrom: { configMapKeyRef: { name: backstash, key: app.yml } }
          volumeMounts:
            - { name: staging, mountPath: /staging }
      volumes:
        - name: staging
          emptyDir: { sizeLimit: 10Gi }   # holds the dump until it is uploaded
```

- `--require-fresh 10m` takes no backup and sends no alert: it exits `1` unless **every** configured target has
  a stored backup newer than 10 minutes in the same label set. With no `--label` that is the set your cron job
  writes to, so a recent cron backup is reused. The `||` then falls back to a real backup.
- `--label predeploy` keeps these backups in their own folder (`resume-builder/prod/postgres-predeploy/`) with
  the retention under `labels.predeploy`, so they never mix with the cron ones. To restore from one:
  `backstash restore resume-builder postgres --label predeploy`.
- `--wait` runs `kubectl wait --for=condition=Ready` first (up to `--wait-timeout`, default 5m) and keeps
  retrying while the pod does not exist yet.
- Pod-local alarm state does not survive an ephemeral Job, so leave `alarm.topics` unset here and alert on the
  Job failing (Argo CD notifications) or on the cron job's alarm instead.

**First sync of a new cluster.** If the Postgres pod is part of the same Argo CD application, it does not
exist yet when PreSync runs, and `--wait` would time out and block the sync. Put Postgres in a separate
application or an earlier sync wave, or skip the hook on the first install: there is nothing to back up yet.

## How the password reaches Postgres

`kubectl exec` puts command-line arguments, including `env NAME=value`, where `ps` can show them. backstash
therefore never passes the password that way. When the Secret has `POSTGRES_PASSWORD` (or the key named by
`password_secret`), it is written as the first line of the exec's **stdin**, and a small `sh` wrapper in the
pod reads it into `PGPASSWORD` and `exec`s `pg_dump` / `pg_restore`:

```sh
sh -c 'IFS= read -r PGPASSWORD; export PGPASSWORD; exec "$@"' sh pg_dump -U resume -Fc resume
```

This needs `sh` in the Postgres container (the official image has it) and a password without line breaks.
If you set no password secret, nothing is sent and the pod's **local socket must trust** its own connections,
which is the default in the official Postgres image. Use a password if your image requires one for the socket.
