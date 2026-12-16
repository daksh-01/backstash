package run

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"backstash/internal/config"
	"backstash/internal/execx"
	"backstash/internal/secrets"
	"backstash/internal/storage"
	"backstash/internal/target"
)

// Standard secret key names. Targets may override their own password key in the YAML.
const (
	SecretS3KeyID     = "S3_ACCESS_KEY_ID"
	SecretS3Secret    = "S3_SECRET_ACCESS_KEY"
	SecretSlackToken  = "SLACK_BOT_TOKEN"
	SecretSMTPUser    = "SMTP_USER"
	SecretSMTPPass    = "SMTP_PASSWORD"
	SecretAgeIdentity = "BACKUP_AGE_IDENTITY" // private key matching age_recipient; restore and verify only
	sharedSecretsPath = "/backstash/shared"
)

// SecretPaths are the secret names (AWS) or folders (Infisical) for an app: shared first, then the app (app wins).
func SecretPaths(cfg *config.Config, app *config.App) []string {
	shared := cfg.Host.SharedSecretsPath
	switch cfg.Host.Provider() {
	case config.ProviderEnv:
		return []string{"env"} // the path is ignored: one read of the whole environment
	case config.ProviderKubernetes:
		return []string{shared, app.SecretsPath} // no default shared Secret; an empty path is skipped
	}
	if shared == "" {
		shared = sharedSecretsPath
	}
	return []string{shared, app.SecretsPath}
}

// Open resolves secrets from the configured provider and initializes Deps for app.
func Open(ctx context.Context, cfg *config.Config, app *config.App, configDir string, in io.Reader, out io.Writer, log *slog.Logger, runner execx.Runner) (*Deps, secrets.Set, error) {
	if runner == nil {
		runner = execx.Exec{}
	}
	var src secrets.Source
	var err error
	switch cfg.Host.Provider() {
	case config.ProviderAWS:
		src, err = secrets.AWSFromEnv(filepath.Join(configDir, "identity.env"))
	case config.ProviderEnv:
		src = secrets.Env{}
	case config.ProviderKubernetes:
		src, err = secrets.KubeFromPod()
	default:
		src, err = secrets.FromEnv(filepath.Join(configDir, "identity.env"))
	}
	if err != nil {
		return nil, nil, err
	}
	cache := filepath.Join(configDir, "secrets-"+app.Name+"-"+app.Environment+".cache")
	sec, cached, err := secrets.ResolveCached(ctx, src, cache, time.Duration(cfg.Host.SecretsCacheDays)*24*time.Hour, SecretPaths(cfg, app)...)
	if err != nil {
		return nil, nil, err
	}
	if cached {
		log.Warn("secrets provider unreachable; using the cached copy of the secrets")
	}
	deps := &Deps{
		Cfg: cfg,
		App: app,
		Log: log,
		In:  in,
		Out: out,
		Target: target.Deps{
			Run:        runner,
			Secrets:    sec,
			StagingDir: filepath.Join(cfg.Host.Staging(), app.Name+"-"+app.Environment), // per app: names like redis-<time>.rdb must not collide
		},
	}
	return deps, sec, nil
}

// NewStore builds the app's bucket client from the resolved secrets.
func NewStore(cfg *config.Config, app *config.App, sec secrets.Set) (storage.Store, error) {
	id, okID := sec.Get(SecretS3KeyID)
	key, okKey := sec.Get(SecretS3Secret)
	var missing []string
	if !okID {
		missing = append(missing, SecretS3KeyID)
	}
	if !okKey {
		missing = append(missing, SecretS3Secret)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("secrets not found in the secrets provider: %s", strings.Join(missing, ", "))
	}
	return storage.Retrying{Store: storage.NewS3(storage.S3Config{
		Endpoint: cfg.Host.S3.Endpoint, Region: cfg.Host.S3.Region, Bucket: app.Bucket,
		AccessKeyID: id, SecretAccessKey: key,
	})}, nil
}
