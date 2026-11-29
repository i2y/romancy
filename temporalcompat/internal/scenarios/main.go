// Command scenarios runs Temporal workflow code on romancy with the official
// Temporal Go SDK, unmodified: the SDK's client and worker connect to an
// in-process WorkflowService that romancy serves. The database is a SQLite
// file in the work directory, or with -db an empty PostgreSQL or MySQL
// database. With -temporal the same scenarios run against a Temporal server,
// for comparison.
//
//	scenarios scenarios [-only s1,s3b] [-dir DIR] [-db URL] [-temporal dev|HOST:PORT]
//	scenarios worker -db FILE|URL -code v1|v2|v2nover -id NAME [-temporal HOST:PORT]
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"google.golang.org/grpc"

	"github.com/i2y/romancy"
	"github.com/i2y/romancy/internal/storage"
	frontend "github.com/i2y/romancy/temporalcompat"
	"github.com/i2y/romancy/temporalcompat/internal/scenarios/flows"
)

const (
	taskQueue = "default"
	// crashAfterEnv names an activity type: the worker process exits right
	// after the server accepted the completion of an attempt of it. The
	// result is recorded; the workflow task that takes it has not run.
	crashAfterEnv = "SPIKE_CRASH_AFTER_ACTIVITY"
)

// appOptions are the romancy options of the spike's processes. A timer of a
// suspended execution is a Receive timeout on its inbox: the leader finds
// expired waits every messageCheckInterval (5s by default) and a worker
// resumes the run within workflowResumptionInterval (1s). The spike
// shortens both; SPIKE_ROMANCY_DEFAULT_INTERVALS=1 keeps the defaults.
func appOptions(db, id string) []romancy.Option {
	o := []romancy.Option{romancy.WithDatabase(db), romancy.WithWorkerID(id)}
	if os.Getenv("SPIKE_ROMANCY_DEFAULT_INTERVALS") == "" {
		o = append(o, romancy.WithMessageCheckInterval(200*time.Millisecond),
			romancy.WithWorkflowResumptionInterval(200*time.Millisecond))
	}
	return o
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: spike scenarios|worker ...")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "worker":
		runWorker(os.Args[2:])
	case "scenarios":
		runScenarios(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, "usage: spike scenarios|worker ...")
		os.Exit(2)
	}
}

// runWorker is a worker process: an ordinary Temporal worker, connected to
// romancy in this process (which runs the executions of the task queue) or
// to a Temporal server.
func runWorker(args []string) {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	db := fs.String("db", "", "SQLite file or database URL")
	code := fs.String("code", "v1", "code version: v1, v2, v2nover")
	id := fs.String("id", "w1", "worker ID")
	server := fs.String("temporal", "", "Temporal server host:port (default: romancy in this process)")
	_ = fs.Parse(args)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})).
		With("worker", *id, "code", *code)
	slog.SetDefault(logger)

	crash := &crashAfter{name: os.Getenv(crashAfterEnv), logger: logger}
	opts := client.Options{
		Identity: fmt.Sprintf("%d@%s", os.Getpid(), *id),
		Logger:   tlog.NewStructuredLogger(logger.With("sdk", "temporal")),
		ConnectionOptions: client.ConnectionOptions{DialOptions: []grpc.DialOption{
			grpc.WithChainUnaryInterceptor(sdkLog(logger), crash.unary),
		}},
	}
	var app *romancy.App
	var fe *frontend.Frontend
	if *server == "" {
		app = romancy.NewApp(appOptions(*db, *id)...)
		// The scenarios check runs that suspend while they wait for a timer:
		// never wait for a deadline in the process.
		fe = frontend.New(app, frontend.Options{TaskQueues: []string{taskQueue}, Logger: logger, WaitInProcess: time.Millisecond})
		fe.Start()
		opts = fe.ClientOptions(opts) // the only difference from a Temporal deployment
	} else {
		opts.HostPort = *server
	}

	c, err := client.Dial(opts)
	if err != nil {
		logger.Error("dial", "error", err)
		os.Exit(1)
	}
	w := worker.New(c, taskQueue, worker.Options{Interceptors: []interceptor.WorkerInterceptor{crash}})
	if err := flows.Register(w, *code); err != nil {
		logger.Error("register", "error", err)
		os.Exit(1)
	}
	if err := w.Start(); err != nil {
		logger.Error("worker start", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if app != nil {
		if err := app.Start(ctx); err != nil {
			logger.Error("start", "error", err)
			stop()
			os.Exit(1) //nolint:gocritic // stop() ran above
		}
	}
	logger.Info("worker ready", "pid", os.Getpid())
	fmt.Println("ready")
	<-ctx.Done()
	w.Stop()
	c.Close()
	if app != nil {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = app.Shutdown(sctx)
		fe.Stop()
	}
}

// sdkLog logs, as the worker sees them, the workflow tasks it polls and the
// histories it fetches (a sticky cache miss): the same lines on romancy and
// on a Temporal server.
func sdkLog(logger *slog.Logger) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		err := invoker(ctx, method, req, reply, cc, opts...)
		if err != nil {
			return err
		}
		switch r := reply.(type) {
		case *workflowservice.PollWorkflowTaskQueueResponse:
			if len(r.GetTaskToken()) == 0 {
				return nil
			}
			queue := "normal"
			if q, ok := req.(*workflowservice.PollWorkflowTaskQueueRequest); ok && q.GetTaskQueue().GetKind() == enumspb.TASK_QUEUE_KIND_STICKY {
				queue = "sticky"
			}
			evs := r.GetHistory().GetEvents()
			var first int64
			if len(evs) > 0 {
				first = evs[0].GetEventId()
			}
			logger.Info("sdk: workflow task polled", "wf", r.GetWorkflowExecution().GetWorkflowId(), "queue", queue,
				"attempt", r.GetAttempt(), "events", len(evs), "first", first, "started", r.GetStartedEventId())
		case *workflowservice.GetWorkflowExecutionHistoryResponse:
			if q, ok := req.(*workflowservice.GetWorkflowExecutionHistoryRequest); ok {
				logger.Info("sdk: history fetched", "wf", q.GetExecution().GetWorkflowId(), "events", len(r.GetHistory().GetEvents()))
			}
		}
		return nil
	}
}

