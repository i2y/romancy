package temporalcompat_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// TestRoundRowsStoreBinaryHistory: a run's round rows carry their events
// as proto binary in a JSON string, and a process restart replays them.
func TestRoundRowsStoreBinaryHistory(t *testing.T) {
	t.Parallel()
	const wfName = "binary-history-workflow"
	const actName = "binary-history-activity"
	const wfID = "binary-history"
	act := func(context.Context) (string, error) { return "activity", nil }
	wf := func(ctx workflow.Context) (string, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 5 * time.Second})
		var activityResult string
		if err := workflow.ExecuteActivity(ctx, actName).Get(ctx, &activityResult); err != nil {
			return "", err
		}
		var signal string
		workflow.GetSignalChannel(ctx, "finish").Receive(ctx, &signal)
		return activityResult + ":" + signal, nil
	}
	register := func(reg worker.Registry) {
		registerWorkflow(reg, wfName, wf)
		registerActivity(reg, actName, act)
	}

	dir := t.TempDir()
	e := newEnvIn(t, dir, nil, worker.Options{}, register)
	run := startWorkflow(t, e, client.StartWorkflowOptions{ID: wfID}, wfName)
	runID := run.GetRunID()
	waitForCondition(t, "two recorded rounds", 10*time.Second, func() (bool, error) {
		rows, _, err := e.app.Storage().GetHistoryPaginated(context.Background(), runID, 0, 1000)
		if err != nil {
			return false, err
		}
		rounds := 0
		for _, row := range rows {
			if strings.HasPrefix(row.ActivityID, "round:") {
				rounds++
			}
		}
		return rounds >= 2, nil
	})
	e.stop()

	e = newEnvIn(t, dir, nil, worker.Options{}, register)
	ctx, cancel := rpcCtx(5 * time.Second)
	if err := e.client.SignalWorkflow(ctx, wfID, runID, "finish", "signal"); err != nil {
		cancel()
		t.Fatalf("signal after the restart: %v", err)
	}
	cancel()
	var out string
	if err := getWorkflowResult(t, e.client.GetWorkflow(context.Background(), wfID, runID), &out); err != nil {
		t.Fatalf("workflow result after the restart: %v", err)
	}
	if out != "activity:signal" {
		t.Fatalf("result = %q, want activity:signal", out)
	}
	history := collectHistory(t, e.client, wfID, runID)

	rows, more, err := e.app.Storage().GetHistoryPaginated(context.Background(), runID, 0, 1000)
	if err != nil {
		t.Fatalf("read the run's romancy history: %v", err)
	}
	if more {
		t.Fatal("the run has more romancy history rows than the test read")
	}
	type roundRow struct {
		K       int             `json:"k"`
		History json.RawMessage `json:"history"`
	}
	var rounds []roundRow
	for _, row := range rows {
		if !strings.HasPrefix(row.ActivityID, "round:") {
			continue
		}
		var round roundRow
		if err := json.Unmarshal(row.EventData, &round); err != nil {
			t.Fatalf("decode %s: %v", row.ActivityID, err)
		}
		rounds = append(rounds, round)
	}
	if len(rounds) < 3 {
		t.Fatalf("%d rounds recorded, want at least 3", len(rounds))
	}
	sort.Slice(rounds, func(i, j int) bool { return rounds[i].K < rounds[j].K })

	roundEvents := make([]*historypb.HistoryEvent, 0, len(history))
	for _, round := range rounds {
		if len(round.History) == 0 || round.History[0] != '"' {
			t.Fatalf("round %d history is %s, want a base64 JSON string", round.K, round.History)
		}
		var encoded string
		if err := json.Unmarshal(round.History, &encoded); err != nil {
			t.Fatalf("round %d history is not a JSON string: %v", round.K, err)
		}
		binary, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatalf("round %d history is not base64: %v", round.K, err)
		}
		var h historypb.History
		if err := proto.Unmarshal(binary, &h); err != nil {
			t.Fatalf("round %d history is not proto binary: %v", round.K, err)
		}
		asProtojson, err := protojson.Marshal(&historypb.History{Events: h.Events})
		if err != nil {
			t.Fatalf("round %d as protojson: %v", round.K, err)
		}
		if len(encoded) >= len(asProtojson) {
			t.Fatalf("round %d history is %d bytes as base64, not shorter than %d bytes as protojson", round.K, len(encoded), len(asProtojson))
		}
		roundEvents = append(roundEvents, h.Events...)
	}
	if len(roundEvents)+1 != len(history) {
		t.Fatalf("the rounds carry %d events after event 1; the history read shows %d events", len(roundEvents), len(history))
	}
	for i, event := range roundEvents {
		if !proto.Equal(event, history[i+1]) {
			t.Fatalf("event %d from the rounds is\n%v\nwhile the history read shows\n%v", history[i+1].GetEventId(), event, history[i+1])
		}
	}
}
