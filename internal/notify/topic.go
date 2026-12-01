package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/quotedprintable"
	"net/http"
	"net/url"
	"strings"
	"time"

	"backstash/internal/alarm"
	"backstash/internal/report"
)

// Topic is a named list of subscribers. Every subscriber gets its own copy of each message, so an
// email's unsubscribe link names only that address.
type Topic struct {
	Name           string
	Email          []string
	Webhook        []string
	UnsubscribeURL string
}

// AlarmMessage is one alarm state change, with what is needed to explain it.
type AlarmMessage struct {
	Change    alarm.Change
	App, Env  string
	Host      string
	Run       report.Report // the backup run that caused the change
	Topics    []string      // the alarm's topics: notified on both OK and ALARM
	Threshold int
}

// Publisher fans an alarm message out to a topic's subscribers.
type Publisher struct {
	Mail   *Mail // SMTP transport for email subscribers; nil skips them with an error
	Client *http.Client
	Sleep  func(time.Duration) // between webhook retries; nil means time.Sleep
}

// Publish delivers msg to every subscriber of topic. One subscriber failing never stops the others;
// all failures come back joined.
func (pub *Publisher) Publish(ctx context.Context, topic Topic, msg AlarmMessage) error {
	var errs []error
	for _, address := range topic.Email {
		if pub.Mail == nil {
			errs = append(errs, fmt.Errorf("topic %s: email to %s skipped: smtp is not configured", topic.Name, address))
			continue
		}
		build := func(now time.Time) []byte { return pub.Mail.BuildAlarmMail(msg, topic, address, now) }
		if err := pub.Mail.deliver(ctx, address, build); err != nil {
			errs = append(errs, fmt.Errorf("topic %s: %s: %w", topic.Name, address, err))
		}
	}
	for _, hook := range topic.Webhook {
		if err := pub.postWebhook(ctx, hook, WebhookPayload(msg, topic)); err != nil {
			// The URL may carry a token in its path or query; name only the host.
			errs = append(errs, fmt.Errorf("topic %s: webhook %s: %w", topic.Name, hostOf(hook), err))
		}
	}
	return errors.Join(errs...)
}

func hostOf(raw string) string {
	if parsed, err := url.Parse(raw); err == nil && parsed.Host != "" {
		return parsed.Host
	}
	return "(invalid url)"
}

// AlarmSubject is like SNS's: `ALARM: "myapp-prod-backup" on server-1`.
func AlarmSubject(msg AlarmMessage) string {
	return oneLine(fmt.Sprintf("%s: %q on %s", msg.Change.To, msg.Change.Name, msg.Host))
}

func stamp(when time.Time) string {
	return when.UTC().Format("Monday 02 January, 2006 15:04:05 MST")
}

