package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const authFailureWindow = time.Minute
const authSourceLimit = 5
const authGlobalLimit = 100
const authSourceCapacity = 1024

type authFailureState struct {
	start        time.Time
	blockedUntil time.Time
	failures     int
	active       int
}

type authLimiter struct {
	auditFailure func(string)
	mu           sync.Mutex
	now          func() time.Time
	sources      map[string]*authFailureState
	global       authFailureState
}

type authLimiterContextKey struct{}

func withAuthLimiter(limiter *authLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authLimiterContextKey{}, limiter)))
	})
}

type authAttempt struct {
	limiter *authLimiter
	source  string
	state   *authFailureState
	once    sync.Once
}

func beginAuthAttempt(w http.ResponseWriter, r *http.Request) (*authAttempt, bool) {
	limiter, _ := r.Context().Value(authLimiterContextKey{}).(*authLimiter)
	if limiter == nil {
		return &authAttempt{}, true
	}
	source, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		source = "unknown"
	}
	if ip := net.ParseIP(source); ip != nil {
		source = ip.String()
	} else {
		source = "unknown"
	}
	attempt, retry := limiter.begin(source)
	if attempt == nil {
		seconds := int((retry + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeJSONError(w, http.StatusTooManyRequests, "auth_rate_limited", "too many authentication attempts")
		return nil, false
	}
	return attempt, true
}

func (limiter *authLimiter) begin(source string) (*authAttempt, time.Duration) {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	now := limiter.now()
	if limiter.sources == nil {
		limiter.sources = make(map[string]*authFailureState)
	}
	for key, state := range limiter.sources {
		if state.active == 0 && !now.Before(state.start.Add(authFailureWindow)) && !now.Before(state.blockedUntil) {
			delete(limiter.sources, key)
		}
	}
	if !now.Before(limiter.global.start.Add(authFailureWindow)) {
		limiter.global.start = now
		limiter.global.failures = 0
	}
	if limiter.global.failures >= authGlobalLimit {
		return nil, limiter.global.start.Add(authFailureWindow).Sub(now)
	}
	if limiter.global.failures+limiter.global.active >= authGlobalLimit {
		return nil, time.Second
	}
	state := limiter.sources[source]
	if state == nil {
		if len(limiter.sources) >= authSourceCapacity {
			return nil, time.Second
		}
		state = &authFailureState{start: now}
		limiter.sources[source] = state
	}
	if now.Before(state.blockedUntil) {
		return nil, state.blockedUntil.Sub(now)
	}
	if !now.Before(state.start.Add(authFailureWindow)) {
		state.start = now
		state.failures = 0
	}
	// Reserve verification slots so concurrent failures cannot bypass the budgets.
	if state.failures+state.active >= authSourceLimit {
		return nil, time.Second
	}
	state.active++
	limiter.global.active++
	return &authAttempt{limiter: limiter, source: source, state: state}, 0
}

func (attempt *authAttempt) finish(failed bool) {
	if attempt.limiter == nil {
		return
	}
	attempt.once.Do(func() {
		limiter := attempt.limiter
		limiter.mu.Lock()
		now := limiter.now()
		state := attempt.state
		state.active--
		limiter.global.active--
		if failed {
			if !now.Before(state.start.Add(authFailureWindow)) {
				state.start = now
				state.failures = 0
			}
			if !now.Before(limiter.global.start.Add(authFailureWindow)) {
				limiter.global.start = now
				limiter.global.failures = 0
			}
			state.failures++
			limiter.global.failures++
			if state.failures >= authSourceLimit {
				state.blockedUntil = now.Add(authFailureWindow)
			}
		}
		if state.active == 0 && state.failures == 0 {
			delete(limiter.sources, attempt.source)
		}
		limiter.mu.Unlock()
		if failed && limiter.auditFailure != nil {
			limiter.auditFailure(attempt.source)
		}
	})
}
