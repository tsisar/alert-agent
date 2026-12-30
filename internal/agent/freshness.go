package agent

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/model"
)

// Time is taken from the originating record, never from a model assertion
// or the time at which the tool happened to return it.
type sampleWindow struct {
	asOf, started time.Time
	maxAge        time.Duration
}

func latestStart(p *model.WebhookPayload) time.Time {
	var start time.Time
	for _, alert := range p.Alerts {
		if (alert.Status == "" || strings.EqualFold(alert.Status, "firing")) && alert.StartsAt.After(start) {
			start = alert.StartsAt.UTC()
		}
	}
	return start
}

func (w sampleWindow) instructions() string {
	reference := "unknown"
	if !w.asOf.IsZero() {
		reference = w.asOf.Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("\nAs of %s prefer latest samples within %s and since firing. Separate baselines. Never infer missing timestamps.", reference, w.maxAge)
}

// Epoch seconds may have a fractional part. Support common integer epoch
// widths without rounding through float64 or guessing intermediate units.
func sampleTime(raw string) (time.Time, bool) {
	if strings.Contains(raw, "T") {
		t, err := time.Parse(time.RFC3339Nano, raw)
		return t.UTC(), err == nil
	}
	whole, fraction, decimal := strings.Cut(raw, ".")
	if whole == "" || (len(whole) > 1 && whole[0] == '0') || strings.Trim(whole, "0123456789") != "" {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	if decimal {
		if len(whole) > 10 || len(fraction) == 0 || len(fraction) > 9 || strings.Trim(fraction, "0123456789") != "" {
			return time.Time{}, false
		}
		ns, _ := strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
		return time.Unix(n, ns).UTC(), true
	}
	switch {
	case len(whole) <= 10:
		return time.Unix(n, 0).UTC(), true
	case len(whole) == 13:
		return time.UnixMilli(n).UTC(), true
	case len(whole) == 16:
		return time.UnixMicro(n).UTC(), true
	case len(whole) == 19:
		return time.Unix(0, n).UTC(), true
	default:
		return time.Time{}, false
	}
}

// Order matters for calculations. The least current operand controls
// whether a result is suitable for the short notification.
type sampleAge int

const (
	recent sampleAge = iota
	undated
	historical
	beforeAlert
	future
	invalidTime
)

func (w sampleWindow) classify(raw string) sampleAge {
	if raw == "" {
		return undated
	}
	t, ok := sampleTime(raw)
	if !ok {
		return invalidTime
	}
	switch {
	case !w.asOf.IsZero() && t.After(w.asOf):
		return future
	case t.Before(w.started):
		return beforeAlert
	case w.asOf.IsZero():
		return undated
	case w.asOf.Sub(t) > w.maxAge:
		return historical
	default:
		return recent
	}
}

func (s sampleAge) label() string {
	return [...]string{"recent", "time unknown", "historical", "before a firing alert", "future timestamp", "invalid timestamp"}[s]
}

// Count selected observations only. Calculations cannot add evidence.
type Freshness struct {
	Recent      int `json:"recent"`
	Undated     int `json:"undated"`
	Historical  int `json:"historical"`
	BeforeAlert int `json:"before_alert"`
	Future      int `json:"future"`
	Invalid     int `json:"invalid"`
}

func (f *Freshness) count(s sampleAge) {
	switch s {
	case recent:
		f.Recent++
	case undated:
		f.Undated++
	case historical:
		f.Historical++
	case beforeAlert:
		f.BeforeAlert++
	case future:
		f.Future++
	case invalidTime:
		f.Invalid++
	}
}

func (f Freshness) needsUpdate() bool {
	return f.Recent == 0 && f.Historical+f.BeforeAlert+f.Future+f.Invalid > 0
}

// A range may be unordered. Check for a later usable point in this series
// even if the model selected only one row of the response.
func (src *observation) hasLaterPoint(row, path string, at, asOf time.Time) bool {
	prefix := row + "/values/"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, "/1") {
		return false
	}
	for key, leaf := range src.leaves {
		if len(key) <= len(prefix)+2 || leaf.arraySize != 2 || !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, "/0") {
			continue
		}
		index := key[len(prefix) : len(key)-2]
		if strings.Contains(index, "/") || src.leaves[key[:len(key)-1]+"1"].arraySize != 2 {
			continue
		}
		if t, ok := sampleTime(leaf.value); ok && t.After(at) && !t.After(asOf) {
			return true
		}
	}
	return false
}
