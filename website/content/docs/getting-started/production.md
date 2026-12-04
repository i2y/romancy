---
title: "Running in Production"
---

This page covers what to set up when Romancy runs as several worker processes on a platform that stops, restarts and replaces them, such as Kubernetes or Fly.io.

## Workers

Every process that calls `Start` is a worker. Workers coordinate only through the database: a worker runs an instance while it holds the instance's lock, and one worker at a time, the leader, runs timers, sweeps and the other periodic work.

Leave `WithWorkerID` unset to get a random ID for each process. If you set it, the ID names the worker in logs and hooks; processes that share an ID still hold their own locks.

## Shut down on the platform's signal

Romancy does not handle signals. Catch both SIGINT and SIGTERM, and call `Shutdown`:

```go
func main() {
	app := romancy.NewApp(
		romancy.WithDatabase(os.Getenv("DATABASE_URL")),
		romancy.WithShutdownTimeout(20*time.Second),
		// Let activities in progress finish for up to 15 seconds first.
		romancy.WithShutdownDrainTimeout(15*time.Second),
	)
	// Start with a context that the signal does not cancel: cancelling it
	// stops the workers without the steps of Shutdown below.
	if err := app.Start(context.Background()); err != nil {
		log.Fatal(err)
	}

	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-signals.Done()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := app.Shutdown(ctx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}
```

`Shutdown` does the following, in order:

1. It answers new CloudEvents with 503, and this worker starts no new runs.
2. With `WithShutdownDrainTimeout`, it drains first: an activity in progress can finish and be recorded, while a run that reaches new work stops there and hands its instance lock back.
3. It cancels the runs still in progress. Each run hands its instance lock back, and another worker continues the instance by replaying it. Activities that finished are not run again.
4. It stops the outbox relayer, which hands back the events it claimed and did not send.
5. It waits for the runs to end and for the events it already accepted to finish their delivery.
6. It releases the leader lock and closes the database.

All of this shares one deadline: the context you pass or `WithShutdownTimeout` (30 seconds by default), whichever ends first. If the deadline passes, `Shutdown` returns an error, and an activity that ignored the cancel keeps its instance locked until the lease runs out. So:

- Write activities that return when their context is cancelled: pass the context to HTTP calls and queries.
- With a drain, an activity can also watch `romancy.StopRequested(ctx)`, which closes when shutdown begins, and finish its current unit of work before the drain ends. See [Activities and shutdown](../core-features/workflows-activities.md#activities-and-shutdown).
- Keep the drain, when you use one, shorter than the shutdown deadline; runs cancelled after it still need time to hand their locks back.
- Keep the deadline shorter than the platform's grace period, so that the process exits before it is killed.

| Platform | Signal | Grace period before the process is stopped |
|----------|--------|---------------------------------------------|
| Kubernetes | SIGTERM | `terminationGracePeriodSeconds`, 30 s by default |
| Fly.io | `kill_signal`, SIGINT by default | `kill_timeout`, 5 s by default, at most 300 s |

On Fly.io the default 5 seconds is short. Set `kill_timeout = 30` in `fly.toml` and a deadline of about 25 seconds, as in the example above.

## How soon another worker takes over

After a graceful shutdown, the instances are unlocked at once:

- On PostgreSQL with LISTEN/NOTIFY, which is on by default there, the stopping worker notifies the others, and they claim the instances right away.
- Otherwise each worker finds them at its next poll. A busy worker polls every `WithWorkflowResumptionInterval` (1 second by default). An idle worker doubles its wait up to `WithMaxWorkflowResumptionInterval`, which is 32 seconds by default, plus up to 30% jitter. Lower the maximum to shorten the worst case.

After a crash, a kill or an out-of-memory exit, the locks stay until their lease runs out. The lease is `WithStaleLockTimeout`, 5 minutes by default, and a running worker renews it every fifth of that time. A shorter lease hands the instances over sooner, but it means more renewals, and a worker that stops for longer than the lease (a long GC pause, a paused VM) loses its instances to another worker. The stopped worker's database writes are then rejected, but the effects of its activities outside the database can happen twice.

A restarted process is a new lock holder even when it has the same worker ID, so it waits for the old leases like any other worker. With [`WithExclusiveWorkerID`](configuration.md#withexclusiveworkeridid), a process restarted with the same ID takes the old process's locks back as soon as it starts. Use it only with an ID that one process holds at a time, such as a Kubernetes pod name or a Fly Machine ID.

## Side effects happen at least once

An activity can run more than once: when it is retried, and on another worker when its run is cancelled at shutdown or lost in a crash. A shutdown drain (`WithShutdownDrainTimeout`) reduces these repeated calls at deploys: an activity that finishes during the drain is recorded and does not run again. It does not remove them, since an activity that does not finish in time has no recorded result. A transactional activity commits its database writes together with its recorded result, so those writes happen once. Calls to other systems, such as HTTP APIs, payments and email, are not rolled back. Send them an idempotency key that stays the same across these runs:

```go
info, _ := romancy.GetActivityInfo(ctx)
req.Header.Set("Idempotency-Key", info.IdempotencyKey)
```

See [Idempotency keys](../core-features/workflows-activities.md#activity-idempotency-keys).

## Keep a worker running

Timers, schedules, receive timeouts and the outbox relayer run inside the workers, so they stop when the platform stops idle machines. On Fly.io, `fly launch` writes `auto_stop_machines = "stop"` and `min_machines_running = 0`, which stops every machine of the app while no HTTP request comes in; a `Sleep` or a schedule then waits for the next request. Set `auto_stop_machines = "off"` for the machines that run workers, or keep some running with `min_machines_running` (it applies to the primary region only).

## Deploying new code

A rolling deploy needs no extra steps: any worker continues any instance by replaying its history with its own code. A change to the steps that running instances have already recorded needs [patching](../core-features/patching.md). If you register workflows with `WithWorkflowSourceHash`, a worker claims only the instances started with its version of the code, so keep a worker with the old code until those instances end.