// crashAfter exits the worker process right after the server accepted the
// completion of an activity named by crashAfterEnv: the same crash point on
// romancy (whose Respond RPCs return once the outcome is recorded) and on a
// Temporal server.
type crashAfter struct {
	interceptor.WorkerInterceptorBase
	name   string
	logger *slog.Logger
	armed  atomic.Bool
}

func (c *crashAfter) InterceptActivity(_ context.Context, next interceptor.ActivityInboundInterceptor) interceptor.ActivityInboundInterceptor {
	i := &crashActivity{c: c}
	i.Next = next
	return i
}

type crashActivity struct {
	interceptor.ActivityInboundInterceptorBase
	c *crashAfter
}

func (i *crashActivity) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (any, error) {
	res, err := i.Next.ExecuteActivity(ctx, in)
	if err == nil && i.c.name != "" && activity.GetInfo(ctx).ActivityType.Name == i.c.name {
		i.c.armed.Store(true)
	}
	return res, err
}

func (c *crashAfter) unary(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoker(ctx, method, req, reply, cc, opts...)
	if err == nil && c.armed.Load() && strings.HasSuffix(method, "/RespondActivityTaskCompleted") {
		c.logger.Warn("crash injection: exiting after the server accepted the completion", "activity", c.name)
		os.Exit(9)
	}
	return err
}

// --- harness ----------------------------------------------------------------

type proc struct {
	name   string
	cmd    *exec.Cmd
	log    string
	exited chan struct{}
}

type harness struct {
	dir, db, actLog string
	server          string // Temporal server host:port; "" runs on romancy
	app             *romancy.App
	fe              *frontend.Frontend
	dev             *testsuite.DevServer
	c               client.Client
	ctx             context.Context
}

// onTemporal is set when the scenarios run against a Temporal server: the
// checks of romancy's own state do not apply.
var onTemporal bool

func newHarness(dir, server, cliDir, db string) *harness {
	if db == "" {
		db = filepath.Join(dir, "spike.db")
	}
	h := &harness{dir: dir, db: db, actLog: filepath.Join(dir, "activities.log"), ctx: context.Background()}
	copts := client.Options{Identity: "harness", Logger: tlog.NewStructuredLogger(slog.Default())}
	switch server {
	case "":
		// The harness starts first and stays the leader: the leader handles
		// channel timeouts (the Receive timeouts that stand for timers).
		h.app = romancy.NewApp(appOptions(h.db, "harness")...)
		h.fe = frontend.New(h.app, frontend.Options{Logger: slog.Default()}) // runs no executions
		h.fe.Start()
		if err := h.app.Start(h.ctx); err != nil {
			panic(err)
		}
		h.c = must(client.Dial(h.fe.ClientOptions(copts)))
	case "dev":
		// The Temporal CLI's dev server, downloaded by the SDK's testsuite
		// into its own directory.
		if err := os.MkdirAll(cliDir, 0o755); err != nil { // the testsuite does not create it
			panic(err)
		}
		logf := must(os.Create(filepath.Join(dir, "devserver.log")))
		h.dev = must(testsuite.StartDevServer(h.ctx, testsuite.DevServerOptions{
			CachedDownload: testsuite.CachedDownload{DestDir: cliDir},
			ClientOptions:  &copts,
			LogLevel:       "warn",
			Stdout:         logf,
			Stderr:         logf,
		}))
		h.server, h.c = h.dev.FrontendHostPort(), h.dev.Client()
	default:
		copts.HostPort = server
		h.server, h.c = server, must(client.Dial(copts))
	}
	return h
}

func (h *harness) close() {
	h.c.Close()
	if h.app != nil {
		_ = h.app.Shutdown(context.Background())
		h.fe.Stop()
	}
	if h.dev != nil {
		_ = h.dev.Stop()
	}
}

func (h *harness) startWorker(name, code string, env []string) *proc {
	self, _ := os.Executable()
	p := &proc{name: name, log: filepath.Join(h.dir, name+".log"), exited: make(chan struct{})}
	args := []string{"worker", "-db", h.db, "-code", code, "-id", name}
	if h.server != "" {
		args = append(args, "-temporal", h.server)
	}
	p.cmd = exec.Command(self, args...)
	p.cmd.Env = append(append(os.Environ(), flows.ActivityLogEnv+"="+h.actLog, "SPIKE_STEP=2s"), env...)
	logf := must(os.Create(p.log))
	p.cmd.Stderr = logf
	stdout, _ := p.cmd.StdoutPipe()
	if err := p.cmd.Start(); err != nil {
		panic(err)
	}
	ready := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if sc.Text() == "ready" {
				close(ready)
			}
		}
		_ = p.cmd.Wait()
		_ = logf.Close()
		close(p.exited)
	}()
	select {
	case <-ready:
	case <-p.exited:
		panic("worker " + name + " exited during start; see " + p.log)
	case <-time.After(30 * time.Second):
		panic("worker " + name + " did not start")
	}
	return p
}

