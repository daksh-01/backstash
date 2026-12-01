package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backstash/internal/alarm"
)

func alarmMessage() AlarmMessage {
	when := time.Date(2026, 12, 1, 23, 7, 20, 0, time.UTC)
	return AlarmMessage{
		Change: alarm.Change{Name: "myapp-prod-backup", From: alarm.OK, To: alarm.Alarm, Time: when, Threshold: 2,
			Reason: "Threshold Crossed: 2 datapoints [failed (01/12/26 23:07:20), failed (01/12/26 23:02:00)] were failed backups, reaching the threshold (2 consecutive failed backups)."},
		App: "myapp", Env: "prod", Host: "server-1", Run: failedReport(), Topics: []string{"backup-alerts"}, Threshold: 2,
	}
}

func TestAlarmBodyReadsLikeAnAlarmNotification(testState *testing.T) {
	topic := Topic{Name: "backup-alerts", Email: []string{"ops@example.com"}}
	body := AlarmBody(alarmMessage(), topic, "ops@example.com")
	for _, want := range []string{
		`backstash alarm "myapp-prod-backup" on host "server-1" has entered the ALARM state`,
		"State Change:               OK -> ALARM",
		"Tuesday 01 December, 2026 23:07:20 UTC",
		"at least 2 of the last 2 run(s)",
		"redis:                      FAILED: redis-cli failed",
		"postgres:                   ok: myapp-20261123-020005.dump (84.2 MB)",
		"- OK: [backup-alerts]\n- ALARM: [backup-alerts]\n- INSUFFICIENT_DATA:",
		"remove ops@example.com from topics.backup-alerts.email in config.yml on server-1",
	} {
		if !strings.Contains(body, want) {
			testState.Errorf("body missing %q:\n%s", want, body)
		}
	}
	if subject := AlarmSubject(alarmMessage()); subject != `ALARM: "myapp-prod-backup" on server-1` {
		testState.Errorf("subject = %q", subject)
	}
}

func TestAlarmMailHasPerSubscriberUnsubscribeLink(testState *testing.T) {
	topic := Topic{Name: "backup-alerts", UnsubscribeURL: "https://example.com/unsub?src=mail"}
	raw := string((&Mail{From: "bot@example.com"}).BuildAlarmMail(alarmMessage(), topic, "a+b@example.com", time.Now()))
	headers, encoded, _ := strings.Cut(raw, "\r\n\r\n")
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(encoded)))
	if err != nil {
		testState.Fatal(err)
	}
	link := "https://example.com/unsub?endpoint=a%2Bb%40example.com&src=mail&topic=backup-alerts"
	if !strings.Contains(headers, "List-Unsubscribe: <"+link+">") || !strings.Contains(headers, "To: a+b@example.com") {
		testState.Errorf("headers:\n%s", headers)
	}
	if !strings.Contains(string(decoded), "please visit the link below to unsubscribe:\r\n"+link) {
		testState.Errorf("no unsubscribe link:\n%s", decoded)
	}
}

func TestPublishEmailsEachSubscriberSeparately(testState *testing.T) {
	addr, got := smtpStub(testState)
	host, port, _ := net.SplitHostPort(addr)
	var portNum int
	fmt.Sscan(port, &portNum)
	pub := &Publisher{Mail: &Mail{Host: host, Port: portNum, From: "bot@example.com"}}
	topic := Topic{Name: "backup-alerts", Email: []string{"ops@example.com"}}
	if err := pub.Publish(context.Background(), topic, alarmMessage()); err != nil {
		testState.Fatal(err)
	}
	select {
	case data := <-got:
		if !strings.Contains(data, `Subject: ALARM: "myapp-prod-backup" on server-1`) || !strings.Contains(data, "To: ops@example.com") {
			testState.Errorf("unexpected message:\n%s", data)
		}
	case <-time.After(3 * time.Second):
		testState.Fatal("no message received")
	}
}

func TestPublishWithoutSMTPReportsSkippedEmailButStillPostsWebhooks(testState *testing.T) {
	var payload Webhook
	srv := httptest.NewServer(http.HandlerFunc(func(respWriter http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			respWriter.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewDecoder(req.Body).Decode(&payload)
	}))
	defer srv.Close()
	topic := Topic{Name: "backup-alerts", Email: []string{"ops@example.com"}, Webhook: []string{srv.URL + "/hook"}}
	err := (&Publisher{}).Publish(context.Background(), topic, alarmMessage())
	if err == nil || !strings.Contains(err.Error(), "smtp is not configured") {
		testState.Fatalf("got %v", err)
	}
	if payload.Type != "Notification" || payload.NewStateValue != "ALARM" || payload.OldStateValue != "OK" ||
		payload.AlarmName != "myapp-prod-backup" || payload.TopicName != "backup-alerts" ||
		len(payload.FailedTargets) != 1 || payload.FailedTargets[0] != "redis" {
		testState.Errorf("payload = %+v", payload)
	}
}

func TestWebhookRetriesServerErrorsAndHidesTheURL(testState *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(respWriter http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		respWriter.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	pub := &Publisher{Sleep: func(time.Duration) {}}
	err := pub.Publish(context.Background(), Topic{Name: "t", Webhook: []string{srv.URL + "/secret-token"}}, alarmMessage())
	if err == nil || calls.Load() != 3 || !strings.Contains(err.Error(), "HTTP 502") || strings.Contains(err.Error(), "secret-token") {
		testState.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestWebhookDoesNotRetryClientErrors(testState *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(respWriter http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		respWriter.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	err := (&Publisher{Sleep: func(time.Duration) {}}).Publish(context.Background(), Topic{Name: "t", Webhook: []string{srv.URL}}, alarmMessage())
	if err == nil || calls.Load() != 1 {
		testState.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}

func TestWebhookNetworkErrorHidesTheURL(testState *testing.T) {
	err := (&Publisher{Sleep: func(time.Duration) {}}).Publish(context.Background(),
		Topic{Name: "t", Webhook: []string{"http://127.0.0.1:1/token-abc"}}, alarmMessage())
	if err == nil || strings.Contains(err.Error(), "token-abc") || !strings.Contains(err.Error(), "127.0.0.1:1") {
		testState.Fatalf("got %v", err)
	}
}
