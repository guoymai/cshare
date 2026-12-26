package cli

import (
	"testing"

	"cshare/internal/proto"
)

func TestRetrySpecsPicksOnlyFailures(t *testing.T) {
	view := proto.JobView{Tasks: []proto.Task{
		{Status: proto.StatusDone, TaskSpec: proto.TaskSpec{Cmd: "ok", Pool: "any", Retries: 1}},
		{Status: proto.StatusFailed, TaskSpec: proto.TaskSpec{Cmd: "fail", Pool: "arm64", BundleID: "abc", TimeoutSec: 30, Retries: 1, Label: "L1"}},
		{Status: proto.StatusTimeout, TaskSpec: proto.TaskSpec{Cmd: "slow", Pool: "any"}},
		{Status: proto.StatusLost, TaskSpec: proto.TaskSpec{Cmd: "lost", Pool: "any"}},
		{Status: proto.StatusCanceled, TaskSpec: proto.TaskSpec{Cmd: "canceled", Pool: "any"}},
	}}
	specs := retrySpecs(view, -1)
	if len(specs) != 3 {
		t.Fatalf("got %d specs, want 3: %+v", len(specs), specs)
	}
	if specs[0].Cmd != "fail" || specs[0].BundleID != "abc" || specs[0].TimeoutSec != 30 || specs[0].Retries != 1 || specs[0].Label != "L1" {
		t.Fatalf("failed task spec not preserved: %+v", specs[0])
	}
	if specs[1].Cmd != "slow" || specs[2].Cmd != "lost" {
		t.Fatalf("timeout/lost specs mismatch: %+v", specs)
	}

	// Override applies to every retried spec and is clamped to 20.
	specs = retrySpecs(view, 3)
	for _, sp := range specs {
		if sp.Retries != 3 {
			t.Fatalf("override not applied: %+v", sp)
		}
	}
	specs = retrySpecs(view, 99)
	for _, sp := range specs {
		if sp.Retries != 20 {
			t.Fatalf("override not clamped: %+v", sp)
		}
	}
}

func TestRetrySpecsNothingToRetry(t *testing.T) {
	view := proto.JobView{Tasks: []proto.Task{
		{Status: proto.StatusDone, TaskSpec: proto.TaskSpec{Cmd: "ok"}},
		{Status: proto.StatusCanceled, TaskSpec: proto.TaskSpec{Cmd: "c"}},
	}}
	if specs := retrySpecs(view, -1); len(specs) != 0 {
		t.Fatalf("expected no retry specs, got %+v", specs)
	}
}
