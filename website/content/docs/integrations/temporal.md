---
title: "Temporal Compatibility"
weight: 4
---

The `temporalcompat` package serves Temporal's `WorkflowService` over gRPC on top of a Romancy app. Unmodified Temporal SDK workers and clients then run on Romancy's SQL database (SQLite, PostgreSQL or MySQL) instead of a Temporal cluster.

Its reference is **Temporal server v1.28.1 with its default dynamic config**, as the Go SDK v1.52.0 sees it. The goal is the server's behavior, not just its API: the same responses and errors, and the same histories, including event IDs, attributes and the order of events that concurrent requests write.

{{< callout type="warning" >}}
`temporalcompat` is experimental. It has been checked mainly with the Go SDK. Its tests run on SQLite. On PostgreSQL 16 and MySQL 8.0, only the Quick Start below and the scenarios ([How Compatibility Is Checked](#how-compatibility-is-checked)) have been run. The frontend has no TLS and no authorization, like a server with the default config, so serve it only on a trusted network.
{{< /callout >}}

## Quick Start

The workflow and the activity are ordinary Temporal code. Only the client options point at Romancy.

```go
package main

import (
	"context"
	"log"
	"time"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/temporalcompat"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

func Greet(ctx context.Context, name string) (string, error) {
	return "hello " + name, nil
}

func GreetingWorkflow(ctx workflow.Context, name string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var greeting string
	err := workflow.ExecuteActivity(ctx, Greet, name).Get(ctx, &greeting)
	return greeting, err
}

func main() {
	ctx := context.Background()

	// A Romancy app with the frontend of the "greetings" task queue.
	app := romancy.NewApp(romancy.WithDatabase("workflow.db"))
	fe := temporalcompat.New(app, temporalcompat.Options{TaskQueues: []string{"greetings"}})
	fe.Start() // before app.Start
	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
	defer func() { _ = app.Shutdown(ctx) }()
	defer fe.Stop()

	// The Temporal SDK, unchanged.
	c, err := client.Dial(fe.ClientOptions(client.Options{}))
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()

	w := worker.New(c, "greetings", worker.Options{})
	w.RegisterWorkflow(GreetingWorkflow)
	w.RegisterActivity(Greet)
	if err := w.Start(); err != nil {
		log.Fatal(err)
	}
	defer w.Stop()

	run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: "greeting-1", TaskQueue: "greetings"},
		GreetingWorkflow, "romancy")
	if err != nil {
		log.Fatal(err)
	}
	var greeting string
	if err := run.Get(ctx, &greeting); err != nil {
		log.Fatal(err)
	}
	log.Println(greeting) // hello romancy
}
```

- `temporalcompat.New` registers the Romancy workflows of the task queues, so call it before `app.Start`.
- `fe.ClientOptions` points client options at the frontend in the same process. `worker.New` takes that client as it is.
- The frontend logs every workflow task at the info level. Pass `Options.Logger` to change that.

## Serving Other Processes

`fe.Serve` serves the same gRPC services on a listener, for clients and workers in other processes or other SDK languages:

```go
lis, err := net.Listen("tcp", "127.0.0.1:7233")
if err != nil {
	log.Fatal(err)
}
go fe.Serve(lis) // after fe.Start
```

They connect as they would to a Temporal server, with `HostPort` set to that address and the namespace `default` (or `Options.Namespace`).

## How It Runs

- Each task queue is a Romancy workflow (`temporal/<queue>`), and each Temporal run is an instance of it. The run ID is the instance ID.
- A process drives the runs of the task queues in its `Options.TaskQueues`. A run is driven by one process at a time: the one that holds its lock, which it claims from the database. Workflow and activity tasks wait in the memory of that process.
- Signals, cancel and terminate requests, updates, starts and history reads work from any process, because they go through the database. A worker's poll, though, gets only the tasks of the runs that the process it is connected to drives.

Two layouts work:

1. **Embedded.** Every process lists the same task queues and runs its own SDK workers in process. Runs spread over the processes through claiming.
2. **One frontend.** A single process serves the task queues, and workers in any SDK language connect to it. That process is a single point of failure.

Several frontends behind a load balancer for the same task queue do not work, because completions reach the wrong process.

## Options

`temporalcompat.Options` sets the namespace (`default` unless set), the task queues, the logger and the search attributes. Server settings that change behavior are fields named after the server's dynamic config keys, with the server's defaults. They cover the history and blob size limits, the pending command limits, the update limits, the buffered event limits, eager workflow start and more. A negative value turns a limit off.

## What Is Not Implemented

[`COMPATIBILITY.md`](https://github.com/i2y/romancy/blob/main/temporalcompat/COMPATIBILITY.md) is the full list of what is not implemented and of every known difference from the server. Anything it does not list is meant to behave as the server does, and a difference is a bug. In short:

- These RPCs answer `Unimplemented`:
  - Nexus task queues
  - Worker Deployments and `UpdateWorkflowExecutionOptions`
  - the activity pause, unpause, reset and options RPCs
  - `UpdateNamespace` and `DeprecateNamespace`
- Tasks are not routed by build ID or deployment.
- Describe does not report `AutoResetPoints`, and the `BuildIds` and `BinaryChecksums` search attributes are not maintained.
- There are no TLS settings, authorizer or claim mapper.

## How Compatibility Is Checked

- Hand-driven tests send the RPCs the way an SDK does, and compare the histories with what the server writes. Each behavior was read from the v1.28.1 server source.
- The `srv_*_test.go` tests are ports of tests from the server's functional test suite.
- `internal/scenarios` runs the same workflows against a Temporal CLI dev server and against `temporalcompat`, and diffs the histories. Its 12 scenarios include workers killed mid-run whose runs resume in another process. They pass on SQLite, PostgreSQL 16 and MySQL 8.0 (`-db` takes the URL of an empty database).
- The Temporal integration tests of Google's Agent Development Kit for Go pass against it.

## License and Trademark

Parts of `temporalcompat` are ported from the Temporal server, which is under the MIT license. See [`NOTICE.md`](https://github.com/i2y/romancy/blob/main/temporalcompat/NOTICE.md). Temporal is a trademark of Temporal Technologies Inc. Romancy is not affiliated with or endorsed by Temporal Technologies Inc.
