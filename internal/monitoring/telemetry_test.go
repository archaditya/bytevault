package monitoring

import (
	"testing"
	"time"
)

func TestTelemetryWindowedRPSAndErrors(t *testing.T) {
	tracker := NewTelemetryTracker()

	// Record 60 successful requests
	for i := 0; i < 60; i++ {
		tracker.Record("/api/v1/files", 200, 10*time.Millisecond)
	}

	// Record 4 server errors (500)
	for i := 0; i < 4; i++ {
		tracker.Record("/api/v1/files", 500, 20*time.Millisecond)
	}

	// Record 6 client errors (400)
	for i := 0; i < 6; i++ {
		tracker.Record("/api/v1/auth/login", 401, 5*time.Millisecond)
	}

	mockQueueDepths := map[string]int64{
		"email":            2,
		"media_processing": 5,
	}

	snapshot := tracker.GetSnapshot(nil, mockQueueDepths)

	if snapshot.TotalRequests != 70 {
		t.Errorf("expected 70 total requests, got %d", snapshot.TotalRequests)
	}

	if snapshot.WindowRequests != 70 {
		t.Errorf("expected 70 window requests, got %d", snapshot.WindowRequests)
	}

	if snapshot.Success2xx != 60 {
		t.Errorf("expected 60 2xx requests, got %d", snapshot.Success2xx)
	}

	if snapshot.ServerErr5xx != 4 {
		t.Errorf("expected 4 5xx errors, got %d", snapshot.ServerErr5xx)
	}

	if snapshot.CurrentRPS <= 0 {
		t.Errorf("expected positive CurrentRPS, got %f", snapshot.CurrentRPS)
	}

	// 4 / 70 = 5.71%
	if snapshot.ErrorRatePct < 5.0 || snapshot.ErrorRatePct > 6.0 {
		t.Errorf("expected error rate around 5.7%%, got %f", snapshot.ErrorRatePct)
	}

	if snapshot.QueueDepths["media_processing"] != 5 {
		t.Errorf("expected queue depth 5 for media_processing, got %d", snapshot.QueueDepths["media_processing"])
	}
}

func TestLatencyAndErrorsExpireWhenWindowIsIdle(t *testing.T) {
	tracker := NewTelemetryTracker()
	now := time.Now()
	tracker.startTime = now
	tracker.now = func() time.Time { return now }
	tracker.Record("/api/v1/slow", 500, 500*time.Millisecond)
	initial := tracker.GetSnapshot(nil)
	if initial.Latency.SampleCount != 1 || initial.Latency.P95 != 500 || initial.ErrorRatePct != 100 {
		t.Fatalf("unexpected initial snapshot: %+v", initial)
	}
	now = now.Add(61 * time.Second)
	idle := tracker.GetSnapshot(nil)
	if idle.Latency.SampleCount != 0 || idle.Latency.P95 != 0 || idle.WindowRequests != 0 || idle.ErrorRatePct != 0 || len(idle.SlowRoutes) != 0 {
		t.Fatalf("expired requests still affect current telemetry: %+v", idle)
	}
	if idle.TotalRequests != 1 || idle.ServerErr5xx != 1 {
		t.Fatal("lifetime counts were lost")
	}
	tracker.Record("/api/v1/fast", 200, 5*time.Millisecond)
	fresh := tracker.GetSnapshot(nil)
	if fresh.Latency.P95 != 5 || fresh.Latency.SampleCount != 1 || fresh.SlowRoutes[0].Route != "/api/v1/fast" {
		t.Fatalf("old latency contaminated fresh requests: %+v", fresh)
	}
}

func TestLatencyWindowUsesBoundedRecentSamples(t *testing.T) {
	tracker := NewTelemetryTracker()
	tracker.Record("/api/v1/old-slow", 200, time.Second)
	for i := 0; i < maxSampleWindow; i++ {
		tracker.Record("/api/v1/fast", 200, 10*time.Millisecond)
	}
	snapshot := tracker.GetSnapshot(nil)
	if snapshot.Latency.SampleCount != maxSampleWindow || snapshot.Latency.Max != 10 {
		t.Fatalf("unexpected ring buffer: %+v", snapshot.Latency)
	}
	if len(snapshot.SlowRoutes) != 1 || snapshot.SlowRoutes[0].MaxMs != 10 {
		t.Fatalf("stale routes in recent samples: %+v", snapshot.SlowRoutes)
	}
}

func TestSlowRouteAttribution(t *testing.T) {
	tracker := NewTelemetryTracker()
	tracker.Record("/api/v1/files", 200, 500*time.Millisecond)
	tracker.Record("/api/v1/files", 200, 100*time.Millisecond)
	tracker.Record("/api/v1/auth/refresh", 200, 20*time.Millisecond)
	snapshot := tracker.GetSnapshot(nil)
	if len(snapshot.SlowRoutes) != 2 {
		t.Fatalf("unexpected routes: %+v", snapshot.SlowRoutes)
	}
	slow := snapshot.SlowRoutes[0]
	if slow.Route != "/api/v1/files" || slow.Count != 2 || slow.AvgMs != 300 || slow.MaxMs != 500 {
		t.Fatalf("wrong slow-route attribution: %+v", slow)
	}
}