// unsubscribeLink is topic.UnsubscribeURL with ?topic=&endpoint= added, or "" when none is set.
func unsubscribeLink(topic Topic, endpoint string) string {
	if topic.UnsubscribeURL == "" {
		return ""
	}
	parsed, err := url.Parse(topic.UnsubscribeURL)
	if err != nil {
		return ""
	}
	query := parsed.Query()
	query.Set("topic", topic.Name)
	query.Set("endpoint", endpoint)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// AlarmBody renders the alarm email text, laid out like a CloudWatch alarm notification.
func AlarmBody(msg AlarmMessage, topic Topic, endpoint string) string {
	change := msg.Change
	var builder strings.Builder
	fmt.Fprintf(&builder, "You are receiving this email because your backstash alarm %q on host %q has entered the %s state, because %q at %q.\n\n",
		change.Name, msg.Host, change.To, change.Reason, stamp(change.Time))

	builder.WriteString("Alarm Details:\n")
	row := func(label, value string) { fmt.Fprintf(&builder, "- %-27s %s\n", label+":", value) }
	row("Name", change.Name)
	row("Application", msg.App)
	row("Environment", msg.Env)
	row("State Change", fmt.Sprintf("%s -> %s", change.From, change.To))
	row("Reason for State Change", change.Reason)
	row("Timestamp", stamp(change.Time))
	row("Host", msg.Host)

	builder.WriteString("\nThreshold:\n")
	fmt.Fprintf(&builder, "- The alarm is in the ALARM state when a backup fails for at least %d of the last %d run(s).\n", change.Threshold, change.Threshold)
	builder.WriteString("- It returns to OK on the next successful backup.\n")

	builder.WriteString("\nMonitored Run:\n")
	row("Action", string(msg.Run.Action))
	row("Duration", report.FormatDuration(msg.Run.Duration))
	if msg.Run.Err != nil {
		row("Error", oneLine(msg.Run.Err.Error()))
	}
	for _, target := range msg.Run.Targets {
		if target.Err != nil {
			row(string(target.Kind), "FAILED: "+oneLine(target.Err.Error()))
		} else {
			row(string(target.Kind), fmt.Sprintf("ok: %s (%s)", target.Name, target.Size))
		}
	}

	topics := "[" + strings.Join(msg.Topics, ", ") + "]"
	builder.WriteString("\nState Change Actions:\n")
	fmt.Fprintf(&builder, "- OK: %s\n- ALARM: %s\n- INSUFFICIENT_DATA:\n", topics, topics)

	builder.WriteString("\n\n--\n")
	if link := unsubscribeLink(topic, endpoint); link != "" {
		fmt.Fprintf(&builder, "If you wish to stop receiving notifications from this topic, please visit the link below to unsubscribe:\n%s\n", link)
	} else {
		fmt.Fprintf(&builder, "If you wish to stop receiving notifications from this topic, remove %s from topics.%s.email in config.yml on %s.\n", endpoint, topic.Name, msg.Host)
	}
	builder.WriteString("\nThis message was sent by backstash. Replies are not read.\n")
	return builder.String()
}

// BuildAlarmMail renders the MIME message for one email subscriber (exported for tests).
func (mailer *Mail) BuildAlarmMail(msg AlarmMessage, topic Topic, endpoint string, now time.Time) []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\n",
		oneLine(mailer.sender()), oneLine(endpoint), AlarmSubject(msg), now.Format(time.RFC1123Z))
	if link := unsubscribeLink(topic, endpoint); link != "" {
		fmt.Fprintf(&out, "List-Unsubscribe: <%s>\r\n", oneLine(link))
	}
	out.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	qp := quotedprintable.NewWriter(&out)
	_, _ = qp.Write([]byte(AlarmBody(msg, topic, endpoint)))
	_ = qp.Close()
	return out.Bytes()
}

// Webhook is the JSON body POSTed to webhook subscribers, shaped like an SNS notification
// carrying a CloudWatch alarm.
type Webhook struct {
	Type             string    `json:"Type"`
	TopicName        string    `json:"TopicName"`
	Subject          string    `json:"Subject"`
	Message          string    `json:"Message"`
	Timestamp        time.Time `json:"Timestamp"`
	AlarmName        string    `json:"AlarmName"`
	NewStateValue    string    `json:"NewStateValue"`
	OldStateValue    string    `json:"OldStateValue"`
	NewStateReason   string    `json:"NewStateReason"`
	App              string    `json:"App"`
	Environment      string    `json:"Environment"`
	Host             string    `json:"Host"`
	Threshold        int       `json:"Threshold"`
	FailedTargets    []string  `json:"FailedTargets,omitempty"`
	StateChangeTopic []string  `json:"StateChangeTopics"`
}

// WebhookPayload builds the webhook body for msg.
func WebhookPayload(msg AlarmMessage, topic Topic) Webhook {
	var failed []string
	for _, kind := range msg.Run.FailedKinds() {
		failed = append(failed, string(kind))
	}
	return Webhook{
		Type: "Notification", TopicName: topic.Name, Subject: AlarmSubject(msg),
		Message:   fmt.Sprintf("%s entered %s: %s", msg.Change.Name, msg.Change.To, msg.Change.Reason),
		Timestamp: msg.Change.Time.UTC(), AlarmName: msg.Change.Name,
		NewStateValue: string(msg.Change.To), OldStateValue: string(msg.Change.From), NewStateReason: msg.Change.Reason,
		App: msg.App, Environment: msg.Env, Host: msg.Host, Threshold: msg.Threshold,
		FailedTargets: failed, StateChangeTopic: msg.Topics,
	}
}

// postWebhook POSTs payload, retrying twice on a network error or a 5xx/429.
func (pub *Publisher) postWebhook(ctx context.Context, hook string, payload Webhook) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	client := pub.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	sleep := pub.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook, bytes.NewReader(body))
		if err != nil {
			return errors.New("invalid url")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "backstash")
		res, err := client.Do(req)
		retry := true
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode < 300 {
				return nil
			}
			retry = res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests
			err = fmt.Errorf("HTTP %d", res.StatusCode)
		} else {
			// *url.Error repeats the full URL, which may hold a token: keep only the cause.
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = urlErr.Err
			}
		}
		if !retry || try == 2 || ctx.Err() != nil {
			return err
		}
		sleep(time.Duration(try+1) * 500 * time.Millisecond)
	}
}
