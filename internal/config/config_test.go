package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(testState *testing.T, dir, rel, body string) {
	testState.Helper()
	targetPath := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		testState.Fatal(err)
	}
	if err := os.WriteFile(targetPath, []byte(body), 0o644); err != nil {
		testState.Fatal(err)
	}
}

const hostYAML = `
s3: {endpoint: "https://x.r2.cloudflarestorage.com", region: auto}
alert_email_to: alerts@example.com
smtp: {host: smtp.example.com, port: 587}
`

const myappYAML = `
app: myapp
bucket: myapp-backups
secrets_path: /backstash/myapp-prod
postgres: {mode: docker, container: pg, user: myapp, database: myapp}
redis: {mode: docker, container: rd}
files: {mode: docker, container: app, path: /var/lib/myapp/data, label: myapp-uploads}
`

func TestLoadValid(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/myapp-prod.yml", myappYAML)

	cfg, err := Load(dir)
	if err != nil {
		testState.Fatal(err)
	}
	app, err := cfg.Lookup("myapp", "")
	if err != nil {
		testState.Fatal(err)
	}
	if app.Environment != "prod" || app.Postgres.Port != 5432 || app.Redis.Port != 6379 {
		testState.Errorf("defaults not applied: %+v", app)
	}
	if got := cfg.Retention(app); got != 30 {
		testState.Errorf("retention = %d, want 30", got)
	}
	if got := app.Prefix(Redis); got != "myapp/prod/redis/" {
		testState.Errorf("prefix = %q", got)
	}
	if len(app.Kinds()) != 3 {
		testState.Errorf("kinds = %v", app.Kinds())
	}
}

func TestRetentionPrecedence(testState *testing.T) {
	seven, zero := 7, 0
	cfg := &Config{Host: Host{RetentionDays: &seven}}
	if got := cfg.Retention(&App{}); got != 7 {
		testState.Errorf("host retention = %d", got)
	}
	if got := cfg.Retention(&App{RetentionDays: &zero}); got != 0 {
		testState.Errorf("app 0 must win (disables pruning), got %d", got)
	}
}