func (h *harness) kill(p *proc) {
	_ = p.cmd.Process.Kill()
	<-p.exited
}

func (h *harness) stop(p *proc) {
	select {
	case <-p.exited:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
	case <-time.After(20 * time.Second):
		h.kill(p)
	}
}

func (h *harness) waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

// start starts an execution through the Temporal client.
func (h *harness) start(id, wfType string, arg any) {
	must(h.c.ExecuteWorkflow(h.ctx, client.StartWorkflowOptions{ID: id, TaskQueue: taskQueue}, wfType, arg))
}

// tstatus is the Temporal status from DescribeWorkflowExecution.
func (h *harness) tstatus(id string) enumspb.WorkflowExecutionStatus {
	d, err := h.c.DescribeWorkflow(h.ctx, id, "")
	if err != nil {
		return enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED
	}
	return d.RawResponse.GetWorkflowExecutionInfo().GetStatus()
}

// rstatus is romancy's status of the instance.
func (h *harness) rstatus(id string) string {
	if h.app == nil {
		return "-"
	}
	runID, err := h.fe.CurrentRunID(h.ctx, id)
	if err != nil {
		return "unknown"
	}
	inst, err := h.app.Storage().GetInstance(h.ctx, runID)
	if err != nil || inst == nil {
		return "unknown"
	}
	return string(inst.Status)
}

func (h *harness) closed(id string) bool {
	s := h.tstatus(id)
	return s != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING && s != enumspb.WORKFLOW_EXECUTION_STATUS_UNSPECIFIED
}

func (h *harness) history(id string) []*historypb.HistoryEvent {
	it := h.c.GetWorkflowHistory(h.ctx, id, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var out []*historypb.HistoryEvent
	for it.HasNext() {
		e, err := it.Next()
		if err != nil {
			break
		}
		out = append(out, e)
	}
	return out
}

func (h *harness) rounds(id string) int {
	if h.app == nil {
		return 0
	}
	runID, err := h.fe.CurrentRunID(h.ctx, id)
	if err != nil {
		return 0
	}
	var n int
	st := h.app.Storage()
	_ = st.DB().QueryRowContext(h.ctx, storage.Rebind(st,
		`SELECT COUNT(*) FROM workflow_history WHERE instance_id = ? AND activity_id LIKE 'round:%'`), runID).Scan(&n)
	return n
}

// expireLease lets another romancy worker take the execution of a killed
// one at once, instead of after the lease runs out.
func (h *harness) expireLease(id string) {
	if h.fe != nil {
		must(0, h.fe.ExpireLease(h.ctx, id))
	}
}

// waitHandled waits until a workflow task completed after an event that
// contains sub: the workflow code has seen it.
func (h *harness) waitHandled(timeout time.Duration, id, sub string) bool {
	return h.waitFor(timeout, func() bool {
		seen := false
		for _, e := range h.history(id) {
			switch {
			case strings.Contains(frontend.DescribeEvent(e), sub):
				seen = true
			case seen && e.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED:
				return true
			}
		}
		return false
	})
}

// waitSuspended waits until romancy suspended the run on the inbox. On a
// Temporal server there is no run to suspend.
func (h *harness) waitSuspended(timeout time.Duration, id string) bool {
	if h.app == nil {
		return true
	}
	return h.waitFor(timeout, func() bool { return h.rstatus(id) == "waiting_for_message" })
}

// actLines are the activity (and workflow) log lines of one execution.
func (h *harness) actLines(id string) []string {
	data, _ := os.ReadFile(h.actLog)
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		if strings.Contains(l, " wf="+id+" ") {
			out = append(out, l)
		}
	}
	return out
}

func (h *harness) count(id, act, what string) int {
	n := 0
	for _, l := range h.actLines(id) {
		if strings.Contains(l, " act="+act+"(") && strings.Contains(l, " "+what) {
			n++
		}
	}
	return n
}

func (h *harness) attempts(id, act, what string) []string {
	var out []string
	re := regexp.MustCompile(`attempt=(\d+) pid=(\d+)`)
	for _, l := range h.actLines(id) {
		if strings.Contains(l, " act="+act+"(") && strings.Contains(l, " "+what) {
			if m := re.FindStringSubmatch(l); m != nil {
				out = append(out, m[1])
			}
		}
	}
	return out
}

var logPrefix = regexp.MustCompile(`^time=\S+ level=(\S+) `)

// driverLines are the frontend's log lines about one execution.
func driverLines(p *proc, id string) []string {
	data, _ := os.ReadFile(p.log)
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		if !strings.Contains(l, " wf="+id) || strings.Contains(l, " sdk=temporal") {
			continue
		}
		l = logPrefix.ReplaceAllString(l, "")
		l = strings.Replace(l, " wf="+id, "", 1)
		l = regexp.MustCompile(` worker=\S+ code=\S+`).ReplaceAllString(l, "")
		out = append(out, l)
	}
	return out
}

var actTime = regexp.MustCompile(`^(\d\d:\d\d:\d\d\.\d{3}) `)

// retryGap is the time from the start of attempt 1 of an activity to the
// start of attempt 2, from the activity log.
func (h *harness) retryGap(id, act string) time.Duration {
	at := func(n int) time.Time {
		for _, l := range h.actLines(id) {
			if strings.Contains(l, " act="+act+"(") && strings.Contains(l, fmt.Sprintf(" attempt=%d ", n)) && strings.HasSuffix(l, " start") {
				if m := actTime.FindStringSubmatch(l); m != nil {
					t, _ := time.Parse("15:04:05.000", m[1])
					return t
				}
			}
		}
		return time.Time{}
	}
	a, b := at(1), at(2)
	if a.IsZero() || b.IsZero() {
		return 0
	}
	return b.Sub(a)
}

