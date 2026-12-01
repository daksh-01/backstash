// Package alarm turns a stream of backup outcomes into alarm states, the way a CloudWatch alarm
// turns metric datapoints into OK / ALARM. Each app/env has one alarm. It goes to ALARM when the
// last Threshold backups all failed and back to OK on the next successful backup. Only a state
// change is worth a notification, so repeated failures while already in ALARM stay quiet.
package alarm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// State is where an alarm is.
type State string

const (
	OK               State = "OK"
	Alarm            State = "ALARM"
	InsufficientData State = "INSUFFICIENT_DATA" // not enough backups yet to judge
)

// keep is how many datapoints are remembered beyond the threshold, for `backstash alarms`.
const keep = 10

// Datapoint is the outcome of one backup run.
type Datapoint struct {
	Time   time.Time `json:"time"`
	Failed bool      `json:"failed"`
	Detail string    `json:"detail,omitempty"` // e.g. "redis: NOAUTH ..." on failure
}

func (point Datapoint) String() string {
	result := "ok"
	if point.Failed {
		result = "failed"
	}
	return fmt.Sprintf("%s (%s)", result, point.Time.UTC().Format("02/01/06 15:04:05"))
}

// Status is the persisted alarm for one app/env.
type Status struct {
	Name       string      `json:"name"`
	State      State       `json:"state"`
	Since      time.Time   `json:"since"`
	Reason     string      `json:"reason,omitempty"`
	Datapoints []Datapoint `json:"datapoints"` // newest last
}

// Change is a state transition caused by one datapoint.
type Change struct {
	Name       string
	From, To   State
	Reason     string
	Time       time.Time
	Threshold  int
	Datapoints []Datapoint // the datapoints the decision looked at, newest first
}

// Notify reports whether subscribers hear about this change: entering ALARM, or recovering from
// it. Leaving INSUFFICIENT_DATA for OK (the first good backup ever) is not news.
func (change Change) Notify() bool {
	return change.To == Alarm || (change.From == Alarm && change.To == OK)
}

// Name is the alarm name for an app/env, e.g. "myapp-prod-backup".
func Name(app, env string) string { return app + "-" + env + "-backup" }

// Evaluate adds point to status and returns the new status and, if the state changed, the change.
// threshold is the number of consecutive failed backups that raises the alarm (minimum 1).
func Evaluate(status Status, point Datapoint, threshold int) (Status, *Change) {
	threshold = max(threshold, 1)
	if status.State == "" {
		status.State = InsufficientData
	}
	status.Datapoints = append(slices.Clone(status.Datapoints), point)
	if extra := len(status.Datapoints) - max(threshold, keep); extra > 0 {
		status.Datapoints = status.Datapoints[extra:]
	}
	window := lastN(status.Datapoints, threshold)

	next, reason := status.State, ""
	switch {
	case !point.Failed:
		next = OK
		reason = fmt.Sprintf("Threshold Crossed: %s not all failed backups, below the threshold (%s).", describe(window), thresholdText(threshold))
	case len(window) == threshold && allFailed(window):
		next = Alarm
		reason = fmt.Sprintf("Threshold Crossed: %s failed backups, reaching the threshold (%s).", describe(window), thresholdText(threshold))
	}
	if next == status.State {
		return status, nil
	}
	change := &Change{Name: status.Name, From: status.State, To: next, Reason: reason, Time: point.Time, Threshold: threshold, Datapoints: window}
	status.State, status.Since, status.Reason = next, point.Time, reason
	return status, change
}

// thresholdText is "1 failed backup" or "3 consecutive failed backups".
func thresholdText(threshold int) string {
	if threshold == 1 {
		return "1 failed backup"
	}
	return fmt.Sprintf("%d consecutive failed backups", threshold)
}

// lastN returns up to n of the newest datapoints, newest first.
func lastN(points []Datapoint, n int) []Datapoint {
	out := slices.Clone(points[max(0, len(points)-n):])
	slices.Reverse(out)
	return out
}

func allFailed(points []Datapoint) bool {
	return !slices.ContainsFunc(points, func(point Datapoint) bool { return !point.Failed })
}

// describe renders "2 datapoints [failed (...), failed (...)] were" like the CloudWatch reason.
func describe(points []Datapoint) string {
	parts := make([]string, len(points))
	for index, point := range points {
		parts[index] = point.String()
	}
	if len(points) == 1 {
		return fmt.Sprintf("1 datapoint [%s] was", parts[0])
	}
	return fmt.Sprintf("%d datapoints [%s] were", len(points), strings.Join(parts, ", "))
}

// Store keeps one JSON file per alarm in a private directory.
type Store struct{ Dir string }

func (store Store) path(name string) string { return filepath.Join(store.Dir, name+".json") }

// Load returns the saved status, or a fresh INSUFFICIENT_DATA one if there is none.
func (store Store) Load(name string) (Status, error) {
	fresh := Status{Name: name, State: InsufficientData}
	raw, err := os.ReadFile(store.path(name))
	if errors.Is(err, fs.ErrNotExist) {
		return fresh, nil
	}
	if err != nil {
		return fresh, err
	}
	var status Status
	if err := json.Unmarshal(raw, &status); err != nil {
		// A corrupt file must not wedge alerting forever: start over and say so.
		return fresh, fmt.Errorf("alarm state %s is unreadable, starting fresh: %w", store.path(name), err)
	}
	status.Name = name
	return status, nil
}

// Save writes status atomically (temp file and rename), 0600 in a 0700 directory.
func (store Store) Save(status Status) error {
	if err := os.MkdirAll(store.Dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(store.Dir, "."+status.Name+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), store.path(status.Name))
}

// Record evaluates point against the saved alarm, saves the result and returns any change.
func (store Store) Record(name string, point Datapoint, threshold int) (*Change, error) {
	status, loadErr := store.Load(name)
	status, change := Evaluate(status, point, threshold)
	if err := store.Save(status); err != nil {
		return change, errors.Join(loadErr, err)
	}
	return change, loadErr
}
