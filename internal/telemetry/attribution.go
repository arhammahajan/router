package telemetry

import (
	"strings"
	"sync"
	"time"
)

const (
	defaultAttributionWindow     = 15 * time.Second
	defaultAttributionMaxEntries = 256
)

type pendingAttribution struct {
	provider  string
	keys      []string
	accountID string
	ts        time.Time
}

type pendingRecord struct {
	recordID string
	provider string
	keys     []string
	ts       time.Time
}

// AccountAttributor correlates asynchronous upstream account attribution events
// with recorded telemetry requests regardless of arrival order
// (attribution-before-record or record-before-attribution).
//
// It is thread-safe and provider-invariant: matching uses normalized provider
// name, case-insensitive model/alias/requestedModel keys (including the suffix
// after the last '/'), FIFO ordering, and a bounded ±window correlation window.
type AccountAttributor struct {
	mu             sync.Mutex
	window         time.Duration
	maxEntries     int
	pendingAttrs   []pendingAttribution
	pendingRecords []pendingRecord
}

// NewAccountAttributor constructs an AccountAttributor with the given
// correlation window (default 15s) and per-queue capacity (default 256).
func NewAccountAttributor(window time.Duration, maxEntries int) *AccountAttributor {
	if window <= 0 {
		window = defaultAttributionWindow
	}
	if maxEntries <= 0 {
		maxEntries = defaultAttributionMaxEntries
	}
	return &AccountAttributor{
		window:     window,
		maxEntries: maxEntries,
	}
}

// OfferAttribution records an upstream account attribution event.
//
// If an unattributed pending telemetry record matches (same provider, matching
// model/alias against record model/requestedModel or suffix after last '/',
// within ±window of ts), the oldest matching record is popped and its recordID
// is returned with ok=true so the caller can retroactively update account_id.
//
// Otherwise, the attribution is stored in the bounded pending attribution queue
// (evicting expired and oldest entries) for a subsequent ClaimForRecord call.
func (a *AccountAttributor) OfferAttribution(provider, model, alias, accountID string, ts time.Time) (matchedRecordID string, ok bool) {
	if a == nil {
		return "", false
	}
	acct := strings.TrimSpace(accountID)
	if acct == "" {
		return "", false
	}
	keys := buildModelKeys(model, alias)
	if len(keys) == 0 {
		return "", false
	}
	prov := normalizeAttrToken(provider)
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.pruneExpiredRecordsLocked(ts)
	for i, rec := range a.pendingRecords {
		if rec.provider != prov {
			continue
		}
		if !withinWindow(ts, rec.ts, a.window) {
			continue
		}
		if !keysOverlap(keys, rec.keys) {
			continue
		}
		matchedRecordID = rec.recordID
		copy(a.pendingRecords[i:], a.pendingRecords[i+1:])
		a.pendingRecords[len(a.pendingRecords)-1] = pendingRecord{}
		a.pendingRecords = a.pendingRecords[:len(a.pendingRecords)-1]
		return matchedRecordID, true
	}

	a.pruneExpiredAttrsLocked(ts)
	a.pendingAttrs = append(a.pendingAttrs, pendingAttribution{
		provider:  prov,
		keys:      keys,
		accountID: acct,
		ts:        ts,
	})
	if overflow := len(a.pendingAttrs) - a.maxEntries; overflow > 0 {
		copy(a.pendingAttrs, a.pendingAttrs[overflow:])
		for i := len(a.pendingAttrs) - overflow; i < len(a.pendingAttrs); i++ {
			a.pendingAttrs[i] = pendingAttribution{}
		}
		a.pendingAttrs = a.pendingAttrs[:a.maxEntries]
	}
	return "", false
}