// sdkPolls counts the workflow tasks a worker polled with the full history
// and with a partial one (sticky cache hit), and the histories it fetched.
func sdkPolls(lines []string) (full, partial, fetched int) {
	for _, l := range lines {
		switch {
		case strings.Contains(l, `msg="sdk: workflow task polled"`) && strings.Contains(l, " first=1 "):
			full++
		case strings.Contains(l, `msg="sdk: workflow task polled"`):
			partial++
		case strings.Contains(l, `msg="sdk: history fetched"`):
			fetched++
		}
	}
	return
}

var sdkPollLine = regexp.MustCompile(`^time=(\S+) .*msg="sdk: workflow task polled".* wf=(\S+) .*attempt=(\d+) `)

// polledAttempts lists the workflow task attempts a worker polled for an
// execution, with their times from the first: the server's retry pacing.
func polledAttempts(p *proc, id string) string {
	data, _ := os.ReadFile(p.log)
	var out []string
	var t0 time.Time
	for _, l := range strings.Split(string(data), "\n") {
		m := sdkPollLine.FindStringSubmatch(l)
		if len(m) < 4 || m[2] != id {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, m[1])
		if err != nil {
			continue
		}
		if t0.IsZero() {
			t0 = t
		}
		out = append(out, fmt.Sprintf("%s@%.1fs", m[3], t.Sub(t0).Seconds()))
	}
	return strings.Join(out, " ")
}

func countLines(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// --- reporting ----------------------------------------------------------------

type outcome struct {
	name, title string
	tstatus     enumspb.WorkflowExecutionStatus
	rstatus     string
	result      string
	checks      []check
	notes       []string
	act         []string
	driver      map[string][]string
	workers     []string
	history     []string
}

type check struct {
	desc string
	ok   bool
	na   bool // a check of romancy's state, on a Temporal server
}

func (o *outcome) check(desc string, ok bool) { o.checks = append(o.checks, check{desc: desc, ok: ok}) }
func (o *outcome) note(f string, a ...any)    { o.notes = append(o.notes, fmt.Sprintf(f, a...)) }

// rcheck is a check of romancy's own state: not applicable on a Temporal
// server.
func (o *outcome) rcheck(desc string, ok bool) {
	if onTemporal {
		o.checks = append(o.checks, check{desc: desc, ok: true, na: true})
		return
	}
	o.check(desc, ok)
}

func (o *outcome) rnote(f string, a ...any) {
	if !onTemporal {
		o.note(f, a...)
	}
}
func (o *outcome) passed() bool {
	for _, c := range o.checks {
		if !c.ok {
			return false
		}
	}
	return true
}

// finish collects the end state; result decodes the workflow's result with
// the SDK (WorkflowRun.Get) when the execution closed.
func (h *harness) finish(o *outcome, id string, result any, procs ...*proc) {
	o.tstatus, o.rstatus = h.tstatus(id), h.rstatus(id)
	if o.tstatus != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING && result != nil {
		ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
		err := h.c.GetWorkflow(ctx, id, "").Get(ctx, result)
		cancel()
		if err != nil {
			o.result = "error: " + err.Error()
		} else {
			b, _ := json.Marshal(result)
			o.result = string(b)
		}
	}
	o.act = h.actLines(id)
	o.driver = map[string][]string{}
	for _, p := range procs {
		o.workers = append(o.workers, p.name)
		o.driver[p.name] = driverLines(p, id)
	}
	for _, e := range h.history(id) {
		o.history = append(o.history, frontend.DescribeEvent(e))
	}
	dir := filepath.Join(h.dir, "history")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, id+".txt"), []byte(strings.Join(o.history, "\n")+"\n"), 0o644)
}

func (o *outcome) print() {
	fmt.Printf("\n=== %s: %s\n", o.name, o.title)
	fmt.Printf("status: temporal=%s romancy=%s\n", o.tstatus, o.rstatus)
	if o.result != "" {
		fmt.Printf("result: %s\n", o.result)
	}
	for _, c := range o.checks {
		mark := "ok  "
		switch {
		case c.na:
			mark = "n/a "
		case !c.ok:
			mark = "FAIL"
		}
		fmt.Printf("  [%s] %s\n", mark, c.desc)
	}
	for _, n := range o.notes {
		fmt.Printf("  note: %s\n", n)
	}
	fmt.Println("  activities:")
	for _, l := range o.act {
		fmt.Printf("    %s\n", l)
	}
	for _, w := range o.workers {
		fmt.Printf("  frontend log (%s):\n", w)
		for _, l := range o.driver[w] {
			fmt.Printf("    %s\n", l)
		}
	}
	fmt.Println("  temporal history (GetWorkflowHistory):")
	for _, e := range o.history {
		fmt.Printf("    %s\n", e)
	}
}

