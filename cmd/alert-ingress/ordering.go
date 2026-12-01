package main

import (
	"container/list"
	"crypto/sha256"
	"sort"
	"strings"
	"sync"
	"time"
)

// orderingCapacity bounds how many alert identities the newest-transition
// record holds. An identity is one alert's label set under one mapping, so
// the count is the number of distinct alarms (or other stateful sources) an
// estate has, which is hundreds, not millions. 10000 entries cost about two
// megabytes (a 32-byte key, a timestamp and the list links each), small
// enough to ignore and large enough that eviction needs an estate far past
// anything this service is sized for. An evicted identity only loses its
// guard until its next transition, and each eviction is counted
// (alert_ingress_order_evictions_total), so a bound that is too small shows.
const orderingCapacity = 10000

// identity is the key of one alert as Alertmanager sees it: the mapping and
// the label set, hashed so the key has a fixed size however long a label is.
type identity [sha256.Size]byte

// alertIdentity hashes the mapping name and the sorted labels. Annotations
// are not part of it, on purpose: Alertmanager identifies an alert by its
// labels alone, which is what lets the resolve clear the alert it follows.
func alertIdentity(mapping string, labels map[string]string) identity {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	var b strings.Builder

	b.WriteString(mapping)

	for _, k := range keys {
		// NUL cannot appear in a label name and is not produced by the
		// templates in any realistic mapping; it only has to keep
		// ("ab","c") apart from ("a","bc").
		b.WriteString("\x00")
		b.WriteString(k)
		b.WriteString("\x00")
		b.WriteString(labels[k])
	}

	return sha256.Sum256([]byte(b.String()))
}

// transitionLedger remembers, per alert identity, the event time of the
// newest transition this process applied, in a bounded least-recently-used
// set. It is per process: see "Ordering" in docs/alert-ingress.md for what
// that does and does not cover.
type transitionLedger struct {
	mu       sync.Mutex
	capacity int
	order    *list.List // front = most recently used; values are *ledgerEntry
	entries  map[identity]*list.Element
}

type ledgerEntry struct {
	id identity
	at time.Time
}

func newTransitionLedger(capacity int) *transitionLedger {
	return &transitionLedger{
		capacity: capacity,
		order:    list.New(),
		entries:  make(map[identity]*list.Element, capacity),
	}
}

// stale reports whether at is strictly older than the newest transition
// applied for id. An equal time is not stale: a redelivery of the very same
// event re-applies the same alert, which Alertmanager treats as no change.
func (l *transitionLedger) stale(id identity, at time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	el, ok := l.entries[id]
	if !ok {
		return false
	}

	return at.Before(el.Value.(*ledgerEntry).at)
}

// record notes that a transition at `at` was applied for id, keeping the
// newer of it and what is held, and reports how many entries it evicted.
func (l *transitionLedger) record(id identity, at time.Time) (evicted int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if el, ok := l.entries[id]; ok {
		if e := el.Value.(*ledgerEntry); at.After(e.at) {
			e.at = at
		}

		l.order.MoveToFront(el)

		return 0
	}

	l.entries[id] = l.order.PushFront(&ledgerEntry{id: id, at: at})

	for l.order.Len() > l.capacity {
		oldest := l.order.Back()
		delete(l.entries, oldest.Value.(*ledgerEntry).id)
		l.order.Remove(oldest)

		evicted++
	}

	return evicted
}

// eventTimeLayouts are the timestamp shapes a source sends: SNS's own
// RFC 3339 Timestamp, and CloudWatch's StateChangeTime, whose offset has no
// colon ("2026-10-04T09:52:12.345+0000"). Z0700 also accepts a plain "Z",
// and a fractional second is accepted whether or not the layout names one.
var eventTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999Z0700",
}

// parseEventTime reads one timestamp in any of eventTimeLayouts.
func parseEventTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}

	for _, layout := range eventTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}

	return time.Time{}, false
}

// eventTime decides when a transition happened: the mapping's own
// `alert.eventTime` when it renders to a timestamp, else the signed SNS
// Timestamp, else now. A mapping's value that is empty or unparsable (a
// missing field renders as "<no value>") is not an error: the message
// still has a time, just a coarser one, and dropping it would lose the
// alert.
func eventTime(spec AlertSpec, body map[string]any, snsTimestamp string, now time.Time) (time.Time, error) {
	if spec.EventTime != "" {
		rendered, err := renderString(spec.EventTime, body)
		if err != nil {
			return time.Time{}, err
		}

		if t, ok := parseEventTime(rendered); ok {
			return t, nil
		}
	}

	if t, ok := parseEventTime(snsTimestamp); ok {
		return t, nil
	}

	return now, nil
}

// ordered reports whether a mapping describes a state with a beginning and
// an end (it says when the state stopped, with `resolved`, or names the
// event's time itself), which is when the order of two messages matters. A
// one-shot event has no later message that could be mistaken for it.
func (s AlertSpec) ordered() bool {
	return s.Resolved != "" || s.EventTime != ""
}
