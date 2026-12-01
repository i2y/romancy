# Temporal compatibility

`temporalcompat` serves Temporal's `WorkflowService` over gRPC on top of
romancy, so that unmodified Temporal SDKs run against a SQL database instead
of a Temporal cluster. Its reference is **Temporal server v1.28.1 with its
default dynamic config**, as seen by the Go SDK v1.52.0. The goal is the
server's behavior, not just its API: the same responses and errors, and the
same histories, event for event, including event IDs, attributes and the
order of events written by concurrent requests.

This page lists what is not implemented and where the behavior still
differs. Anything not listed here is meant to behave as the server does; a
difference is a bug.

## How compatibility is checked

- **Hand-driven tests.** The `*_test.go` files drive the RPCs the way an SDK
  does, often with a "hand worker" that polls and responds itself, and
  compare the histories with what the server writes. Each behavior was read
  from the v1.28.1 server source.
- **Ported server tests.** The `srv_*_test.go` files port tests from the
  server's own functional test suite.
- **Scenarios.** `internal/scenarios` runs the same workflows against a
  Temporal CLI dev server and against `temporalcompat`, then diffs the
  histories. They run on a SQLite file by default, and with `-db` on an
  empty PostgreSQL or MySQL database. The other tests run on SQLite only.
- **Third-party suites.** The Temporal integration tests of Google's Agent
  Development Kit pass against it.

## Deployment model

A frontend serves **one namespace** (`Options.Namespace`, `default` unless
set). Server settings that change behavior are `Options` fields named after
the server's dynamic config keys, with the server's defaults: history and
blob size limits, pending command limits, update limits, the buffered event
limits, eager workflow start, and so on. A negative value turns a limit off.

Each task queue is a romancy workflow (`temporal/<queue>`), and each run is
an instance of it. A process runs the executions of the task queues listed
in `Options.TaskQueues`. A run is driven by one process at a time: the one
holding the run's lock, which it claims from the database. Workflow and
activity tasks wait in the memory of that process.

### Several processes

Signals, cancel and terminate requests, updates, starts and history reads
work from any process: they go through the database. The task queue itself
does not span processes:

- A worker's poll gets only the tasks of runs that the process it is
  connected to drives. Completions and heartbeats by task token must reach
  that same process; elsewhere they fail with `NotFound`.
- A poll for the workflow tasks of a queue missing from the process's
  `Options.TaskQueues` never gets one there. The process logs a warning,
  once per queue.
- A query is answered by a worker polling the queue on the process that
  received it, from the run's recorded history.
- Reading the history from another process does not show the events of a
  workflow task in flight. Neither can that process read the pages of such
  a task.
- A terminate sent from another process writes the run's recorded events,
  then the terminated event. The task in flight is not failed with
  `FORCE_CLOSE_COMMAND`, and the inputs it was carrying are lost.
- When a process stops, the workflow and activity tasks in flight on it are
  lost. Another process claims its runs: at once after a graceful shutdown,
  or once the run's lease (the app's `WithStaleLockTimeout`, 5 minutes by
  default) expires after a crash. It then replays each run and schedules the
  next task again.
- The history limit checks of a request on another process do not count the
  inputs that the driving process has not recorded yet.

Two layouts are meant to work:

1. **Embedded.** Every process lists the same task queues and runs its own
   SDK workers in-process. Runs spread over the processes through claiming.
   A run's activities run only on the process that drives the run. This is
   the layout the tests and the scenarios use.
2. **One frontend.** A single process serves the task queues over
   `Frontend.Serve`, and workers in other processes connect to it. That
   process is a single point of failure. This layout is untested: the tests
   dial `Serve` only from the Go SDK in the same process, and no other SDK
   language, nor Temporal's CLI or Web UI, has been tried.

Several frontends behind a load balancer for the same task queue **do not
work**: completions reach the wrong process. A run whose process has no
connected worker stays stuck without any error.

## Not implemented

RPCs that a v1.28.1 server serves and `temporalcompat` answers with
`Unimplemented`:

| Area | RPCs |
| --- | --- |
| Nexus | `PollNexusTaskQueue`, `RespondNexusTaskCompleted`, `RespondNexusTaskFailed` |
| Worker Deployments | `DescribeWorkerDeployment`, `ListWorkerDeployments`, `DeleteWorkerDeployment`, `DescribeWorkerDeploymentVersion`, `DeleteWorkerDeploymentVersion`, `SetWorkerDeploymentCurrentVersion`, `SetWorkerDeploymentRampingVersion`, `UpdateWorkerDeploymentVersionMetadata`, `UpdateWorkflowExecutionOptions` |
| Activity operations | `PauseActivity`, `UnpauseActivity`, `ResetActivity`, `UpdateActivityOptions` |
| Namespaces | `UpdateNamespace`, `DeprecateNamespace` |

Also not implemented:

- **Version routing.** Tasks are not routed by build ID or deployment. The
  version-set and rule-based versioning APIs are refused as on a server
  with the default config. The worker version stamps that the server
  records are recorded.
- **Reset**'s post-reset operation `UpdateWorkflowOptions` (refused with
  `Unimplemented`).
- **Describe** does not report `AutoResetPoints`.
- **TLS and authorization.** The frontend serves without TLS and authorizes
  every request, as a server with the default config does. The server's TLS
  settings, authorizer and claim mapper have no counterpart.
- The `BuildIds` and `BinaryChecksums` search attributes are reserved but
  not maintained.

RPCs that a v1.28.1 server does not have either (standalone activities,
standalone Nexus operations, workflow pause, worker configuration, and
other newer APIs) answer `Unimplemented` as the server does.

## Known differences

**History limits.** The size and count limits terminate a run, as on the
server, when a change would take its history past them. Every request that
changes a run checks them, and so does every change the run's driver makes:

- a workflow task's start, completion, failure and timeouts;
- an activity task's start;
- a timer that fires, an activity that times out, a child's close, and a
  signal or cancel request from another workflow;
- the outcome of a command that reaches another execution: a child's start,
  or the record of a signal or cancel request the run sent. As on the
  server, a child started before its record broke a limit is still reached
  by the parent close policy.

Some checks are missing:

- Inputs that arrive while a worker has the workflow task are not checked.
  The server buffers them and their check counts nothing new; only the
  started event's bytes could make the check fail. This includes the
  outcomes of a task's commands when the next task started in the
  completion's response.
- Inputs that the driver takes at its first look after a restart are not
  checked.

The server's mutable state size limit has no counterpart.

**History pages** hold 256 events. The server ends a page at the end of a
write batch, so its pages can hold a few more.

**Reset** refuses a reset point inside an event batch only where the
history shows the batch.

**Eager workflow start** returns the first task only when the process that
receives the start serves the task queue and drives the new run. Otherwise
the start succeeds and the task is queued.