func hasEvent(history []string, sub string) bool {
	for _, e := range history {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

// --- scenarios ------------------------------------------------------------------

type scenario struct {
	name string
	run  func(h *harness) *outcome
}

func runScenarios(args []string) {
	fs := flag.NewFlagSet("scenarios", flag.ExitOnError)
	dir := fs.String("dir", "", "work directory (default: runs/<time>)")
	only := fs.String("only", "", "comma-separated scenario names")
	server := fs.String("temporal", "", `run against a Temporal server: "dev" (the CLI's dev server) or host:port`)
	cliDir := fs.String("cli-dir", ".temporal-cli", "where the testsuite downloads the Temporal CLI for -temporal dev")
	db := fs.String("db", "", "database of the harness and the workers, an empty one (default: spike.db in the work directory)")
	_ = fs.Parse(args)
	if *dir == "" {
		*dir = filepath.Join("runs", time.Now().Format("20060102-150405"))
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		panic(err)
	}
	abs, _ := filepath.Abs(*dir)
	fmt.Printf("work directory: %s\n", abs)
	slog.SetDefault(slog.New(slog.NewTextHandler(must(os.Create(filepath.Join(*dir, "harness.log"))), nil)))
	if *server != "" {
		onTemporal = true
		*cliDir, _ = filepath.Abs(*cliDir)
	}
	h := newHarness(*dir, *server, *cliDir, *db)
	defer h.close()
	if onTemporal {
		fmt.Printf("temporal server: %s\n", h.server)
	}

	all := []scenario{
		{"s1", s1}, {"s1b", s1b},
		{"s2", s2}, {"s3a", s3a}, {"s3b", s3b}, {"s3c", s3c}, {"s3d", s3d}, {"s3e", s3e},
		{"s4a", s4a}, {"s4d", s4d}, {"s4b", s4b},
		{"s5", s5},
	}
	var sel []string
	if *only != "" {
		sel = strings.Split(*only, ",")
	}
	var results []*outcome
	for _, sc := range all {
		if sel != nil && !slices.Contains(sel, sc.name) {
			continue
		}
		o := sc.run(h)
		o.print()
		results = append(results, o)
	}
	fmt.Println("\n=== summary")
	for _, o := range results {
		mark := "pass"
		if !o.passed() {
			mark = "FAIL"
		}
		fmt.Printf("  %-4s %-4s %-10s %s\n", mark, o.name, o.tstatus, o.title)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

var timeSuffix = regexp.MustCompile(`@[0-9.]+s$`)

func kinds(events []string) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, timeSuffix.ReplaceAllString(e, ""))
	}
	return out
}

var selectorOrder = []string{"signal:a", "timer", "activity:slow-done", "signal:b", "timer2"}

// s1: Selector over an activity, a timer and a signal (in-process wait), then
// over a timer and a signal with nothing running (the run suspends).
func s1(h *harness) *outcome {
	id := "s1"
	o := &outcome{name: id, title: "Selector: activity+timer+signal, then timer+signal while suspended"}
	w := h.startWorker("s1-w1", "v1", nil)
	defer h.stop(w)
	h.start(id, "SelectorWorkflow", flows.SelectorInput{ActivitySeconds: 4, TimerSeconds: 2, Timer2Seconds: 3})
	h.waitFor(15*time.Second, func() bool { return h.count(id, "Slow", "start") >= 1 })
	time.Sleep(time.Second)
	must(0, h.c.SignalWorkflow(h.ctx, id, "", "poke", "a"))
	h.waitHandled(30*time.Second, id, "ActivityTaskCompleted")
	suspended := h.waitSuspended(30*time.Second, id)
	time.Sleep(time.Second)
	must(0, h.c.SignalWorkflow(h.ctx, id, "", "poke", "b"))
	h.waitFor(60*time.Second, func() bool { return h.closed(id) })
	var ev []string
	h.finish(o, id, &ev, w)
	full, partial, fetched := sdkPolls(o.driver[w.name])
	o.check("Completed", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
	o.rcheck("romancy: completed", o.rstatus == "completed")
	o.check("events in order "+strings.Join(selectorOrder, ", "), slices.Equal(kinds(ev), selectorOrder))
	o.rcheck("the run suspended on the inbox in the second half", suspended)
	o.check("Slow ran once", h.count(id, "Slow", "start") == 1)
	o.check("sticky cache (as the worker saw it): only the first task carried the full history, no history fetched",
		full == 1 && partial >= 4 && fetched == 0)
	o.note("workflow tasks polled: %d with the full history, %d with a partial one (sticky); histories fetched: %d", full, partial, fetched)
	o.note("events with workflow.Now offsets: %s", strings.Join(ev, ", "))
	return o
}

// s1b: as s1, but the worker is killed during the activity after the signal
// and the timer were handled; another worker replays them from the rounds.
func s1b(h *harness) *outcome {
	id := "s1b"
	o := &outcome{name: id, title: "Selector: worker killed during the activity after signal+timer, resumed elsewhere"}
	w1 := h.startWorker("s1b-w1", "v1", nil)
	h.start(id, "SelectorWorkflow", flows.SelectorInput{ActivitySeconds: 6, TimerSeconds: 2, Timer2Seconds: 2})
	h.waitFor(15*time.Second, func() bool { return h.count(id, "Slow", "start") >= 1 })
	time.Sleep(time.Second)
	must(0, h.c.SignalWorkflow(h.ctx, id, "", "poke", "a"))
	handled := h.waitHandled(15*time.Second, id, "TimerFired")
	h.kill(w1)
	o.note("killed %s after the signal and the timer were handled: %v", w1.name, handled)
	h.expireLease(id)
	w2 := h.startWorker("s1b-w2", "v1", nil)
	defer h.stop(w2)
	h.waitHandled(60*time.Second, id, "ActivityTaskCompleted")
	suspended := h.waitSuspended(30*time.Second, id)
	time.Sleep(500 * time.Millisecond)
	must(0, h.c.SignalWorkflow(h.ctx, id, "", "poke", "b"))
	h.waitFor(60*time.Second, func() bool { return h.closed(id) })
	var ev []string
	h.finish(o, id, &ev, w1, w2)
	lines := o.driver[w2.name]
	gap := h.retryGap(id, "Slow")
	o.check("Completed", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED)
	o.rcheck("romancy: completed", o.rstatus == "completed")
	o.check("events in order "+strings.Join(selectorOrder, ", "), slices.Equal(kinds(ev), selectorOrder))
	o.rcheck("suspended on the inbox after the resume", suspended)
	o.check("Slow attempt 1 on w1 (killed), attempt 2 on w2", slices.Equal(h.attempts(id, "Slow", "start"), []string{"1", "2"}))
	o.check("attempt 2 started after attempt 1's StartToClose (12s) and the retry interval (1s)", gap >= 12*time.Second)
	o.rcheck("w2 replayed rounds 1-3", countLines(lines, "rounds=3") >= 1)
	o.check("w2's first workflow task carried the full history", strings.Contains(firstLine(lines, `msg="sdk: workflow task polled"`), " first=1 "))
	o.check("ActivityTaskStarted of Slow: attempt 2 after a StartToClose timeout", hasEvent(o.history, "ActivityTaskStarted(attempt 2, last failure: activity StartToClose timeout)"))
	o.note("attempt 2 of Slow started %s after attempt 1", gap.Round(100*time.Millisecond))
	o.note("events with workflow.Now offsets: %s", strings.Join(ev, ", "))
	return o
}

func firstLine(lines []string, sub string) string {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return l
		}
	}
	return ""
}

