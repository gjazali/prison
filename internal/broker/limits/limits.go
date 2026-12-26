package limits

import (
	"sync"
	"time"
)

const rateWindow = time.Minute

type RateLimiter struct {
	mutex           sync.Mutex
	now             func() time.Time
	lastSweep       time.Time
	timestampsByKey map[string][]time.Time
}

func NewRateLimiter(now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{now: now, timestampsByKey: map[string][]time.Time{}}
}

func (limiter *RateLimiter) Allow(key string, perMinute int) bool {
	limiter.mutex.Lock()
	defer limiter.mutex.Unlock()
	moment := limiter.now()
	limiter.pruneExpiredLocked(moment)
	if perMinute <= 0 {
		delete(limiter.timestampsByKey, key)
		return true
	}
	recent := pruneTimestamps(limiter.timestampsByKey[key], moment)
	if len(recent) >= perMinute {
		limiter.timestampsByKey[key] = recent
		return false
	}
	limiter.timestampsByKey[key] = append(recent, moment)
	return true
}

func (limiter *RateLimiter) pruneExpiredLocked(moment time.Time) {
	if limiter.lastSweep.IsZero() {
		limiter.lastSweep = moment
		return
	}
	if !moment.Before(limiter.lastSweep) &&
		moment.Sub(limiter.lastSweep) < rateWindow {
		return
	}
	limiter.lastSweep = moment
	for key, stamps := range limiter.timestampsByKey {
		kept := pruneTimestamps(stamps, moment)
		if len(kept) == 0 {
			delete(limiter.timestampsByKey, key)
		} else {
			limiter.timestampsByKey[key] = kept
		}
	}
}

func pruneTimestamps(stamps []time.Time, moment time.Time) []time.Time {
	kept := stamps[:0]
	for _, stamp := range stamps {
		if moment.Sub(stamp) < rateWindow {
			kept = append(kept, stamp)
		}
	}
	return kept
}
