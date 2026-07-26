package app

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// durationBuckets are the histogram bucket upper bounds (seconds), matching
// Prometheus's own client library defaults — fine granularity for the sub-100ms
// requests this single-node server mostly serves, with room up to 10s for slow
// blob transfers.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// routeLabel is the {method, path_group} pair shared by every metric below.
// path_group is r.Pattern (e.g. "GET /v1/vaults/{vaultId}/preflight") with the
// method prefix stripped — the pattern registered on the mux, not the literal
// request path, so cardinality is bounded by the number of routes rather than
// by vaultId/hash/username values seen in traffic. See pathGroup.
type routeLabel struct {
	method    string
	pathGroup string
}

type requestLabel struct {
	routeLabel
	status string
}

// histogram is a fixed-bucket, dependency-free approximation of a Prometheus
// histogram: bucket[i] holds a cumulative count of observations <= bound[i],
// matching the "le" semantics of the text-exposition format directly, so
// WriteText can emit bucket values as-is with no accumulation pass.
type histogram struct {
	buckets  []atomic.Int64
	sumNanos atomic.Int64
	count    atomic.Int64
}

func newHistogram() *histogram {
	return &histogram{buckets: make([]atomic.Int64, len(durationBuckets))}
}

func (h *histogram) observe(seconds float64) {
	for i, bound := range durationBuckets {
		if seconds <= bound {
			h.buckets[i].Add(1)
		}
	}
	h.sumNanos.Add(int64(seconds * 1e9))
	h.count.Add(1)
}

// metrics collects a small set of counters and histograms and renders them in
// Prometheus text-exposition format. All fields are safe for concurrent use;
// the maps are guarded by mu (written rarely, once per distinct label
// combination), the counters they hold are plain atomics.
type metrics struct {
	panics atomic.Int64

	mu        sync.Mutex
	requests  map[requestLabel]*atomic.Int64
	durations map[routeLabel]*histogram
	reqBytes  map[routeLabel]*atomic.Int64
	respBytes map[routeLabel]*atomic.Int64
}

func newMetrics() *metrics {
	return &metrics{
		requests:  make(map[requestLabel]*atomic.Int64),
		durations: make(map[routeLabel]*histogram),
		reqBytes:  make(map[routeLabel]*atomic.Int64),
		respBytes: make(map[routeLabel]*atomic.Int64),
	}
}

// pathGroup collapses a ServeMux match into a low-cardinality label: the
// pattern the request matched (e.g. "/v1/vaults/{vaultId}/preflight"), never
// the literal request path. Requests that matched no registered pattern (a
// plain 404) collapse to "unmatched" rather than the raw, attacker-controlled
// path.
func pathGroup(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		return pattern[i+1:]
	}
	return pattern
}

// recordRequest is called once per completed request with everything needed
// to update every metric. reqBytes is the request's declared Content-Length
// (negative/unknown is skipped, not recorded as zero).
func (m *metrics) recordRequest(method, pattern, status string, dur float64, reqBytes, respBytes int64) {
	if m == nil {
		return
	}
	rl := routeLabel{method: method, pathGroup: pathGroup(pattern)}

	m.mu.Lock()
	reqCounter, ok := m.requests[requestLabel{routeLabel: rl, status: status}]
	if !ok {
		reqCounter = &atomic.Int64{}
		m.requests[requestLabel{routeLabel: rl, status: status}] = reqCounter
	}
	hist, ok := m.durations[rl]
	if !ok {
		hist = newHistogram()
		m.durations[rl] = hist
	}
	respCounter, ok := m.respBytes[rl]
	if !ok {
		respCounter = &atomic.Int64{}
		m.respBytes[rl] = respCounter
	}
	var reqCounterPtr *atomic.Int64
	if reqBytes >= 0 {
		reqCounterPtr, ok = m.reqBytes[rl]
		if !ok {
			reqCounterPtr = &atomic.Int64{}
			m.reqBytes[rl] = reqCounterPtr
		}
	}
	m.mu.Unlock()

	reqCounter.Add(1)
	hist.observe(dur)
	respCounter.Add(respBytes)
	if reqCounterPtr != nil {
		reqCounterPtr.Add(reqBytes)
	}
}