// orderRun runs OrderWorkflow on worker 1 (v1), stops worker 1 as told, and
// resumes on worker 2 with code2.
func orderRun(h *harness, id, code2, killDuring, crashAfter string) (o *outcome, w1, w2 *proc) {
	return orderRunType(h, "OrderWorkflow", id, code2, killDuring, crashAfter)
}

func orderRunType(h *harness, wfType, id, code2, killDuring, crashAfter string) (o *outcome, w1, w2 *proc) {
	o = &outcome{name: id}
	var env []string
	if crashAfter != "" {
		env = append(env, crashAfterEnv+"="+crashAfter)
	}
	w1 = h.startWorker(id+"-w1", "v1", env)
	h.start(id, wfType, "o-"+id)
	switch {
	case killDuring != "":
		h.waitFor(20*time.Second, func() bool { return h.count(id, killDuring, "start") >= 1 })
		time.Sleep(300 * time.Millisecond)
		h.kill(w1)
	case crashAfter != "":
		select {
		case <-w1.exited:
		case <-time.After(30 * time.Second):
			h.kill(w1)
		}
	}
	o.rnote("%s stopped after %d rounds", w1.name, h.rounds(id))
	h.expireLease(id)
	w2 = h.startWorker(id+"-w2", code2, nil)
	return o, w1, w2
}

// waitClosed waits for the execution to close: a lost attempt waits for its
// StartToClose timeout (12s) first.
func (h *harness) waitClosed(id string) {
	h.waitFor(60*time.Second, func() bool { return h.closed(id) })
}

func s2(h *harness) *outcome {
	id := "s2"
	o, w1, w2 := orderRun(h, id, "v1", "Reserve", "")
	h.waitClosed(id)
	h.stop(w2)
	var res string
	h.finish(o, id, &res, w1, w2)
	o.title = "worker killed during Reserve, resumed on another worker (same code)"
	o.check("Completed: reserved, charged-v1, shipped", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED && res == "reserved:o-s2 charged-v1 shipped")
	o.check("Reserve attempt 1 (killed) then attempt 2 (ran to the end)",
		slices.Equal(h.attempts(id, "Reserve", "start"), []string{"1", "2"}) && slices.Equal(h.attempts(id, "Reserve", "end"), []string{"2"}))
	o.check("ChargeV1 ran once", h.count(id, "ChargeV1", "start") == 1)
	o.check("history: ActivityTaskStarted(attempt 2) for Reserve", hasEvent(o.history, "ActivityTaskStarted(attempt 2"))
	o.check("attempt 2 started after attempt 1's StartToClose (12s)", h.retryGap(id, "Reserve") >= 12*time.Second)
	o.note("attempt 2 of Reserve started %s after attempt 1", h.retryGap(id, "Reserve").Round(100*time.Millisecond))
	return o
}

func s3a(h *harness) *outcome {
	id := "s3a"
	o, w1, w2 := orderRun(h, id, "v2", "Reserve", "")
	h.waitClosed(id)
	h.stop(w2)
	var res string
	h.finish(o, id, &res, w1, w2)
	o.title = "v1 killed during Reserve, resumed with v2 (GetVersion before the charge)"
	o.check("takes the new branch: charged-v2, version 1", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED && strings.Contains(res, "charged-v2 shipped (version 1)"))
	o.check("ChargeV1 never ran", h.count(id, "ChargeV1", "start") == 0)
	o.check("history has the version marker", hasEvent(o.history, "MarkerRecorded(Version)"))
	return o
}

func s3b(h *harness) *outcome {
	id := "s3b"
	o, w1, w2 := orderRun(h, id, "v2", "ChargeV1", "")
	h.waitClosed(id)
	h.stop(w2)
	var res string
	h.finish(o, id, &res, w1, w2)
	o.title = "v1 killed during ChargeV1, resumed with v2 (GetVersion before the charge)"
	o.check("keeps the scheduled ChargeV1: charged-v1, DefaultVersion", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED && strings.Contains(res, "charged-v1 shipped (version -1)"))
	o.check("ChargeV2 never ran", h.count(id, "ChargeV2", "start") == 0)
	o.check("no version marker", !hasEvent(o.history, "MarkerRecorded"))
	return o
}

