package monitoring

import (
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const maxSampleWindow = 1000
const WindowSeconds = 60

type SecondBucket struct {
	Timestamp int64
	Total     uint64
	Errors5xx uint64
	Errors4xx uint64
}

type RouteStat struct {
	Count           uint64  `json:"count"`
	Errors          uint64  `json:"errors"`
	TotalDurationMs float64 `json:"total_duration_ms"`
}

type latencySample struct {
	at     time.Time
	ms     float64
	route  string
	status int
}

type TelemetryTracker struct {
	mu           sync.RWMutex
	startTime    time.Time
	totalReqs    uint64
	success2xx   uint64
	clientErr4xx uint64
	serverErr5xx uint64
	durations    []latencySample
	durIndex     int
	routes       map[string]*RouteStat
	windowSlots  [WindowSeconds]SecondBucket
	now          func() time.Time
}

var GlobalTelemetry = NewTelemetryTracker()

func NewTelemetryTracker() *TelemetryTracker {
	return &TelemetryTracker{
		startTime: time.Now().UTC(),
		durations: make([]latencySample, 0, maxSampleWindow),
		routes:    make(map[string]*RouteStat),
		now:       time.Now,
	}
}

func (t *TelemetryTracker) Record(route string, status int, d time.Duration) {
	ms := float64(d.Microseconds()) / 1000.0

	atomic.AddUint64(&t.totalReqs, 1)
	if status >= 200 && status < 300 {
		atomic.AddUint64(&t.success2xx, 1)
	} else if status >= 400 && status < 500 {
		atomic.AddUint64(&t.clientErr4xx, 1)
	} else if status >= 500 {
		atomic.AddUint64(&t.serverErr5xx, 1)
	}

	now := t.now()
	nowSec := now.Unix()
	slotIdx := nowSec % WindowSeconds

	t.mu.Lock()
	defer t.mu.Unlock()

	// Update sliding window bucket
	bucket := &t.windowSlots[slotIdx]
	if bucket.Timestamp != nowSec {
		bucket.Timestamp = nowSec
		bucket.Total = 0
		bucket.Errors5xx = 0
		bucket.Errors4xx = 0
	}
	bucket.Total++
	if status >= 500 {
		bucket.Errors5xx++
	} else if status >= 400 {
		bucket.Errors4xx++
	}

	// Rolling circular buffer
	if route == "" {
		route = "unknown"
	}
	sample := latencySample{at: now, ms: ms, route: route, status: status}
	if len(t.durations) < maxSampleWindow {
		t.durations = append(t.durations, sample)
	} else {
		t.durations[t.durIndex] = sample
		t.durIndex = (t.durIndex + 1) % maxSampleWindow
	}

	// Route tracking
	if route == "" {
		route = "unknown"
	}
	stat, exists := t.routes[route]
	if !exists {
		stat = &RouteStat{}
		t.routes[route] = stat
	}
	stat.Count++
	stat.TotalDurationMs += ms
	if isRouteError(route, status) {
		stat.Errors++
	}
}

func isRouteError(route string, status int) bool {
	if status < 400 {
		return false
	}
	if status >= 500 {
		return true
	}
	// Normal auth renewals, session checks, and expected 404 resource probes are client lifecycle, not route failures
	if status == 401 || status == 403 {
		return false
	}
	if status == 404 && strings.Contains(route, "thumbnail") {
		return false
	}
	return true
}

type LatencyPercentiles struct {
	SampleCount   int     `json:"sample_count"`
	WindowSeconds int     `json:"window_seconds"`
	P50           float64 `json:"p50_ms"`
	P95           float64 `json:"p95_ms"`
	P99           float64 `json:"p99_ms"`
	Avg           float64 `json:"avg_ms"`
	Max           float64 `json:"max_ms"`
}

type DBPoolStats struct {
	TotalConns    int32 `json:"total_conns"`
	IdleConns     int32 `json:"idle_conns"`
	AcquiredConns int32 `json:"acquired_conns"`
	MaxConns      int32 `json:"max_conns"`
}

type SystemResources struct {
	AllocMB    float64 `json:"alloc_mb"`
	SysMB      float64 `json:"sys_mb"`
	Goroutines int     `json:"goroutines"`
	NumGC      uint32  `json:"num_gc"`
}

type RouteSummary struct {
	Route  string  `json:"route"`
	Count  uint64  `json:"count"`
	Errors uint64  `json:"errors"`
	AvgMs  float64 `json:"avg_ms"`
	MaxMs  float64 `json:"max_ms"`
}

type TelemetrySnapshot struct {
	UptimeSeconds  uint64             `json:"uptime_seconds"`
	TotalRequests  uint64             `json:"total_requests"`
	WindowRequests uint64             `json:"window_requests"`
	Success2xx     uint64             `json:"success_2xx"`
	ClientErr4xx   uint64             `json:"client_err_4xx"`
	ServerErr5xx   uint64             `json:"server_err_5xx"`
	ErrorRatePct   float64            `json:"error_rate_pct"`
	CurrentRPS     float64            `json:"current_rps"`
	QueueDepths    map[string]int64   `json:"queue_depths,omitempty"`
	Latency        LatencyPercentiles `json:"latency"`
	Resources      SystemResources    `json:"resources"`
	Database       DBPoolStats        `json:"database"`
	TopRoutes      []RouteSummary     `json:"top_routes"`
	SlowRoutes     []RouteSummary     `json:"slow_routes"`
}

func (t *TelemetryTracker) GetSnapshot(dbPool *pgxpool.Pool, queueDepths ...map[string]int64) TelemetrySnapshot {
	now := t.now()
	t.mu.RLock()
	durCopy := make([]float64, 0, len(t.durations))
	slowByRoute := make(map[string]*RouteSummary)
	for _, sample := range t.durations {
		age := now.Sub(sample.at)
		if age < 0 || age >= WindowSeconds*time.Second {
			continue
		}
		durCopy = append(durCopy, sample.ms)
		route := slowByRoute[sample.route]
		if route == nil {
			route = &RouteSummary{Route: sample.route}
			slowByRoute[sample.route] = route
		}
		route.Count++
		route.AvgMs += sample.ms
		if sample.ms > route.MaxMs {
			route.MaxMs = sample.ms
		}
		if isRouteError(sample.route, sample.status) {
			route.Errors++
		}
	}

	routesCopy := make([]RouteSummary, 0, len(t.routes))
	for r, s := range t.routes {
		avg := 0.0
		if s.Count > 0 {
			avg = s.TotalDurationMs / float64(s.Count)
		}
		routesCopy = append(routesCopy, RouteSummary{
			Route:  r,
			Count:  s.Count,
			Errors: s.Errors,
			AvgMs:  avg,
		})
	}

	nowSec := now.Unix()
	var windowTotal uint64
	var window5xx uint64
	for i := 0; i < WindowSeconds; i++ {
		b := t.windowSlots[i]
		if b.Timestamp > 0 && nowSec >= b.Timestamp && (nowSec-b.Timestamp) < WindowSeconds {
			windowTotal += b.Total
			window5xx += b.Errors5xx
		}
	}
	t.mu.RUnlock()

	uptime := uint64(now.Sub(t.startTime).Seconds())
	if uptime == 0 {
		uptime = 1
	}

	total := atomic.LoadUint64(&t.totalReqs)
	s5xx := atomic.LoadUint64(&t.serverErr5xx)
	s4xx := atomic.LoadUint64(&t.clientErr4xx)
	s2xx := atomic.LoadUint64(&t.success2xx)

	// Rolling 60-second window RPS
	rps := float64(windowTotal) / float64(WindowSeconds)
	if uptime < WindowSeconds && uptime > 0 {
		rps = float64(windowTotal) / float64(uptime)
	}

	// An idle recent window has no current errors; old failures must not linger.
	errRate := 0.0
	if windowTotal > 0 {
		errRate = (float64(window5xx) / float64(windowTotal)) * 100.0
	}

	var qDepths map[string]int64
	if len(queueDepths) > 0 {
		qDepths = queueDepths[0]
	}

	// Calculate latency percentiles
	lat := LatencyPercentiles{SampleCount: len(durCopy), WindowSeconds: WindowSeconds}
	if len(durCopy) > 0 {
		sort.Float64s(durCopy)
		n := len(durCopy)
		lat.P50 = durCopy[int(math.Ceil(float64(n)*0.50))-1]
		lat.P95 = durCopy[int(math.Ceil(float64(n)*0.95))-1]
		lat.P99 = durCopy[int(math.Ceil(float64(n)*0.99))-1]
		lat.Max = durCopy[n-1]

		sum := 0.0
		for _, v := range durCopy {
			sum += v
		}
		lat.Avg = sum / float64(n)
	}

	// Runtime memory
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	res := SystemResources{
		AllocMB:    float64(m.Alloc) / (1024 * 1024),
		SysMB:      float64(m.Sys) / (1024 * 1024),
		Goroutines: runtime.NumGoroutine(),
		NumGC:      m.NumGC,
	}

	// Database pool
	var dbStats DBPoolStats
	if dbPool != nil {
		stat := dbPool.Stat()
		dbStats = DBPoolStats{
			TotalConns:    stat.TotalConns(),
			IdleConns:     stat.IdleConns(),
			AcquiredConns: stat.AcquiredConns(),
			MaxConns:      stat.MaxConns(),
		}
	}

	// Sort top routes by count desc
	sort.Slice(routesCopy, func(i, j int) bool {
		return routesCopy[i].Count > routesCopy[j].Count
	})
	if len(routesCopy) > 10 {
		routesCopy = routesCopy[:10]
	}
	slowRoutes := make([]RouteSummary, 0, len(slowByRoute))
	for _, route := range slowByRoute {
		route.AvgMs /= float64(route.Count)
		slowRoutes = append(slowRoutes, *route)
	}
	sort.Slice(slowRoutes, func(i, j int) bool { return slowRoutes[i].MaxMs > slowRoutes[j].MaxMs })
	if len(slowRoutes) > 5 {
		slowRoutes = slowRoutes[:5]
	}

	return TelemetrySnapshot{
		UptimeSeconds:  uptime,
		TotalRequests:  total,
		WindowRequests: windowTotal,
		Success2xx:     s2xx,
		ClientErr4xx:   s4xx,
		ServerErr5xx:   s5xx,
		ErrorRatePct:   errRate,
		CurrentRPS:     rps,
		QueueDepths:    qDepths,
		Latency:        lat,
		Resources:      res,
		Database:       dbStats,
		TopRoutes:      routesCopy,
		SlowRoutes:     slowRoutes,
	}
}