func (m *metrics) incPanics() {
	if m == nil {
		return
	}
	m.panics.Add(1)
}

// WriteText renders every collected metric in Prometheus text-exposition
// format (version 0.0.4). Label sets are sorted for stable, diffable output.
func (m *metrics) WriteText(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()

	fmt.Fprintln(w, "# HELP http_requests_total Total number of HTTP requests.")
	fmt.Fprintln(w, "# TYPE http_requests_total counter")
	reqKeys := make([]requestLabel, 0, len(m.requests))
	for k := range m.requests {
		reqKeys = append(reqKeys, k)
	}
	sort.Slice(reqKeys, func(i, j int) bool { return requestLabelLess(reqKeys[i], reqKeys[j]) })
	for _, k := range reqKeys {
		fmt.Fprintf(w, "http_requests_total{method=%q,path_group=%q,status=%q} %d\n",
			k.method, k.pathGroup, k.status, m.requests[k].Load())
	}

	fmt.Fprintln(w, "# HELP http_request_duration_seconds Histogram of HTTP request duration in seconds.")
	fmt.Fprintln(w, "# TYPE http_request_duration_seconds histogram")
	durKeys := make([]routeLabel, 0, len(m.durations))
	for k := range m.durations {
		durKeys = append(durKeys, k)
	}
	sort.Slice(durKeys, func(i, j int) bool { return routeLabelLess(durKeys[i], durKeys[j]) })
	for _, k := range durKeys {
		h := m.durations[k]
		for i, bound := range durationBuckets {
			fmt.Fprintf(w, "http_request_duration_seconds_bucket{method=%q,path_group=%q,le=%q} %d\n",
				k.method, k.pathGroup, strconv.FormatFloat(bound, 'g', -1, 64), h.buckets[i].Load())
		}
		fmt.Fprintf(w, "http_request_duration_seconds_bucket{method=%q,path_group=%q,le=\"+Inf\"} %d\n",
			k.method, k.pathGroup, h.count.Load())
		fmt.Fprintf(w, "http_request_duration_seconds_sum{method=%q,path_group=%q} %s\n",
			k.method, k.pathGroup, strconv.FormatFloat(float64(h.sumNanos.Load())/1e9, 'f', -1, 64))
		fmt.Fprintf(w, "http_request_duration_seconds_count{method=%q,path_group=%q} %d\n",
			k.method, k.pathGroup, h.count.Load())
	}

	fmt.Fprintln(w, "# HELP http_request_bytes_total Total bytes received in request bodies, by declared Content-Length.")
	fmt.Fprintln(w, "# TYPE http_request_bytes_total counter")
	writeRouteCounters(w, "http_request_bytes_total", m.reqBytes)

	fmt.Fprintln(w, "# HELP http_response_bytes_total Total bytes written in response bodies.")
	fmt.Fprintln(w, "# TYPE http_response_bytes_total counter")
	writeRouteCounters(w, "http_response_bytes_total", m.respBytes)

	fmt.Fprintln(w, "# HELP panics_total Total number of panics recovered from HTTP handlers.")
	fmt.Fprintln(w, "# TYPE panics_total counter")
	fmt.Fprintf(w, "panics_total %d\n", m.panics.Load())
}

func writeRouteCounters(w io.Writer, name string, counters map[routeLabel]*atomic.Int64) {
	keys := make([]routeLabel, 0, len(counters))
	for k := range counters {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return routeLabelLess(keys[i], keys[j]) })
	for _, k := range keys {
		fmt.Fprintf(w, "%s{method=%q,path_group=%q} %d\n", name, k.method, k.pathGroup, counters[k].Load())
	}
}

func routeLabelLess(a, b routeLabel) bool {
	if a.method != b.method {
		return a.method < b.method
	}
	return a.pathGroup < b.pathGroup
}

func requestLabelLess(a, b requestLabel) bool {
	if a.routeLabel != b.routeLabel {
		return routeLabelLess(a.routeLabel, b.routeLabel)
	}
	return a.status < b.status
}