// s3c: the code changes without GetVersion. The SDK's replay finds the
// mismatch and fails the workflow task; the execution stays open, as on
// Temporal, until a worker with compatible code takes it.
func s3c(h *harness) *outcome {
	id := "s3c"
	o, w1, w2 := orderRun(h, id, "v2nover", "ChargeV1", "")
	o.title = "v1 killed during ChargeV1, resumed with ChargeV2 and no GetVersion; then v1 again"
	failed := h.waitFor(60*time.Second, func() bool {
		for _, e := range h.history(id) {
			if a := e.GetWorkflowTaskFailedEventAttributes(); a != nil && a.GetCause() == enumspb.WORKFLOW_TASK_FAILED_CAUSE_NON_DETERMINISTIC_ERROR {
				return true
			}
		}
		return false
	})
	time.Sleep(12 * time.Second) // let a silent attempt time out
	stillOpen := h.tstatus(id) == enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING
	h.stop(w2)
	h.expireLease(id)
	w3 := h.startWorker(id+"-w3", "v1", nil)
	h.waitClosed(id)
	h.stop(w3)
	var res string
	h.finish(o, id, &res, w1, w2, w3)
	o.check("the v2nover worker failed the task with NON_DETERMINISTIC_ERROR", failed)
	o.check("the execution stayed open (Running) while only v2nover ran", stillOpen)
	o.check("ChargeV2 never ran", h.count(id, "ChargeV2", "start") == 0)
	o.check("Ship did not run before the v1 worker came", firstPid(h.actLines(id), "Ship") == pidOf(w3))
	o.check("later attempts were transient (one WorkflowTaskFailed in the history)", countLines(o.history, "WorkflowTaskFailed") == 1)
	o.check("a v1 worker then completed it: charged-v1, shipped", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED && res == "reserved:o-s3c charged-v1 shipped")
	o.rnote("transient attempts timed out on %s: %d", w2.name, countLines(o.driver[w2.name], "msg=\"workflow task timed out"))
	o.note("workflow task attempts polled by %s (attempt@time from the first): %s", w2.name, polledAttempts(w2, id))
	o.note("workflow task attempts polled by %s: %s", w3.name, polledAttempts(w3, id))
	return o
}

// s3e: as s3c, but the task that receives the charge's result completes
// the workflow. The SDK does not compare commands with the history in a
// task that completes the workflow (outside the replayer), so the changed
// code completes with the recorded ChargeV1 result, as it would against a
// Temporal server.
func s3e(h *harness) *outcome {
	id := "s3e"
	o, w1, w2 := orderRunType(h, "QuickOrderWorkflow", id, "v2nover", "ChargeV1", "")
	h.waitClosed(id)
	h.stop(w2)
	var res string
	h.finish(o, id, &res, w1, w2)
	o.title = "as s3c with a two-step workflow: the completing task skips the SDK's nondeterminism check"
	o.check("completed by the v2nover code with the recorded ChargeV1 result", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED &&
		res == "reserved:o-s3e charged-v1")
	o.check("no WorkflowTaskFailed", !hasEvent(o.history, "WorkflowTaskFailed"))
	o.check("ChargeV2 never ran", h.count(id, "ChargeV2", "start") == 0)
	return o
}

func s3d(h *harness) *outcome {
	id := "s3d"
	o, w1, w2 := orderRun(h, id, "v2", "", "ChargeV1")
	h.waitClosed(id)
	h.stop(w2)
	var res string
	h.finish(o, id, &res, w1, w2)
	o.title = "v1 exits right after ChargeV1's attempt is recorded, resumed with v2"
	o.check("keeps ChargeV1: charged-v1, DefaultVersion", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED && strings.Contains(res, "charged-v1 shipped (version -1)"))
	o.check("ChargeV1 ran once (its recorded result is used)", h.count(id, "ChargeV1", "start") == 1)
	o.check("ChargeV2 never ran", h.count(id, "ChargeV2", "start") == 0)
	return o
}

// s4a: cancel during a heartbeating activity that the workflow waits for.
func s4a(h *harness) *outcome {
	id := "s4a"
	o := &outcome{name: id, title: "cancel during LongWorkHeartbeat (WaitForCancellation, cleanup in a disconnected context)"}
	w := h.startWorker("s4a-w1", "v1", nil)
	defer h.stop(w)
	h.start(id, "CancellableWorkflow", flows.CancelInput{WorkSeconds: 30, Heartbeat: true})
	h.waitFor(15*time.Second, func() bool { return h.count(id, "LongWorkHeartbeat", "start") >= 1 })
	time.Sleep(time.Second)
	sent := time.Now()
	must(0, h.c.CancelWorkflow(h.ctx, id, ""))
	h.waitFor(30*time.Second, func() bool { return h.closed(id) })
	took := time.Since(sent)
	var res string
	h.finish(o, id, &res, w)
	o.check("Canceled; Get returns a CanceledError", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED && strings.Contains(o.result, "canceled"))
	o.rcheck("romancy: cancelled", o.rstatus == "cancelled")
	o.check("LongWorkHeartbeat saw its context cancelled (via the heartbeat response)", h.count(id, "LongWorkHeartbeat", "cancelled") == 1)
	o.check("history: ActivityTaskCancelRequested then ActivityTaskCanceled", hasEvent(o.history, "ActivityTaskCancelRequested") &&
		hasEvent(o.history, "ActivityTaskCanceled"))
	o.check("Cleanup ran in the disconnected context", h.count(id, "Cleanup", "ran") == 1)
	o.check("AfterWork did not run", h.count(id, "AfterWork", "ran") == 0)
	o.note("cancel request to Canceled: %s", took.Round(10*time.Millisecond))
	return o
}

