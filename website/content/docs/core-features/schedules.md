---
title: "Schedules"
weight: 9
---

A schedule starts runs of a workflow at the times of a cron expression or a fixed interval. It can be paused, resumed, triggered, updated and deleted while it runs.

A schedule is durable because it is itself one instance of the built-in workflow `romancy.schedule`. The instance keeps the schedule's state as its input and calls `Recur` after every change, so its history stays small and any worker sharing the database can continue it after a restart. `romancy.schedule` is registered automatically on every app.

## Creating a schedule

```go
err := romancy.CreateSchedule(ctx, app, romancy.Schedule{
    ID:       "nightly-report",
    Workflow: "report",
    Input:    ReportInput{Tenant: "example"},
    Cron:     "0 2 * * *",
    TimeZone: "Asia/Tokyo",
})
```

`ID` is unique among live schedules and can be at most 200 bytes. `Workflow` is the registered workflow name. `Framework` is `FrameworkGo` by default; `FrameworkPython` and `FrameworkRuby` start rows for edda and shikibu workers. `Input` is serialized to JSON and used as the input of every run.

Exactly one of `Cron` and `Every` is required.

## Cron schedules

`Cron` takes five fields: minute, hour, day of month, month and day of week. A field is `*`, a number, a range (`1-5`), a list (`1,15`) or a step (`*/15`, `0-30/10`). Months and days of the week can also be names (`JAN`, `MON-FRI`, in any case), and day of week `0` and `7` are both Sunday. As in Vixie cron, when neither day field begins with `*` a day matches either of them; otherwise it must match both. The descriptors `@yearly` (or `@annually`), `@monthly`, `@weekly`, `@daily` (or `@midnight`) and `@hourly` stand for the usual expressions. Expressions with seconds, `@every` and extensions such as `L`, `W`, `#` or `H` are rejected.

`TimeZone` is the IANA time zone in which the cron fields are read; empty means UTC. At daylight-saving changes, a local time that occurs twice fires once, at its first occurrence, and a local time that is skipped fires at the moment the clocks jump past it.

```go
romancy.CreateSchedule(ctx, app, romancy.Schedule{
    ID:       "weekday-open",
    Workflow: "open_shop",
    Cron:     "0 9 * * MON-FRI",
    TimeZone: "America/New_York",
})
```

## Interval schedules

`Every` fires at the instants `Unix epoch + Offset + k*Every` for whole numbers `k`. It must be at least one second. `Offset` must be in `[0, Every)` and can shift the sequence without changing the interval.

```go
romancy.CreateSchedule(ctx, app, romancy.Schedule{
    ID:       "refresh",
    Workflow: "refresh_cache",
    Every:    10 * time.Minute,
    Offset:   90 * time.Second,
})
```

`TimeZone` belongs to cron schedules and cannot be combined with `Every`; `Offset` cannot be combined with `Cron`.

## Runs and overlap policies

Each fire starts a new workflow instance. The run ID is deterministic:

```text
{schedule ID}-{fire time in UTC as time.RFC3339Nano}
```

Because the ID is deterministic, the same fire cannot be started twice. `TriggerSchedule` uses the trigger time as the fire time and marks the run as triggered.

A run starts at its fire time, give or take a little. SQLite and MySQL compare times to the second, so there a run can start up to about a second late. The schedule waits for its next fire time like any receive timeout, which the leader's timeout loop fires: when the schedule's instance last ran on another worker, the loop sees the new deadline at its next wake, at the latest after `WithMessageCheckInterval` (5s by default).

While an earlier run is still running, the overlap policy decides what a new fire does:

- `OverlapSkip` (the default, also `""`): count the fire in `Skipped` and start nothing.
- `OverlapBufferOne`: keep one fire waiting and start it when the running runs have ended; further fires are skipped.
- `OverlapAllowAll`: start the fire anyway, so several runs can overlap.
- `OverlapCancelOther`: keep the fire waiting and request cancellation of the running runs. Cancellation uses the ordinary workflow cancellation path, so the runs' compensations run. The waiting fire starts only after those runs have ended; further fires replace it and count as skipped.

The schedule watches its runs with monitors. `Running` is the schedule's most recent knowledge: runs of another runtime can be noticed by the periodic sweep rather than immediately.

## Catch-up

If a worker is down when fires come due, the schedule does not start one run for every missed fire when it comes back. Only the latest due fire can start; the earlier due fires are counted in `Missed`.

`CatchupWindow` limits how late that latest fire may start. Zero means no limit. Otherwise the window must be at least ten seconds; a latest fire older than the window is also counted in `Missed`.

## Pause, resume, trigger, update and delete

`PauseSchedule` stops automatic starts. Fires that come while the schedule is paused start nothing and count as neither missed nor skipped. `ResumeSchedule` continues from the time of the resume, so the pause does not create a catch-up burst. Both accept a free-text note, visible in `DescribeSchedule` — useful for recording why the schedule is paused.

`TriggerSchedule` starts one run immediately, whatever the overlap policy and even while the schedule is paused.

`UpdateSchedule` replaces the definition of the same schedule ID. Later runs use the new workflow input and timing. Changing the definition also continues timing from the update rather than catching up the old definition's fires.

`DeleteSchedule` cancels the schedule's own workflow and returns once the schedule is gone. Runs it already started keep running. The ID can then be used again.

`PauseSchedule`, `ResumeSchedule`, `UpdateSchedule` and `TriggerSchedule` return after the schedule has applied the control and stored the state that has it. A `DescribeSchedule` call after one of them returns shows the change. These calls wait for the schedule's answer, so pass a context with a deadline when the wait must be bounded:

```go
controlCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
defer cancel()
err := romancy.PauseSchedule(controlCtx, app, "nightly-report", "deploying")
```

If the schedule ends before answering, they return `ErrScheduleNotFound`; a rejected update returns an error matching `ErrRequestRejected`. `CreateSchedule` and `DeleteSchedule` are synchronous as described above.

## Inspecting schedules

`DescribeSchedule` returns the definition as last applied and the state as of the schedule's last iteration:

```go
desc, err := romancy.DescribeSchedule(ctx, app, "nightly-report")
if err != nil {
    // errors.Is(err, romancy.ErrScheduleNotFound)
}
fmt.Println(desc.NextFires) // up to five upcoming fire times; empty while paused
fmt.Println(desc.Running)   // runs the schedule believes are still running
fmt.Println(desc.Recent)    // the last ten runs, oldest first
fmt.Println(desc.Skipped, desc.Missed)
```

`ListSchedules` returns all live schedules ordered by ID. Creating a schedule whose ID is already live fails with `ErrScheduleExists`; operations on a missing or deleted schedule fail with `ErrScheduleNotFound`.

## Runs of other runtimes

A schedule with `FrameworkPython` or `FrameworkRuby` creates instances with that framework, so workers of edda or shikibu that share the database run them. When the schedule input is nil, a run of another runtime receives `{}` because those runtimes pass input as keyword arguments; a Go run receives `null`. Runs of other frameworks have no Go source hash.

## Reserved names

edda and shikibu have schedules of their own, under their own prefixes (`edda.schedule`, `shikibu.schedule`). A schedule belongs to the runtime that created it, and only that runtime's functions control it.

The `romancy.` prefix is reserved for the framework, for both channel names and actor names. Schedule control uses the `romancy.schedule` channel, the schedule instance ID `romancy.schedule:{id}:{uuid}`, and the actor name `romancy.schedule:{id}`. Applications should not use names with this prefix.
