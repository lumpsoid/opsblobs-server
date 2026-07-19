package domain

// PullBounds are the injected limits that govern how a pull window is resolved:
// the default page size used when the client omits ?limit=, and the hard
// maximum a client may request. They are sourced from config at the HTTP seam
// (contract §3: thresholds are named and injected, not inlined).
type PullBounds struct {
	Default int
	Max     int
}

// PullWindow is a validated GET /ops window: a non-negative Since cursor and a
// Limit already clamped into the configured bounds. Build it with
// ResolvePullWindow; once constructed the store consumes it without re-checking
// (parse, don't validate). The fields are unexported so no caller can hand the
// store an unclamped window.
type PullWindow struct {
	since int64
	limit int
}

// ResolvePullWindow applies the pull-window policy to the raw query values:
// floor Since at 0, default the Limit when it is absent or non-positive, and
// clamp it to the configured maximum. This is the single home of that rule
// (contract §3); changing the bounds touches only this file.
func ResolvePullWindow(sinceRaw, limitRaw int64, b PullBounds) PullWindow {
	since := sinceRaw
	if since < 0 {
		since = 0
	}
	limit := int(limitRaw)
	if limit <= 0 {
		limit = b.Default
	}
	if limit > b.Max {
		limit = b.Max
	}
	return PullWindow{since: since, limit: limit}
}

// Since is the exclusive lower-bound cursor: the store returns ops with
// seq > Since.
func (w PullWindow) Since() int64 { return w.since }

// Limit is the maximum number of ops to return, already clamped into the
// configured [1, Max] range.
func (w PullWindow) Limit() int { return w.limit }