// s4d: cancel during an activity that does not heartbeat (TRY_CANCEL).
func s4d(h *harness) *outcome {
	id := "s4d"
	o := &outcome{name: id, title: "cancel during LongWork without heartbeats (TRY_CANCEL): the activity runs on"}
	w := h.startWorker("s4d-w1", "v1", nil)
	defer h.stop(w)
	h.start(id, "CancellableWorkflow", flows.CancelInput{WorkSeconds: 4})
	h.waitFor(15*time.Second, func() bool { return h.count(id, "LongWork", "start") >= 1 })
	time.Sleep(time.Second)
	must(0, h.c.CancelWorkflow(h.ctx, id, ""))
	h.waitFor(30*time.Second, func() bool { return h.closed(id) })
	canceledAt := time.Now()
	h.waitFor(10*time.Second, func() bool { return h.count(id, "LongWork", "end") >= 1 })
	time.Sleep(500 * time.Millisecond)
	var res string
	h.finish(o, id, &res, w)
	o.check("Canceled before LongWork ended", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED && h.count(id, "LongWork", "end") == 1)
	o.check("LongWork never saw a cancel and ran to the end", h.count(id, "LongWork", "cancelled") == 0)
	o.check("Cleanup ran", h.count(id, "Cleanup", "ran") == 1)
	o.check("history: CancelRequested, no close event for LongWork", hasEvent(o.history, "ActivityTaskCancelRequested") &&
		!hasEvent(o.history, "ActivityTaskCanceled") && countLines(o.history, "ActivityTaskCompleted") == 1)
	o.note("LongWork ended %s after the execution closed", time.Since(canceledAt).Round(100*time.Millisecond))
	return o
}

// s4b: terminate during a heartbeating activity.
func s4b(h *harness) *outcome {
	id := "s4b"
	o := &outcome{name: id, title: "terminate during LongWorkHeartbeat"}
	w := h.startWorker("s4b-w1", "v1", nil)
	defer h.stop(w)
	h.start(id, "CancellableWorkflow", flows.CancelInput{WorkSeconds: 6, Heartbeat: true})
	h.waitFor(15*time.Second, func() bool { return h.count(id, "LongWorkHeartbeat", "start") >= 1 })
	time.Sleep(time.Second)
	before := h.rounds(id)
	must(0, h.c.TerminateWorkflow(h.ctx, id, "", "operator"))
	time.Sleep(8 * time.Second) // longer than LongWorkHeartbeat would have run
	var res string
	h.finish(o, id, &res, w)
	var te *temporal.TerminatedError
	o.check("Terminated; Get returns a TerminatedError", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED && errors.As(getErr(h, id), &te))
	o.rcheck("romancy: cancelled", o.rstatus == "cancelled")
	o.check("LongWorkHeartbeat stopped (heartbeat answered NotFound)", h.count(id, "LongWorkHeartbeat", "cancelled") == 1 &&
		h.count(id, "LongWorkHeartbeat", "end") == 0)
	o.check("no workflow code ran after it: no Cleanup, no AfterWork", h.count(id, "Cleanup", "ran") == 0 && h.count(id, "AfterWork", "ran") == 0)
	o.rcheck("no round recorded after the terminate", h.rounds(id) == before)
	o.check("history ends with WorkflowExecutionTerminated", len(o.history) > 0 && strings.Contains(o.history[len(o.history)-1], "WorkflowExecutionTerminated"))
	return o
}

func pidOf(p *proc) string { return fmt.Sprint(p.cmd.Process.Pid) }

// firstPid is the pid of the first log line of an activity.
func firstPid(lines []string, act string) string {
	re := regexp.MustCompile(` pid=(\d+) `)
	for _, l := range lines {
		if strings.Contains(l, " act="+act+"(") {
			if m := re.FindStringSubmatch(l); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

func getErr(h *harness, id string) error {
	ctx, cancel := context.WithTimeout(h.ctx, 5*time.Second)
	defer cancel()
	return h.c.GetWorkflow(ctx, id, "").Get(ctx, nil)
}

// s5: a signal that arrives while the task that completes the workflow
// runs. The server fails that task (UNHANDLED_COMMAND) and the next one
// delivers the signal: it is not lost.
func s5(h *harness) *outcome {
	id := "s5"
	o := &outcome{name: id, title: "signal during the closing workflow task (UNHANDLED_COMMAND)"}
	w := h.startWorker("s5-w1", "v1", nil)
	defer h.stop(w)
	h.start(id, "SignalDrainWorkflow", 600)
	h.waitHandled(15*time.Second, id, "WorkflowExecutionStarted")
	h.waitSuspended(15*time.Second, id)
	must(0, h.c.SignalWorkflow(h.ctx, id, "", "poke", "a"))
	got := h.waitFor(15*time.Second, func() bool { return h.count(id, "workflow", "got a") >= 1 })
	must(0, h.c.SignalWorkflow(h.ctx, id, "", "poke", "b"))
	h.waitFor(30*time.Second, func() bool { return h.closed(id) })
	var res []string
	h.finish(o, id, &res, w)
	o.check("the workflow task holding signal a was seen", got)
	o.check("Completed with both signals [a b]", o.tstatus == enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED && slices.Equal(res, []string{"a", "b"}))
	o.check("history: WorkflowTaskFailed(UnhandledCommand)", hasEvent(o.history, "WorkflowTaskFailed(UnhandledCommand)"))
	return o
}
