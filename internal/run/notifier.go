package run

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"backstash/internal/alarm"
	"backstash/internal/config"
	"backstash/internal/notify"
	"backstash/internal/report"
	"backstash/internal/secrets"
)

// Notifier fans a finished run out to Slack (every run) and email (failures). Either may be
// nil when it is not configured; both are skipped silently then.
type Notifier struct {
	Slack *notify.Slack
	Mail  *notify.Mail
	Log   *slog.Logger

	Heartbeat  string // dead-man's-switch URL, pinged after every backup
	MetricsDir string // Prometheus textfile directory

	Alarm *AlarmNotifier // backup-failure alarm; nil when no topics are configured
}

// AlarmNotifier keeps the app's alarm state across runs and publishes state changes to topics.
type AlarmNotifier struct {
	Name      string
	App, Env  string
	Store     alarm.Store
	Threshold int
	Topics    []notify.Topic
	Publisher *notify.Publisher
}

// NewNotifier builds the notifiers that are fully configured.
func NewNotifier(cfg *config.Config, app *config.App, sec secrets.Set, log *slog.Logger) Notifier {
	notifier := Notifier{Log: log, Heartbeat: cfg.Heartbeat(app), MetricsDir: cfg.Host.MetricsDir}
	channel := app.SlackChannel
	if channel == "" {
		channel = cfg.Host.Slack.Channel
	}
	if token, ok := sec.Get(SecretSlackToken); ok && channel != "" {
		notifier.Slack = &notify.Slack{Token: token, Channel: channel, Retries: 2}
	}
	if smtpConfig := cfg.Host.SMTP; smtpConfig.Host != "" && cfg.Host.AlertEmailTo != "" {
		user, _ := sec.Get(SecretSMTPUser)
		pass, _ := sec.Get(SecretSMTPPass)
		useTLS := smtpConfig.TLS == nil || *smtpConfig.TLS
		notifier.Mail = &notify.Mail{Host: smtpConfig.Host, Port: smtpConfig.Port, TLS: useTLS, User: user, Password: pass, From: smtpConfig.From, To: cfg.Host.AlertEmailTo}
	}
	notifier.Alarm = newAlarmNotifier(cfg, app, sec)
	return notifier
}

// newAlarmNotifier returns nil when the app has no alarm topics.
func newAlarmNotifier(cfg *config.Config, app *config.App, sec secrets.Set) *AlarmNotifier {
	names := cfg.AlarmTopics(app)
	if len(names) == 0 {
		return nil
	}
	alarmNotifier := &AlarmNotifier{
		Name: alarm.Name(app.Name, app.Environment), App: app.Name, Env: app.Environment,
		Store: alarm.Store{Dir: cfg.Host.AlarmStateDir()}, Threshold: cfg.Host.AlarmThreshold(),
		Publisher: &notify.Publisher{},
	}
	for _, name := range names {
		topic := cfg.Host.Topics[name]
		alarmNotifier.Topics = append(alarmNotifier.Topics, notify.Topic{Name: name, Email: topic.Email, Webhook: topic.Webhook, UnsubscribeURL: topic.UnsubscribeURL})
	}
	if smtpConfig := cfg.Host.SMTP; smtpConfig.Host != "" {
		user, _ := sec.Get(SecretSMTPUser)
		pass, _ := sec.Get(SecretSMTPPass)
		useTLS := smtpConfig.TLS == nil || *smtpConfig.TLS
		alarmNotifier.Publisher.Mail = &notify.Mail{Host: smtpConfig.Host, Port: smtpConfig.Port, TLS: useTLS, User: user, Password: pass, From: smtpConfig.From}
	}
	return alarmNotifier
}

// Record adds a finished backup to the alarm and, on OK -> ALARM or ALARM -> OK, notifies every
// topic. Failures are returned for logging; they never affect the backup.
func (alarmNotifier *AlarmNotifier) Record(ctx context.Context, rep report.Report, now time.Time) error {
	point := alarm.Datapoint{Time: now, Failed: rep.Failed(), Detail: failureDetail(rep)}
	change, err := alarmNotifier.Store.Record(alarmNotifier.Name, point, alarmNotifier.Threshold)
	if change == nil || !change.Notify() {
		return err
	}
	names := make([]string, len(alarmNotifier.Topics))
	for index, topic := range alarmNotifier.Topics {
		names[index] = topic.Name
	}
	msg := notify.AlarmMessage{Change: *change, App: alarmNotifier.App, Env: alarmNotifier.Env, Host: rep.Host, Run: rep, Topics: names, Threshold: alarmNotifier.Threshold}
	errs := []error{err}
	for _, topic := range alarmNotifier.Topics {
		errs = append(errs, alarmNotifier.Publisher.Publish(ctx, topic, msg))
	}
	return errors.Join(errs...)
}

// failureDetail is a one-line summary of what failed, kept with the datapoint.
func failureDetail(rep report.Report) string {
	var parts []string
	if rep.Err != nil {
		parts = append(parts, rep.Err.Error())
	}
	for _, target := range rep.Targets {
		if target.Err != nil {
			parts = append(parts, string(target.Kind)+": "+target.Err.Error())
		}
	}
	detail := strings.Join(parts, "; ")
	if len(detail) > 300 {
		detail = strings.ToValidUTF8(detail[:300], "") + "..."
	}
	return detail
}

// Send alerts for a finished run. A notification failure is logged, never fatal.
func (notifier Notifier) Send(ctx context.Context, rep report.Report, runLog string) {
	if rep.Action == report.ActionBackup {
		notifier.recordBackup(ctx, rep)
	}
	if rep.Silent {
		return
	}
	if notifier.Slack != nil {
		if err := notifier.Slack.Notify(ctx, rep); err != nil {
			notifier.Log.Error("slack notification failed", "err", err)
		}
	}
	if notifier.Mail != nil && rep.Failed() {
		if err := notifier.Mail.SendFailure(ctx, rep, runLog); err != nil {
			notifier.Log.Error("failure email not sent", "err", err)
		}
	}
}

// recordBackup tells the outside world a backup ran: the heartbeat monitor and the metrics file.
func (notifier Notifier) recordBackup(ctx context.Context, rep report.Report) {
	if notifier.Heartbeat != "" {
		if err := notify.Heartbeat(ctx, notifier.Heartbeat, rep.Failed()); err != nil {
			notifier.Log.Error("heartbeat not sent", "err", err)
		}
	}
	if notifier.MetricsDir != "" {
		if err := WriteMetrics(notifier.MetricsDir, rep, time.Now()); err != nil {
			notifier.Log.Error("metrics not written", "err", err)
		}
	}
	if notifier.Alarm != nil {
		if err := notifier.Alarm.Record(ctx, rep, time.Now()); err != nil {
			notifier.Log.Error("alarm notification failed", "err", err)
		}
	}
}
