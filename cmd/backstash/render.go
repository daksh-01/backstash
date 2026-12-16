package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"backstash/internal/alarm"
	"backstash/internal/config"
	"backstash/internal/report"
	"backstash/internal/run"
)

// finish alerts, prints the outcome and returns the exit code.
func (client *cli) finish(ctx context.Context, notifier run.Notifier, rep report.Report) int {
	// A fresh context: Ctrl-C or SIGTERM cancels ctx, and that failure still has to be reported.
	notificationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	notifier.Send(notificationCtx, rep, client.capture.Text())

	if rep.Err != nil {
		fmt.Fprintln(client.out, "FAILED:", rep.Err)
	}
	for _, targetItem := range rep.Targets {
		switch {
		case targetItem.Err != nil:
			fmt.Fprintf(client.out, "%s: FAILED: %v\n", targetItem.Kind, targetItem.Err)
		case targetItem.Name != "":
			fmt.Fprintf(client.out, "%s: %s (%s)\n", targetItem.Kind, targetItem.Name, targetItem.Size.String())
		default:
			fmt.Fprintf(client.out, "%s: ok\n", targetItem.Kind)
		}
		if targetItem.Pruned > 0 {
			fmt.Fprintf(client.out, "  removed %d old backup(s)\n", targetItem.Pruned)
		}
		if targetItem.Note != "" {
			fmt.Fprintf(client.out, "  warning: %s\n", targetItem.Note)
		}
	}
	if rep.Failed() {
		return 1
	}
	return 0
}

func (client *cli) validate(ctx context.Context, appName string) int {
	cfg, err := config.Load(client.dir)
	if err != nil {
		fmt.Fprintln(client.out, "FAIL config:", err)
		return 1
	}
	fmt.Fprintf(client.out, "ok   config (%d app(s) in %s)\n", len(cfg.Apps), client.dir)

	var apps []*config.App
	if appName != "" {
		targetApp, err := cfg.Lookup(appName, client.env)
		if err != nil {
			fmt.Fprintln(client.out, "FAIL", err)
			return 1
		}
		apps = []*config.App{targetApp}
	} else {
		for _, key := range slices.Sorted(maps.Keys(cfg.Apps)) {
			apps = append(apps, cfg.Apps[key])
		}
	}

	failed := false
	for _, targetApp := range apps {
		fmt.Fprintf(client.out, "\n%s\n", targetApp.Key())
		deps, sec, err := client.open(ctx, cfg, targetApp)
		if err != nil {
			fmt.Fprintln(client.out, "FAIL secrets:", err)
			failed = true
			continue
		}
		store, err := run.NewStore(cfg, targetApp, sec)
		if err == nil {
			deps.Store = store
		}
		checks := deps.Validate(ctx, sec, nil)
		if err != nil {
			checks = append(checks, run.Check{Name: "bucket client", Err: err})
		}
		for _, checkItem := range checks {
			if checkItem.Err != nil {
				fmt.Fprintf(client.out, "FAIL %s: %v\n", checkItem.Name, checkItem.Err)
				failed = true
			} else {
				fmt.Fprintf(client.out, "ok   %s\n", checkItem.Name)
			}
		}
	}
	if failed {
		return 1
	}
	return 0
}

// alarms prints the backup-failure alarm of every configured app. It reads only local state.
func (client *cli) alarms() int {
	cfg, err := config.Load(client.dir)
	if err != nil {
		return client.fail(err)
	}
	store := alarm.Store{Dir: cfg.Host.AlarmStateDir()}
	writer := tabwriter.NewWriter(client.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "ALARM\tSTATE\tSINCE\tLAST RUN\tTOPICS")
	for _, key := range slices.Sorted(maps.Keys(cfg.Apps)) {
		app := cfg.Apps[key]
		name := alarm.Name(app.Name, app.Environment)
		topics := cfg.AlarmTopics(app)
		if len(topics) == 0 {
			fmt.Fprintf(writer, "%s\t-\t-\t-\t(no alarm_topics)\n", name)
			continue
		}
		status, loadErr := store.Load(name)
		if loadErr != nil {
			fmt.Fprintln(client.errw, "warning:", loadErr)
		}
		since, last := "-", "-"
		if !status.Since.IsZero() {
			since = status.Since.UTC().Format(time.RFC3339)
		}
		if n := len(status.Datapoints); n > 0 {
			last = status.Datapoints[n-1].String()
		}
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n", name, status.State, since, last, strings.Join(topics, ","))
	}
	if err := writer.Flush(); err != nil {
		return client.fail(err)
	}
	return 0
}

// gate prints the answer of `backup --require-fresh`: one line per target, exit 1 if any is stale.
// It never goes through the notifier, so it cannot touch alarms, heartbeats or metrics.
func (client *cli) gate(rep report.Report) int {
	if rep.Err != nil {
		fmt.Fprintln(client.errw, "FAILED:", rep.Err)
		return 1
	}
	for _, targetItem := range rep.Targets {
		if targetItem.Err != nil {
			fmt.Fprintf(client.out, "%s: STALE: %v\n", targetItem.Kind, targetItem.Err)
		} else {
			fmt.Fprintf(client.out, "%s: fresh: %s\n", targetItem.Kind, targetItem.Name)
		}
	}
	if rep.Failed() {
		return 1
	}
	return 0
}
