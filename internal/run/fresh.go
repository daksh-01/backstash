package run

import (
	"context"
	"fmt"
	"path"
	"time"

	"backstash/internal/config"
	"backstash/internal/report"
	"backstash/internal/retention"
)

// Fresh is a gate, not a backup: every selected target must already have a stored backup newer than
// maxAge. The report fails for the targets that do not, so a deploy can run `backup --require-fresh 10m
// || backup --label predeploy` and reuse a recent cron backup. It writes nothing and sends no alerts.
func (deps *Deps) Fresh(ctx context.Context, only []config.Kind, maxAge time.Duration) report.Report {
	rep := report.New(report.ActionBackup, deps.App.Name, deps.App.Environment)
	rep.Silent = true
	kinds, err := deps.kinds(only)
	if err != nil {
		rep.Err = err
		return rep
	}
	for _, kind := range kinds {
		res := report.Target{Kind: kind}
		objs, err := deps.Store.List(ctx, deps.prefix(kind))
		if err != nil {
			res.Err = err
			rep.Targets = append(rep.Targets, res)
			continue
		}
		ours := objs[:0:0]
		for _, obj := range objs {
			if retention.IsBackupName(path.Base(obj.Key)) {
				ours = append(ours, obj)
			}
		}
		latest := newest(ours, 1)
		switch {
		case len(latest) == 0:
			res.Err = fmt.Errorf("no backup found under %s", deps.prefix(kind))
		case deps.now().Sub(latest[0].Modified) > maxAge:
			res.Err = fmt.Errorf("newest backup %s is %s old (limit %s)", path.Base(latest[0].Key),
				deps.now().Sub(latest[0].Modified).Round(time.Second), maxAge)
		default:
			res.Name, res.Size = path.Base(latest[0].Key), report.ByteSize(latest[0].Size)
		}
		rep.Targets = append(rep.Targets, res)
	}
	return rep
}