// ClaimForRecord attempts to claim a pending account attribution for a
// recorded telemetry request.
//
// If a pending attribution matches (same provider, matching model/requestedModel
// against attribution model/alias or suffix after last '/', within ±window of
// ts), the oldest matching attribution is popped and its accountID is returned
// with ok=true so the caller can set rec.AccountID before writing to SQLite.
//
// Otherwise, the record is stored in the bounded pending-records queue so a
// slightly delayed OfferAttribution can retroactively match it.
func (a *AccountAttributor) ClaimForRecord(recordID, provider, model, requestedModel string, ts time.Time) (accountID string, ok bool) {
	if a == nil {
		return "", false
	}
	keys := buildModelKeys(model, requestedModel)
	if len(keys) == 0 {
		return "", false
	}
	prov := normalizeAttrToken(provider)
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.pruneExpiredAttrsLocked(ts)
	for i, attr := range a.pendingAttrs {
		if attr.provider != prov {
			continue
		}
		if !withinWindow(ts, attr.ts, a.window) {
			continue
		}
		if !keysOverlap(keys, attr.keys) {
			continue
		}
		accountID = attr.accountID
		copy(a.pendingAttrs[i:], a.pendingAttrs[i+1:])
		a.pendingAttrs[len(a.pendingAttrs)-1] = pendingAttribution{}
		a.pendingAttrs = a.pendingAttrs[:len(a.pendingAttrs)-1]
		return accountID, true
	}

	recID := strings.TrimSpace(recordID)
	if recID == "" {
		return "", false
	}

	a.pruneExpiredRecordsLocked(ts)
	a.pendingRecords = append(a.pendingRecords, pendingRecord{
		recordID: recID,
		provider: prov,
		keys:     keys,
		ts:       ts,
	})
	if overflow := len(a.pendingRecords) - a.maxEntries; overflow > 0 {
		copy(a.pendingRecords, a.pendingRecords[overflow:])
		for i := len(a.pendingRecords) - overflow; i < len(a.pendingRecords); i++ {
			a.pendingRecords[i] = pendingRecord{}
		}
		a.pendingRecords = a.pendingRecords[:a.maxEntries]
	}
	return "", false
}

func (a *AccountAttributor) pruneExpiredAttrsLocked(now time.Time) {
	if len(a.pendingAttrs) == 0 {
		return
	}
	n := 0
	for _, item := range a.pendingAttrs {
		if now.Sub(item.ts) > a.window {
			continue
		}
		a.pendingAttrs[n] = item
		n++
	}
	for i := n; i < len(a.pendingAttrs); i++ {
		a.pendingAttrs[i] = pendingAttribution{}
	}
	a.pendingAttrs = a.pendingAttrs[:n]
}

func (a *AccountAttributor) pruneExpiredRecordsLocked(now time.Time) {
	if len(a.pendingRecords) == 0 {
		return
	}
	n := 0
	for _, item := range a.pendingRecords {
		if now.Sub(item.ts) > a.window {
			continue
		}
		a.pendingRecords[n] = item
		n++
	}
	for i := n; i < len(a.pendingRecords); i++ {
		a.pendingRecords[i] = pendingRecord{}
	}
	a.pendingRecords = a.pendingRecords[:n]
}

func normalizeAttrToken(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func buildModelKeys(primary, secondary string) []string {
	keys := make([]string, 0, 4)
	add := func(raw string) {
		norm := normalizeAttrToken(raw)
		if norm == "" {
			return
		}
		keys = appendUniqueKey(keys, norm)
		if idx := strings.LastIndex(norm, "/"); idx >= 0 && idx+1 < len(norm) {
			keys = appendUniqueKey(keys, norm[idx+1:])
		}
	}
	add(primary)
	add(secondary)
	return keys
}

func appendUniqueKey(keys []string, k string) []string {
	for _, existing := range keys {
		if existing == k {
			return keys
		}
	}
	return append(keys, k)
}

func keysOverlap(a, b []string) bool {
	for _, ka := range a {
		for _, kb := range b {
			if ka == kb {
				return true
			}
		}
	}
	return false
}

func withinWindow(a, b time.Time, window time.Duration) bool {
	d := a.Sub(b)
	if d < 0 {
		d = -d
	}
	return d <= window
}
