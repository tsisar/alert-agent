package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// dedupKey returns a short hex digest of the raw dedup key so that
// special characters (quotes, braces, slashes) don't cause issues
// when used as map keys or Redis keys.
func dedupKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

// Limit repeat failure notices while allowing the next webhook to retry.
const failedCooldown = 5 * time.Minute

type reservation struct {
	owner string
	until time.Time
}

// DedupStore is the interface for alert deduplication.
type DedupStore interface {
	Reserve(key, owner string) bool
	Shorten(key, owner string)
	Clear(key string)
}

// Deduplicator tracks recently processed alerts by their dedup key
// and suppresses duplicates within the configured cooldown period.
// When a resolved alert is received, the entry is removed so the
// next firing of the same alert triggers a new investigation.
type Deduplicator struct {
	mu       sync.Mutex
	seen     map[string]reservation
	cooldown time.Duration
}

func NewDeduplicator(cooldown time.Duration) *Deduplicator {
	return &Deduplicator{
		seen:     make(map[string]reservation),
		cooldown: cooldown,
	}
}

// Reserve claims the alert for one queued investigation.
func (d *Deduplicator) Reserve(key, owner string) bool {
	key = dedupKey(key)
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if now.Before(d.seen[key].until) {
		return false
	}
	d.seen[key] = reservation{owner: owner, until: now.Add(d.cooldown)}
	return true
}

// Shorten must not affect a new firing after a resolution or expiry.
func (d *Deduplicator) Shorten(key, owner string) {
	key = dedupKey(key)
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.seen[key]
	if until := time.Now().Add(failedCooldown); entry.owner == owner && until.Before(entry.until) {
		entry.until = until
		d.seen[key] = entry
	}
}

// Clear removes the key from the map, allowing the next
// occurrence to be processed immediately.
func (d *Deduplicator) Clear(key string) {
	key = dedupKey(key)
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.seen, key)
}
