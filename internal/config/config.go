// Package config loads and validates the non-secret configuration: a host-wide
// config.yml plus one apps.d/<app>-<env>.yml per deployed app.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"backstash/internal/encrypt"
)

const (
	DefaultEnvironment   = "prod"
	DefaultRetentionDays = 30
)

// DefaultDir is where config lives when --config-dir is not given: BACKSTASH_CONFIG_DIR, else
// ~/.config/backstash. Playbooks run without root, so /etc is not an option.
func DefaultDir() string {
	if dir := os.Getenv("BACKSTASH_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".config", "backstash")
}

// Staging is the private local folder backups are written to before upload.
func (host Host) Staging() string {
	if host.StagingDir != "" {
		return host.StagingDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return filepath.Join(home, ".local", "state", "backstash", "staging")
}

// Kind is one thing we can back up.
type Kind string

const (
	Postgres Kind = "postgres"
	Redis    Kind = "redis"
	Files    Kind = "files"
)

// AllKinds is the order targets run in.
var AllKinds = []Kind{Postgres, Redis, Files}

// IsValid reports whether kind is one of Postgres, Redis, or Files.
func (kind Kind) IsValid() bool {
	return slices.Contains(AllKinds, kind)
}

// Extension is the file suffix of a backup of this kind.
func (kind Kind) Extension() string {
	switch kind {
	case Postgres:
		return ".dump"
	case Redis:
		return ".rdb"
	default:
		return ".tar.gz"
	}
}

// ParseKind validates and converts a string into a typed Kind.
func ParseKind(rawKind string) (Kind, error) {
	kind := Kind(strings.TrimSpace(rawKind))
	if !kind.IsValid() {
		return "", fmt.Errorf("unknown target %q (use postgres, redis, files)", rawKind)
	}
	return kind, nil
}

// ParseKinds parses a comma-separated list of target kinds.
// An empty input returns (nil, nil), meaning all targets.
func ParseKinds(rawKinds string) ([]Kind, error) {
	if rawKinds == "" {
		return nil, nil
	}
	var out []Kind
	for _, part := range strings.Split(rawKinds, ",") {
		kind, err := ParseKind(part)
		if err != nil {
			return nil, err
		}
		out = append(out, kind)
	}
	return out, nil
}

// Mode is how a target is reached.
type Mode string

const (
	ModeDocker     Mode = "docker"     // exec inside a running container
	ModeTCP        Mode = "tcp"        // host or remote server over the network
	ModeKubernetes Mode = "kubernetes" // exec inside a Kubernetes pod (postgres only)
	ModePath       Mode = "path"       // a directory on this host (files only)
)

var (
	slugRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	labelRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// Host is /etc/backstash/config.yml: defaults shared by every app on the machine.
type Host struct {
	S3                S3     `yaml:"s3"`
	Slack             Slack  `yaml:"slack"`
	SMTP              SMTP   `yaml:"smtp"`
	AlertEmailTo      string `yaml:"alert_email_to"`
	RetentionDays     *int   `yaml:"retention_days"`
	SharedSecretsPath string `yaml:"shared_secrets_path"`
	SecretsProvider   string `yaml:"secrets_provider"` // infisical (default), aws, env or kubernetes
	StagingDir        string `yaml:"staging_dir"`
	HeartbeatURL      string `yaml:"heartbeat_url"`      // pinged after each backup; "/fail" is appended on failure
	AgeRecipient      string `yaml:"age_recipient"`      // age public key: encrypt every backup before upload
	MetricsDir        string `yaml:"metrics_dir"`        // write Prometheus textfile metrics here
	SecretsCacheDays  int    `yaml:"secrets_cache_days"` // reuse last-good secrets for this long if the provider is down; 0 = off
	MaxPrune          *int   `yaml:"max_prune"`          // most backups one prune may delete (default 10, 0 = no limit)
	CheckBackups      *bool  `yaml:"check_backups"`      // prove every dump is readable right after it is taken

	Topics map[string]Topic `yaml:"topics"` // named subscriber lists for alarm notifications
	Alarm  Alarm            `yaml:"alarm"`
}

// Secrets providers.
const (
	ProviderInfisical  = "infisical"  // the default
	ProviderAWS        = "aws"        // AWS Secrets Manager
	ProviderEnv        = "env"        // the process environment (a pod's envFrom)
	ProviderKubernetes = "kubernetes" // a Kubernetes Secret, read with the pod's ServiceAccount
)

// Provider is the effective secrets provider.
func (host Host) Provider() string { return cmp.Or(host.SecretsProvider, ProviderInfisical) }

var kubeSecretRe = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*/)?[a-z0-9][a-z0-9.-]*$`)

// checkSecretsPath checks a secrets path for the shape the provider expects.
func checkSecretsPath(probs *problems, key, path, provider string) {
	switch provider {
	case ProviderKubernetes:
		if !kubeSecretRe.MatchString(path) {
			probs.addf("%s must be <namespace>/<secret> or <secret> for the kubernetes provider (got %q)", key, path)
		}
	case ProviderEnv: // ignored: every variable of the process is read
	default:
		if !strings.HasPrefix(path, "/") {
			probs.addf("%s must start with '/' (got %q)", key, path)
		}
	}
}

// Topic is a named list of subscribers, like an SNS topic: every subscriber hears every message.
type Topic struct {
	Email   []string `yaml:"email"`   // one email per address (needs smtp)
	Webhook []string `yaml:"webhook"` // JSON POST per URL
}

// Alarm is the backup-failure alarm: ALARM after Threshold consecutive failed backups, OK on the
// next success. Topics are notified on both transitions.
type Alarm struct {
	Topics    []string `yaml:"topics"`
	Threshold int      `yaml:"threshold"` // consecutive failed backups that raise the alarm (default 1)
	StateDir  string   `yaml:"state_dir"` // default ~/.local/state/backstash/alarms
}

type S3 struct {
	Endpoint string `yaml:"endpoint"`
	Region   string `yaml:"region"`
}

type Slack struct {
	Channel string `yaml:"channel"`
}

type SMTP struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	TLS  *bool  `yaml:"tls"`
	From string `yaml:"from"`
}

// App is one apps.d file: one application in one environment.
type App struct {
	Name          string   `yaml:"app"`
	Environment   string   `yaml:"environment"`
	Bucket        string   `yaml:"bucket"`
	RetentionDays *int     `yaml:"retention_days"`
	SecretsPath   string   `yaml:"secrets_path"`
	SlackChannel  string   `yaml:"slack_channel"`
	HeartbeatURL  string   `yaml:"heartbeat_url"` // overrides the host value
	AgeRecipient  string   `yaml:"age_recipient"` // overrides the host value
	AlarmTopics   []string `yaml:"alarm_topics"`  // overrides alarm.topics; [] turns the alarm off for this app
	CheckBackups  *bool    `yaml:"check_backups"` // overrides the host value

	// Labels tell backups apart (backup --label predeploy) and may carry their own retention.
	Labels map[string]Label `yaml:"labels"`

	Postgres *PostgresTarget `yaml:"postgres"`
	Redis    *RedisTarget    `yaml:"redis"`
	Files    *FilesTarget    `yaml:"files"`

	// File is where this app was loaded from, for error messages.
	File string `yaml:"-"`
}

// Label is the per-label settings of an app. Unset values fall back to the app's.
type Label struct {
	RetentionDays *int `yaml:"retention_days"`
}

type PostgresTarget struct {
	Mode      Mode   `yaml:"mode"`
	Container string `yaml:"container"` // docker: container name; kubernetes: optional container inside the pod
	Host      string `yaml:"host"`
	Port      int    `yaml:"port"`
	// Namespace, Pod and Kubeconfig are kubernetes mode only. Kubeconfig is optional (kubectl's default otherwise).
	Namespace  string `yaml:"namespace"`
	Pod        string `yaml:"pod"`
	Kubeconfig string `yaml:"kubeconfig"`
	User       string `yaml:"user"`
	Database   string `yaml:"database"`
	// PasswordSecret names the secret holding the password (default POSTGRES_PASSWORD).
	PasswordSecret string `yaml:"password_secret"`
}

// PasswordKey is the secret holding the password (default POSTGRES_PASSWORD).
func (target *PostgresTarget) PasswordKey() string {
	return cmp.Or(target.PasswordSecret, "POSTGRES_PASSWORD")
}

type RedisTarget struct {
	Mode           Mode   `yaml:"mode"`
	Container      string `yaml:"container"`
	Host           string `yaml:"host"`
	Port           int    `yaml:"port"`
	PasswordSecret string `yaml:"password_secret"` // default REDIS_PASSWORD; optional if unset in the secrets provider
}

// PasswordKey is the secret holding the password (default REDIS_PASSWORD).
func (target *RedisTarget) PasswordKey() string {
	return cmp.Or(target.PasswordSecret, "REDIS_PASSWORD")
}

type FilesTarget struct {
	Mode      Mode   `yaml:"mode"`
	Container string `yaml:"container"`
	Path      string `yaml:"path"`
	Label     string `yaml:"label"`
}

// Config is everything loaded from one config directory.
type Config struct {
	Host Host
	Apps map[string]*App // keyed by "<app>/<env>"
}

// Key is how an app is addressed on the command line and in Apps.
func Key(app, env string) string { return app + "/" + env }

// Key returns this app's "<app>/<env>" key.
func (app *App) Key() string { return Key(app.Name, app.Environment) }

// Retention is the effective retention in days (app, then host, then 30). 0 disables pruning.
func (cfg *Config) Retention(app *App) int {
	switch {
	case app.RetentionDays != nil:
		return *app.RetentionDays
	case cfg.Host.RetentionDays != nil:
		return *cfg.Host.RetentionDays
	}
	return DefaultRetentionDays
}

// CheckBackups reports whether every backup is checked right after the dump (app, then host; default off).
func (cfg *Config) CheckBackups(app *App) bool {
	switch {
	case app.CheckBackups != nil:
		return *app.CheckBackups
	case cfg.Host.CheckBackups != nil:
		return *cfg.Host.CheckBackups
	}
	return false
}

// RetentionFor is the retention in days for backups taken with label: the label's own, else Retention.
func (cfg *Config) RetentionFor(app *App, label string) int {
	if lab, ok := app.Labels[label]; ok && lab.RetentionDays != nil {
		return *lab.RetentionDays
	}
	return cfg.Retention(app)
}

// Heartbeat is the effective heartbeat URL (app, then host); "" means none.
func (cfg *Config) Heartbeat(app *App) string { return cmp.Or(app.HeartbeatURL, cfg.Host.HeartbeatURL) }

// Recipient is the effective age public key (app, then host); "" means backups are not encrypted.
func (cfg *Config) Recipient(app *App) string { return cmp.Or(app.AgeRecipient, cfg.Host.AgeRecipient) }

// AlarmTopics are the topics told about this app's alarm (app, then host). nil means no alarm.
func (cfg *Config) AlarmTopics(app *App) []string {
	if app.AlarmTopics != nil {
		return app.AlarmTopics
	}
	return cfg.Host.Alarm.Topics
}

// AlarmThreshold is how many consecutive failed backups raise the alarm (default 1).
func (host Host) AlarmThreshold() int { return max(host.Alarm.Threshold, 1) }

// AlarmStateDir is the private folder alarm state is kept in.
func (host Host) AlarmStateDir() string {
	if host.Alarm.StateDir != "" {
		return host.Alarm.StateDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return filepath.Join(home, ".local", "state", "backstash", "alarms")
}

// DefaultMaxPrune is how many backups one prune may delete before it refuses.
const DefaultMaxPrune = 10

// MaxPrune is the most backups one prune may delete; 0 means no limit.
func (cfg *Config) MaxPrune() int {
	if cfg.Host.MaxPrune != nil {
		return *cfg.Host.MaxPrune
	}
	return DefaultMaxPrune
}

// Prefix is the folder inside the app's bucket holding backups of kind k, ending in "/".
func (app *App) Prefix(kind Kind) string { return app.PrefixLabel(kind, "") }

// PrefixLabel is Prefix for backups taken with label. A label gets a sibling folder
// (<app>/<env>/<kind>-<label>/), so pruning one never sees the other's backups. "" is the default folder.
func (app *App) PrefixLabel(kind Kind, label string) string {
	if label != "" {
		return fmt.Sprintf("%s/%s/%s-%s/", app.Name, app.Environment, kind, label)
	}
	return fmt.Sprintf("%s/%s/%s/", app.Name, app.Environment, kind)
}

// ValidateLabel checks a label given on the command line or in the app file.
func ValidateLabel(label string) error {
	if label != "" && !slugRe.MatchString(label) {
		return fmt.Errorf("label %q must be lowercase letters, digits and dashes", label)
	}
	return nil
}

// Kinds lists the targets this app configures, in run order.
func (app *App) Kinds() []Kind {
	var out []Kind
	if app.Postgres != nil {
		out = append(out, Postgres)
	}
	if app.Redis != nil {
		out = append(out, Redis)
	}
	if app.Files != nil {
		out = append(out, Files)
	}
	return out
}

// TargetLabel returns the filename label for backups of this kind.
func (app *App) TargetLabel(kind Kind) string {
	switch kind {
	case Postgres:
		if app.Postgres != nil {
			return app.Postgres.Database
		}
	case Redis:
		return "redis"
	case Files:
		if app.Files != nil {
			return app.Files.Label
		}
	}
	return ""
}

// Lookup finds an app by name and environment ("" means the default environment).
func (cfg *Config) Lookup(appName, env string) (*App, error) {
	if env == "" {
		env = DefaultEnvironment
	}
	if targetApp, ok := cfg.Apps[Key(appName, env)]; ok {
		return targetApp, nil
	}
	known := slices.Sorted(maps.Keys(cfg.Apps))
	return nil, fmt.Errorf("no app %q in environment %q (configured: %s)", appName, env, strings.Join(known, ", "))
}

// Environment variables that carry config inline, for pods where writing files is awkward
// (set them from a ConfigMap with env/valueFrom).
const (
	EnvHostConfig = "BACKSTASH_HOST_CONFIG" // the config.yml document; when set, config.yml is not read
	EnvAppConfig  = "BACKSTASH_APP_CONFIG"  // one apps.d document, added to the files in apps.d
)

// Load reads dir/config.yml and dir/apps.d/*.yml, plus the documents in BACKSTASH_HOST_CONFIG and
// BACKSTASH_APP_CONFIG. Unknown keys are errors, and every problem found is reported at once
// rather than one per run.
func Load(dir string) (*Config, error) {
	cfg := &Config{Apps: map[string]*App{}}
	var errs []error

	hostPath := filepath.Join(dir, "config.yml")
	var hostErr error
	if inline := os.Getenv(EnvHostConfig); inline != "" {
		hostPath, hostErr = "$"+EnvHostConfig, decodeBytes("$"+EnvHostConfig, []byte(inline), &cfg.Host)
	} else {
		hostErr = decodeFile(hostPath, &cfg.Host)
	}
	if hostErr != nil {
		return nil, hostErr // nothing else makes sense without the host file
	}
	errs = append(errs, cfg.Host.validate(hostPath)...)

	// Accept both .yml and .yaml; sort after merging so load order is deterministic.
	ymlFiles, err := filepath.Glob(filepath.Join(dir, "apps.d", "*.yml"))
	if err != nil {
		return nil, err
	}
	yamlFiles, err := filepath.Glob(filepath.Join(dir, "apps.d", "*.yaml"))
	if err != nil {
		return nil, err
	}
	files := append(ymlFiles, yamlFiles...)
	slices.Sort(files)
	if os.Getenv(EnvAppConfig) != "" {
		files = append(files, "$"+EnvAppConfig) // loaded below from the environment, not from disk
	}
	for _, filePath := range files {
		app := &App{File: filePath}
		var err error
		if filePath == "$"+EnvAppConfig {
			err = decodeBytes(filePath, []byte(os.Getenv(EnvAppConfig)), app)
		} else {
			err = decodeFile(filePath, app)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		app.applyDefaults()
		errs = append(errs, app.validate(cfg.Host.Provider())...)
		topicProbs := problems{file: filePath}
		cfg.Host.checkTopicRefs(&topicProbs, "alarm_topics", app.AlarmTopics)
		errs = append(errs, topicProbs.errs...)
		if prev, dup := cfg.Apps[app.Key()]; dup {
			errs = append(errs, fmt.Errorf("%s: %s is already defined in %s", filePath, app.Key(), prev.File))
			continue
		}
		cfg.Apps[app.Key()] = app
	}
	if len(files) == 0 {
		errs = append(errs, fmt.Errorf("%s: no app files found (or set %s)", filepath.Join(dir, "apps.d"), EnvAppConfig))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return cfg, nil
}

func decodeFile(path string, into any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return decodeBytes(path, raw, into)
}

// decodeBytes strictly decodes one YAML document; name is only for error messages.
func decodeBytes(name string, raw []byte, into any) error {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(into); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (app *App) applyDefaults() {
	if app.Environment == "" {
		app.Environment = DefaultEnvironment
	}
	if postgresTarget := app.Postgres; postgresTarget != nil && postgresTarget.Port == 0 {
		postgresTarget.Port = 5432
	}
	if redisTarget := app.Redis; redisTarget != nil && redisTarget.Port == 0 {
		redisTarget.Port = 6379
	}
	if filesTarget := app.Files; filesTarget != nil && filesTarget.Label == "" {
		filesTarget.Label = "files"
	}
}

// problems collects validation errors for one file, so every mistake is reported at once.
type problems struct {
	file string
	errs []error
}

func (probs *problems) addf(format string, args ...any) {
	probs.errs = append(probs.errs, fmt.Errorf("%s: %s", probs.file, fmt.Sprintf(format, args...)))
}

func (host *Host) validate(path string) []error {
	probs := problems{file: path}
	if host.RetentionDays != nil && *host.RetentionDays < 0 {
		probs.addf("retention_days must be >= 0")
	}
	if host.SMTP.Host != "" && host.AlertEmailTo == "" && !host.hasEmailSubscriber() {
		probs.addf("smtp.host is set but alert_email_to is not")
	}
	host.validateTopics(&probs)
	if p := host.SecretsProvider; !slices.Contains([]string{"", ProviderInfisical, ProviderAWS, ProviderEnv, ProviderKubernetes}, p) {
		probs.addf("secrets_provider must be infisical, aws, env or kubernetes (got %q)", p)
	}
	if host.SharedSecretsPath != "" {
		checkSecretsPath(&probs, "shared_secrets_path", host.SharedSecretsPath, host.Provider())
	}
	if host.MaxPrune != nil && *host.MaxPrune < 0 {
		probs.addf("max_prune must be >= 0")
	}
	if host.SecretsCacheDays < 0 {
		probs.addf("secrets_cache_days must be >= 0")
	}
	validateShared(&probs, host.HeartbeatURL, host.AgeRecipient)
	return probs.errs
}

func (host *Host) hasEmailSubscriber() bool {
	for _, topic := range host.Topics {
		if len(topic.Email) > 0 {
			return true
		}
	}
	return false
}

func isHTTPURL(raw string) bool {
	return strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://")
}

func (host *Host) validateTopics(probs *problems) {
	for _, name := range slices.Sorted(maps.Keys(host.Topics)) {
		topic := host.Topics[name]
		if !slugRe.MatchString(name) {
			probs.addf("topic %q must be lowercase letters, digits and dashes", name)
		}
		if len(topic.Email)+len(topic.Webhook) == 0 {
			probs.addf("topics.%s has no subscribers (add email or webhook)", name)
		}
		if len(topic.Email) > 0 && host.SMTP.Host == "" {
			probs.addf("topics.%s has email subscribers but smtp.host is not set", name)
		}
		for _, address := range topic.Email {
			if !strings.Contains(address, "@") || strings.ContainsAny(address, " ,\r\n<>") {
				probs.addf("topics.%s.email %q is not a single email address", name, address)
			}
		}
		for _, hook := range topic.Webhook {
			if !isHTTPURL(hook) {
				probs.addf("topics.%s.webhook must start with http:// or https:// (got %q)", name, hook)
			}
		}
	}
	if host.Alarm.Threshold < 0 {
		probs.addf("alarm.threshold must be >= 1")
	}
	host.checkTopicRefs(probs, "alarm.topics", host.Alarm.Topics)
}

// checkTopicRefs reports topic names that are not defined under topics.
func (host *Host) checkTopicRefs(probs *problems, key string, names []string) {
	for _, name := range names {
		if _, ok := host.Topics[name]; !ok {
			probs.addf("%s: no topic %q under topics in config.yml", key, name)
		}
	}
}

// validateShared checks the keys that exist on both the host and the app.
func validateShared(probs *problems, heartbeat, recipient string) {
	if heartbeat != "" && !isHTTPURL(heartbeat) {
		probs.addf("heartbeat_url must start with http:// or https:// (got %q)", heartbeat)
	}
	if recipient != "" {
		if err := encrypt.ParseRecipient(recipient); err != nil {
			probs.addf("age_recipient is not a valid age public key: %v", err)
		}
	}
}

func (app *App) validate(provider string) []error {
	probs := problems{file: app.File}
	if !slugRe.MatchString(app.Name) {
		probs.addf("app %q must be lowercase letters, digits and dashes", app.Name)
	}
	if !slugRe.MatchString(app.Environment) {
		probs.addf("environment %q must be lowercase letters, digits and dashes", app.Environment)
	}
	if app.Bucket == "" {
		probs.addf("bucket is required")
	}
	switch {
	case app.SecretsPath != "":
		checkSecretsPath(&probs, "secrets_path", app.SecretsPath, provider)
	case provider != ProviderEnv:
		probs.addf("secrets_path is required")
	}
	if app.RetentionDays != nil && *app.RetentionDays < 0 {
		probs.addf("retention_days must be >= 0")
	}
	validateShared(&probs, app.HeartbeatURL, app.AgeRecipient)
	for _, name := range slices.Sorted(maps.Keys(app.Labels)) {
		if err := ValidateLabel(name); err != nil {
			probs.addf("labels: %v", err)
		}
		if days := app.Labels[name].RetentionDays; days != nil && *days < 0 {
			probs.addf("labels.%s.retention_days must be >= 0", name)
		}
	}
	if len(app.Kinds()) == 0 {
		probs.addf("configure at least one of postgres, redis, files")
	}

	if postgresTarget := app.Postgres; postgresTarget != nil {
		if postgresTarget.User == "" || postgresTarget.Database == "" {
			probs.addf("postgres.user and postgres.database are required")
		}
		if postgresTarget.Mode == ModeKubernetes {
			if postgresTarget.Namespace == "" || postgresTarget.Pod == "" {
				probs.addf("postgres.namespace and postgres.pod are required when mode is kubernetes")
			}
		} else {
			validateConn(&probs, "postgres", postgresTarget.Mode, postgresTarget.Container, postgresTarget.Host, postgresTarget.Port)
		}
	}
	if redisTarget := app.Redis; redisTarget != nil {
		validateConn(&probs, "redis", redisTarget.Mode, redisTarget.Container, redisTarget.Host, redisTarget.Port)
	}
	if filesTarget := app.Files; filesTarget != nil {
		switch filesTarget.Mode {
		case ModeDocker:
			if filesTarget.Container == "" {
				probs.addf("files.container is required when mode is docker")
			}
		case ModePath:
		default:
			probs.addf("files.mode must be docker or path, got %q", filesTarget.Mode)
		}
		if !filepath.IsAbs(filesTarget.Path) {
			probs.addf("files.path must be an absolute path")
		}
		if !labelRe.MatchString(filesTarget.Label) {
			probs.addf("files.label %q may only use letters, digits, _ . -", filesTarget.Label)
		}
	}
	return probs.errs
}

func validateConn(probs *problems, what string, mode Mode, container, host string, port int) {
	switch mode {
	case ModeDocker:
		if container == "" {
			probs.addf("%s.container is required when mode is docker", what)
		}
	case ModeTCP:
		if host == "" {
			probs.addf("%s.host is required when mode is tcp", what)
		}
		if port <= 0 || port > 65535 {
			probs.addf("%s.port must be between 1 and 65535, got %d", what, port)
		}
	default:
		probs.addf("%s.mode must be docker or tcp, got %q", what, mode)
	}
}
