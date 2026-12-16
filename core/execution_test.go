package core

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
)

func TestExecutionObserverStatusesAndRoundTrip(t *testing.T) {
	obs := NewExecutionObserver([]string{"kb_exec", "kb_skip", "kb_fail", "kb_empty"})
	ctx := WithExecutionObserver(context.Background(), obs)
	if ObserverFromContext(ctx) != obs {
		t.Fatal("ObserverFromContext did not return attached observer")
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		obs.SetCapabilities("kb_exec", map[string]bool{"semantic": true, "rerank": true})
		obs.RecordRoute("kb_exec", RouteExecution{Route: "keyword", Status: ExecStatusExecuted, Count: IntPtr(4)})
		obs.RecordRoute("kb_exec", RouteExecution{Route: "semantic", Status: ExecStatusExecuted, Count: IntPtr(2)})
	}()
	go func() {
		defer wg.Done()
		obs.SetCapabilities("kb_skip", map[string]bool{"semantic": false})
		obs.RecordRoute("kb_skip", RouteExecution{Route: "semantic", Status: ExecStatusSkipped, Reason: "not_configured"})
	}()
	go func() {
		defer wg.Done()
		obs.SetCapabilities("kb_fail", map[string]bool{"semantic": true})
		obs.RecordRoute("kb_fail", RouteExecution{Route: "keyword", Status: ExecStatusExecuted, Count: IntPtr(1)})
		obs.RecordRoute("kb_fail", RouteExecution{Route: "semantic", Status: ExecStatusFailed, Reason: "backend_error", Code: "BACKEND_UNAVAILABLE"})
	}()
	wg.Wait()

	byKB := obs.ByKB([]string{"kb_exec", "kb_skip", "kb_fail", "kb_empty"})
	if byKB["kb_exec"].Status != ExecStatusExecuted {
		t.Fatalf("kb_exec status = %q, want executed", byKB["kb_exec"].Status)
	}
	if byKB["kb_skip"].Status != ExecStatusSkipped {
		t.Fatalf("kb_skip status = %q, want skipped", byKB["kb_skip"].Status)
	}
	if byKB["kb_fail"].Status != ExecStatusFailed {
		t.Fatalf("kb_fail status = %q, want failed", byKB["kb_fail"].Status)
	}
	if byKB["kb_empty"].Status != ExecStatusInsufficientRecord {
		t.Fatalf("kb_empty status = %q, want insufficient_record", byKB["kb_empty"].Status)
	}

	// Verify ExtractKBExecution works both in-memory and after JSON round-trip.
	strategy := map[string]any{"name": "+ask", "by_kb": byKB}
	ex, ok := ExtractKBExecution(strategy, "kb_fail")
	if !ok || ex.Status != ExecStatusFailed || len(ex.Routes) != 2 {
		t.Fatalf("in-memory ExtractKBExecution mismatch: ok=%v %+v", ok, ex)
	}
	var roundTripped map[string]any
	if err := json.Unmarshal([]byte(JSON(strategy)), &roundTripped); err != nil {
		t.Fatal(err)
	}
	ex2, ok := ExtractKBExecution(roundTripped, "kb_skip")
	if !ok || ex2.Status != ExecStatusSkipped || ex2.Routes[0].Reason != "not_configured" {
		t.Fatalf("JSON round-trip ExtractKBExecution mismatch: ok=%v %+v", ok, ex2)
	}
	if _, ok := ExtractKBExecution(map[string]any{"name": "+ask"}, "kb_exec"); ok {
		t.Fatal("legacy strategy without by_kb must report ok=false")
	}
}