func TestLoadReportsEveryProblem(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/bad.yml", `
app: Bad App
postgres: {mode: tcp, user: u}
files: {mode: docker, path: relative, label: "a b"}
`)
	_, err := Load(dir)
	if err == nil {
		testState.Fatal("expected errors")
	}
	for _, want := range []string{
		`app "Bad App"`, "bucket is required", "secrets_path is required",
		"postgres.user and postgres.database", "postgres.host is required",
		"files.container is required", "absolute path", `files.label "a b"`,
	} {
		if !strings.Contains(err.Error(), want) {
			testState.Errorf("error missing %q:\n%v", want, err)
		}
	}
}

func TestUnknownKeyRejected(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/a.yml", myappYAML+"retention_dayz: 3\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "retention_dayz") {
		testState.Fatalf("typo should be rejected, got %v", err)
	}
}

func TestDuplicateAppRejected(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/a.yml", myappYAML)
	write(testState, dir, "apps.d/b.yml", myappYAML)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "already defined") {
		testState.Fatalf("duplicate should be rejected, got %v", err)
	}
}

func TestLookupUnknownListsConfigured(testState *testing.T) {
	cfg := &Config{Apps: map[string]*App{"a/prod": {}}}
	if _, err := cfg.Lookup("nope", ""); err == nil || !strings.Contains(err.Error(), "a/prod") {
		testState.Fatalf("got %v", err)
	}
}

func TestParseKindAndKinds(testState *testing.T) {
	parsedKinds, err := ParseKinds("postgres, files")
	if err != nil || len(parsedKinds) != 2 || parsedKinds[0] != Postgres || parsedKinds[1] != Files {
		testState.Fatalf("ParseKinds failed: %v %v", parsedKinds, err)
	}
	if _, err := ParseKinds("invalid"); err == nil {
		testState.Fatal("expected error for invalid kind")
	}
	empty, err := ParseKinds("")
	if err != nil || empty != nil {
		testState.Fatalf("expected nil for empty, got %v %v", empty, err)
	}
	k, err := ParseKind("redis")
	if err != nil || k != Redis || !k.IsValid() {
		testState.Fatalf("ParseKind redis: %v %v", k, err)
	}
}

func TestAppTargetLabel(testState *testing.T) {
	targetApp := &App{
		Postgres: &PostgresTarget{Database: "pgdb"},
		Redis:    &RedisTarget{},
		Files:    &FilesTarget{Label: "upl"},
	}
	if label := targetApp.TargetLabel(Postgres); label != "pgdb" {
		testState.Errorf("postgres label = %q, want pgdb", label)
	}
	if label := targetApp.TargetLabel(Redis); label != "redis" {
		testState.Errorf("redis label = %q, want redis", label)
	}
	if label := targetApp.TargetLabel(Files); label != "upl" {
		testState.Errorf("files label = %q, want upl", label)
	}
}

func TestTCPPortValidation(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/badport.yml", `
app: badport
bucket: bkt
secrets_path: /sec
postgres: {mode: tcp, host: db.internal, port: 99999, user: u, database: d}
`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "port must be between") {
		testState.Fatalf("expected port validation error, got %v", err)
	}
}

func TestSecretsPathLeadingSlashValidation(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/badpath.yml", `
app: badpath
bucket: bkt
secrets_path: relative/path
postgres: {mode: docker, container: pg, user: u, database: d}
`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "secrets_path must start with '/'") {
		testState.Fatalf("expected secrets_path leading slash error, got %v", err)
	}
}

func TestAlarmTopicsAndDefaults(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", `
smtp: {host: smtp.example.com}
topics:
  backup-alerts:
    email: [ops@example.com]
    webhook: ["https://hooks.example.com/x"]
  quiet: {webhook: ["https://hooks.example.com/y"]}
alarm: {topics: [backup-alerts], threshold: 2, state_dir: /tmp/alarms}
`)
	write(testState, dir, "apps.d/myapp-prod.yml", myappYAML)
	write(testState, dir, "apps.d/other-prod.yml", strings.Replace(myappYAML, "app: myapp", "app: other", 1)+"alarm_topics: [quiet]\n")
	write(testState, dir, "apps.d/off-prod.yml", strings.Replace(myappYAML, "app: myapp", "app: off", 1)+"alarm_topics: []\n")
	cfg, err := Load(dir) // smtp without alert_email_to is fine when a topic has email subscribers
	if err != nil {
		testState.Fatal(err)
	}
	if got := cfg.AlarmTopics(cfg.Apps["myapp/prod"]); len(got) != 1 || got[0] != "backup-alerts" {
		testState.Errorf("host topics = %v", got)
	}
	if got := cfg.AlarmTopics(cfg.Apps["other/prod"]); len(got) != 1 || got[0] != "quiet" {
		testState.Errorf("app override = %v", got)
	}
	if got := cfg.AlarmTopics(cfg.Apps["off/prod"]); len(got) != 0 {
		testState.Errorf("empty list should turn the alarm off, got %v", got)
	}
	if cfg.Host.AlarmThreshold() != 2 || cfg.Host.AlarmStateDir() != "/tmp/alarms" {
		testState.Errorf("threshold %d dir %s", cfg.Host.AlarmThreshold(), cfg.Host.AlarmStateDir())
	}
	if (Host{}).AlarmThreshold() != 1 || !strings.HasSuffix((Host{}).AlarmStateDir(), filepath.Join("backstash", "alarms")) {
		testState.Errorf("defaults wrong")
	}
}

func TestTopicProblemsAreReported(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", `
topics:
  Bad_Name: {webhook: ["https://x"]}
  empty: {}
  mail: {email: ["not-an-address", "a@b.com, c@d.com"]}
  hooks: {webhook: ["ftp://x"]}
alarm: {topics: [missing], threshold: -1}
`)
	write(testState, dir, "apps.d/a.yml", myappYAML+"alarm_topics: [nope]\n")
	_, err := Load(dir)
	if err == nil {
		testState.Fatal("expected errors")
	}
	for _, want := range []string{
		`topic "Bad_Name"`, "topics.empty has no subscribers", "topics.mail has email subscribers but smtp.host is not set",
		`topics.mail.email "not-an-address"`, `topics.mail.email "a@b.com, c@d.com"`,
		"topics.hooks.webhook must start with", "alarm.threshold must be >= 1", `alarm.topics: no topic "missing"`,
		`alarm_topics: no topic "nope"`,
	} {
		if !strings.Contains(err.Error(), want) {
			testState.Errorf("error missing %q:\n%v", want, err)
		}
	}
}

func TestPostgresKubernetesModeNeedsNamespaceAndPod(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/k8s-prod.yml", `
app: k8s
bucket: bkt
secrets_path: /backstash/k8s
postgres: {mode: kubernetes, namespace: first-app, user: u, database: d}
`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "postgres.namespace and postgres.pod are required") {
		testState.Fatalf("expected namespace/pod error, got %v", err)
	}
	write(testState, dir, "apps.d/k8s-prod.yml", `
app: k8s
bucket: bkt
secrets_path: /backstash/k8s
postgres: {mode: kubernetes, namespace: first-app, pod: postgres-0, user: u, database: d}
`)
	if _, err := Load(dir); err != nil {
		testState.Fatal(err)
	}
}

func TestKubernetesModeIsPostgresOnly(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/k8s-prod.yml", `
app: k8s
bucket: bkt
secrets_path: /backstash/k8s
redis: {mode: kubernetes, container: r}
`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "redis.mode must be docker or tcp") {
		testState.Fatalf("expected redis mode error, got %v", err)
	}
}

func TestLoadFromEnvOnly(testState *testing.T) {
	testState.Setenv(EnvHostConfig, hostYAML)
	testState.Setenv(EnvAppConfig, myappYAML)
	cfg, err := Load(testState.TempDir()) // no files at all
	if err != nil {
		testState.Fatal(err)
	}
	app, err := cfg.Lookup("myapp", "")
	if err != nil || app.File != "$"+EnvAppConfig || app.Postgres.Port != 5432 {
		testState.Fatalf("app=%+v err=%v", app, err)
	}
	if cfg.Host.S3.Region != "auto" {
		testState.Errorf("host config not read from the environment: %+v", cfg.Host)
	}
}

func TestEnvAppAddsToFilesAndRejectsDuplicates(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/myapp-prod.yml", myappYAML)
	testState.Setenv(EnvAppConfig, strings.Replace(myappYAML, "app: myapp", "app: other", 1))
	cfg, err := Load(dir)
	if err != nil || len(cfg.Apps) != 2 {
		testState.Fatalf("apps=%d err=%v", len(cfg.Apps), err)
	}
	testState.Setenv(EnvAppConfig, myappYAML)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "already defined") {
		testState.Errorf("want duplicate error, got %v", err)
	}
}

func TestEnvConfigIsStrict(testState *testing.T) {
	testState.Setenv(EnvHostConfig, hostYAML)
	testState.Setenv(EnvAppConfig, myappYAML+"typo_key: 1\n")
	if _, err := Load(testState.TempDir()); err == nil || !strings.Contains(err.Error(), "typo_key") || !strings.Contains(err.Error(), EnvAppConfig) {
		testState.Errorf("got %v", err)
	}
}

func TestSecretsProvidersAndPaths(testState *testing.T) {
	const app = `
app: a
bucket: b
%s
postgres: {mode: docker, container: pg, user: u, database: d}
`
	for _, tc := range []struct{ name, host, path, wantErr string }{
		{"env needs no path", "secrets_provider: env", "", ""},
		{"kubernetes ns/name", "secrets_provider: kubernetes", "secrets_path: ns/backup", ""},
		{"kubernetes bare name", "secrets_provider: kubernetes", "secrets_path: backup", ""},
		{"kubernetes rejects slash path", "secrets_provider: kubernetes", "secrets_path: /backstash/x", "namespace>/<secret>"},
		{"kubernetes needs a path", "secrets_provider: kubernetes", "", "secrets_path is required"},
		{"aws still needs a slash", "secrets_provider: aws", "secrets_path: x", "must start with '/'"},
		{"unknown provider", "secrets_provider: vault", "", "must be infisical, aws, env or kubernetes"},
	} {
		dir := testState.TempDir()
		write(testState, dir, "config.yml", tc.host+"\n")
		write(testState, dir, "apps.d/a.yml", strings.Replace(app, "%s", tc.path, 1))
		_, err := Load(dir)
		if (tc.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			testState.Errorf("%s: err=%v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestLabelPrefixRetentionAndValidation(testState *testing.T) {
	dir := testState.TempDir()
	write(testState, dir, "config.yml", hostYAML)
	write(testState, dir, "apps.d/a.yml", myappYAML+"labels:\n  predeploy: {retention_days: 7}\n  Bad_Name: {}\n")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), `label "Bad_Name"`) {
		testState.Fatalf("got %v", err)
	}
	write(testState, dir, "apps.d/a.yml", myappYAML+"labels:\n  predeploy: {retention_days: 7}\n")
	cfg, err := Load(dir)
	if err != nil {
		testState.Fatal(err)
	}
	app, _ := cfg.Lookup("myapp", "")
	if got := app.PrefixLabel(Postgres, "predeploy"); got != "myapp/prod/postgres-predeploy/" {
		testState.Errorf("prefix %q", got)
	}
	if app.Prefix(Postgres) != "myapp/prod/postgres/" || cfg.RetentionFor(app, "predeploy") != 7 || cfg.RetentionFor(app, "") != DefaultRetentionDays || cfg.RetentionFor(app, "other") != DefaultRetentionDays {
		testState.Error("default folder and retention must not change")
	}
}
