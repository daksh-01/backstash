package alarm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 1, 22, 57, 0, 0, time.UTC)

func at(minutes int, failed bool) Datapoint {
	return Datapoint{Time: start.Add(time.Duration(minutes) * time.Minute), Failed: failed}
}

func TestAlarmNeedsThresholdConsecutiveFailures(testState *testing.T) {
	status := Status{Name: "myapp-prod-backup"}
	status, change := Evaluate(status, at(0, false), 2)
	if change == nil || change.From != InsufficientData || change.To != OK || change.Notify() {
		testState.Fatalf("first success: %+v", change)
	}
	status, change = Evaluate(status, at(5, true), 2)
	if change != nil || status.State != OK {
		testState.Fatalf("one failure of two must not alarm: %+v %s", change, status.State)
	}
	status, change = Evaluate(status, at(10, true), 2)
	if change == nil || change.To != Alarm || !change.Notify() || status.State != Alarm {
		testState.Fatalf("second failure should alarm: %+v", change)
	}
	if !strings.Contains(change.Reason, "2 datapoints [failed (01/12/26 23:07:00), failed (01/12/26 23:02:00)]") ||
		!strings.Contains(change.Reason, "2 consecutive failed backups") {
		testState.Errorf("reason = %q", change.Reason)
	}
	status, change = Evaluate(status, at(15, true), 2)
	if change != nil {
		testState.Fatalf("still failing must stay quiet: %+v", change)
	}
	status, change = Evaluate(status, at(20, false), 2)
	if change == nil || change.From != Alarm || change.To != OK || !change.Notify() || !status.Since.Equal(at(20, false).Time) {
		testState.Fatalf("recovery: %+v", change)
	}
	if !strings.Contains(change.Reason, "not all failed") {
		testState.Errorf("reason = %q", change.Reason)
	}
}

func TestFirstEverRunFailingAlarmsWithThresholdOne(testState *testing.T) {
	_, change := Evaluate(Status{}, at(0, true), 0) // 0 means the default, 1
	if change == nil || change.From != InsufficientData || change.To != Alarm || !change.Notify() {
		testState.Fatalf("got %+v", change)
	}
	if !strings.Contains(change.Reason, "1 datapoint [failed") || !strings.Contains(change.Reason, "(1 failed backup)") {
		testState.Errorf("reason = %q", change.Reason)
	}
}

func TestHistoryIsBounded(testState *testing.T) {
	status := Status{}
	for minute := range 50 {
		status, _ = Evaluate(status, at(minute, false), 3)
	}
	if len(status.Datapoints) != keep {
		testState.Errorf("kept %d datapoints", len(status.Datapoints))
	}
	for minute := range 50 {
		status, _ = Evaluate(status, at(minute, true), 20)
	}
	if len(status.Datapoints) != 20 || status.State != Alarm {
		testState.Errorf("kept %d datapoints, state %s", len(status.Datapoints), status.State)
	}
}

func TestStoreRoundTripsAndIsPrivate(testState *testing.T) {
	store := Store{Dir: filepath.Join(testState.TempDir(), "alarms")}
	status, err := store.Load("a-prod-backup")
	if err != nil || status.State != InsufficientData {
		testState.Fatalf("missing file: %+v %v", status, err)
	}
	change, err := store.Record("a-prod-backup", at(0, true), 1)
	if err != nil || change == nil || change.To != Alarm {
		testState.Fatalf("record: %+v %v", change, err)
	}
	if change, err = store.Record("a-prod-backup", at(1, true), 1); err != nil || change != nil {
		testState.Fatalf("second failure: %+v %v", change, err)
	}
	status, err = store.Load("a-prod-backup")
	if err != nil || status.State != Alarm || len(status.Datapoints) != 2 {
		testState.Fatalf("reload: %+v %v", status, err)
	}
	info, _ := os.Stat(filepath.Join(store.Dir, "a-prod-backup.json"))
	dirInfo, _ := os.Stat(store.Dir)
	if info.Mode().Perm() != 0o600 || dirInfo.Mode().Perm() != 0o700 {
		testState.Errorf("modes: file %v dir %v", info.Mode(), dirInfo.Mode())
	}
}

func TestCorruptStateStartsFresh(testState *testing.T) {
	store := Store{Dir: testState.TempDir()}
	if err := os.WriteFile(filepath.Join(store.Dir, "x.json"), []byte("{nope"), 0o600); err != nil {
		testState.Fatal(err)
	}
	change, err := store.Record("x", at(0, true), 1)
	if err == nil || change == nil || change.To != Alarm {
		testState.Fatalf("want a fresh evaluation plus an error, got %+v %v", change, err)
	}
	if status, err := store.Load("x"); err != nil || status.State != Alarm {
		testState.Fatalf("file not repaired: %+v %v", status, err)
	}
}

func TestSaveFailsOnUnwritableDir(testState *testing.T) {
	file := filepath.Join(testState.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		testState.Fatal(err)
	}
	if _, err := (Store{Dir: file}).Record("x", at(0, true), 1); err == nil {
		testState.Fatal("want an error")
	}
}

func TestName(testState *testing.T) {
	if got := Name("myapp", "prod"); got != "myapp-prod-backup" {
		testState.Errorf("got %q", got)
	}
}
