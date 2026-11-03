package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuthLimiterThresholdCooldownAndSuccess(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := &authLimiter{now: func() time.Time { return now }}
	for i := 0; i < 20; i++ {
		attempt, _ := limiter.begin("owner")
		if attempt == nil {
			t.Fatal("success consumed budget")
		}
		attempt.finish(false)
	}
	if len(limiter.sources) != 0 {
		t.Fatal("successful sources retained")
	}
	for i := 0; i < 5; i++ {
		attempt, _ := limiter.begin("owner")
		if attempt == nil {
			t.Fatalf("early limit at %d", i)
		}
		attempt.finish(true)
		attempt.finish(true)
	}
	if attempt, retry := limiter.begin("owner"); attempt != nil || retry != time.Minute {
		t.Fatalf("missing cooldown: %v %v", attempt, retry)
	}
	now = now.Add(59 * time.Second)
	if attempt, _ := limiter.begin("owner"); attempt != nil {
		t.Fatal("cooldown expired early")
	}
	now = now.Add(time.Second)
	attempt, _ := limiter.begin("owner")
	if attempt == nil {
		t.Fatal("owner did not recover")
	}
	attempt.finish(false)
}

func TestAuthLimiterConcurrentFailureReservationsAndGlobalBudget(t *testing.T) {
	limiter := &authLimiter{now: time.Now}
	var admitted atomic.Int32
	var workers sync.WaitGroup
	for i := 0; i < 100; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if attempt, _ := limiter.begin("one-source"); attempt != nil {
				admitted.Add(1)
				attempt.finish(true)
			}
		}()
	}
	workers.Wait()
	if admitted.Load() != 5 {
		t.Fatalf("concurrent source admitted %d", admitted.Load())
	}
	now := time.Unix(1000, 0)
	limiter = &authLimiter{now: func() time.Time { return now }}
	for i := 0; i < 100; i++ {
		attempt, _ := limiter.begin(fmt.Sprint(i))
		if attempt == nil {
			t.Fatal("global budget rejected early")
		}
		attempt.finish(true)
	}
	if attempt, _ := limiter.begin("new-source"); attempt != nil {
		t.Fatal("global failure limit bypassed")
	}
	now = now.Add(time.Minute)
	attempt, _ := limiter.begin("recovered")
	if attempt == nil {
		t.Fatal("global budget did not recover")
	}
	attempt.finish(false)
}

func TestAuthLimiterBoundedCardinalityAndExpiry(t *testing.T) {
	now := time.Unix(1000, 0)
	limiter := &authLimiter{now: func() time.Time { return now }, sources: make(map[string]*authFailureState)}
	for i := 0; i < authSourceCapacity; i++ {
		limiter.sources[fmt.Sprint(i)] = &authFailureState{start: now, failures: 1}
	}
	if attempt, _ := limiter.begin("overflow"); attempt != nil {
		t.Fatal("cardinality cap bypassed")
	}
	if len(limiter.sources) != authSourceCapacity {
		t.Fatal("source map grew")
	}
	now = now.Add(time.Minute)
	attempt, _ := limiter.begin("after-expiry")
	if attempt == nil {
		t.Fatal("expired sources not reclaimed")
	}
	attempt.finish(false)
	if len(limiter.sources) != 0 {
		t.Fatal("expired source state retained")
	}
}

func TestAuthLimitSharedAcrossEntrypointsAndIgnoresForwardedSource(t *testing.T) {
	handler, db := newProdTestHandler(t)
	paths := []string{"/v1/ping", "/v1/projects/demo-app/workflows/daily/runs", "/v1/auth/bootstrap"}
	for i := 0; i < 8; i++ {
		path := paths[i%len(paths)]
		method := http.MethodPost
		if path == "/v1/ping" {
			method = http.MethodGet
		}
		request := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		request.RemoteAddr = "192.0.2.1:1234"
		request.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
		request.Header.Set(headerWorkflowTriggerToken, "invalid-sentinel-secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if i < 5 && response.Code == http.StatusTooManyRequests {
			t.Fatalf("limited early at %d", i)
		}
		if i >= 5 && (response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "") {
			t.Fatalf("bypassed at %d: %d", i, response.Code)
		}
		if strings.Contains(response.Body.String(), "sentinel-secret") {
			t.Fatal("credential leaked")
		}
	}
	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != 200 {
		t.Fatal("auth cooldown blocked health")
	}
	if count := queryCount(t, db, `SELECT COUNT(*) FROM audit_logs WHERE event_type='auth.attempt_rejected'`); count != 5 {
		t.Fatalf("abusive requests bypassed audit bound: %d", count)
	}
}

func TestPasswordPolicyAndLegacyHashCompatibility(t *testing.T) {
	for _, password := range []string{strings.Repeat("a", 12), strings.Repeat("é", 12), strings.Repeat("a", 1024)} {
		if err := validateNewPassword(password); err != nil {
			t.Fatalf("valid password rejected: %v", err)
		}
	}
	for _, password := range []string{strings.Repeat("é", 11), strings.Repeat("a", 1025), strings.Repeat(" ", 1024) + "long-enough-password"} {
		if !errors.Is(validateNewPassword(password), errPasswordPolicy) {
			t.Fatal("invalid password accepted")
		}
	}
	db := newTestDB(t)
	key, err := bootstrapAdminUser(db, "owner", "initial-long-password")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := validateAPIKey(context.Background(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := hashPassword("short")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE admin_users SET password_hash=? WHERE id=?`, legacy, principal.UserID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := issueReauthToken(context.Background(), db, principal, "short"); err != nil {
		t.Fatalf("legacy owner locked out: %v", err)
	}
	if err := changeAdminPassword(context.Background(), db, principal, "short", "too-short"); !errors.Is(err, errPasswordPolicy) {
		t.Fatal("weak new password accepted")
	}
	if err := changeAdminPassword(context.Background(), db, principal, "short", strings.Repeat("é", 12)); err != nil {
		t.Fatal(err)
	}
	if verifyPassword(legacy, strings.Repeat("x", 1025)) {
		t.Fatal("oversized verification accepted")
	}
}

func TestConcurrentBootstrapCreatesOneOwner(t *testing.T) {
	db := newTestDB(t)
	var successes atomic.Int32
	var workers sync.WaitGroup
	for i := 0; i < 10; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, err := bootstrapAdminUser(db, "owner", "synthetic-long-password")
			if err == nil {
				successes.Add(1)
			} else if !errors.Is(err, errAuthBootstrapDisabled) {
				t.Errorf("unexpected bootstrap failure: %v", err)
			}
		}()
	}
	workers.Wait()
	if successes.Load() != 1 || queryCount(t, db, `SELECT COUNT(*) FROM admin_users`) != 1 || queryCount(t, db, `SELECT COUNT(*) FROM api_keys`) != 1 {
		t.Fatal("bootstrap was not single-owner transactional")
	}
}

func TestAuthOwnerRecoveryAndPasswordEntrypoints(t *testing.T) {
	for _, path := range []string{"/v1/auth/reauth", "/v1/auth/password", "/v1/auth/api-keys"} {
		t.Run(path, func(t *testing.T) {
			db := newTestDB(t)
			key, err := bootstrapAdminUser(db, "owner", "synthetic-long-password")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1000, 0)
			limiter := &authLimiter{now: func() time.Time { return now }}
			mux := http.NewServeMux()
			mux.HandleFunc("POST /v1/auth/reauth", handleReauth(db))
			mux.HandleFunc("POST /v1/auth/password", handleChangePassword(db))
			mux.HandleFunc("POST /v1/auth/api-keys", requireCriticalReauth(config{AuthMode: authModeProd}, db, "test", handleCreateAPIKey(db)))
			mux.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
			handler := withAuthLimiter(limiter, dbAPIKeyMiddleware(db, mux))
			request := func(method, path, body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set(headerAPIKey, key)
				r.RemoteAddr = "192.0.2.10:1234"
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			for i := 0; i < 10; i++ {
				if w := request(http.MethodGet, "/v1/ping", ""); w.Code != 200 {
					t.Fatalf("successful requests limited: %d", w.Code)
				}
			}
			for i := 0; i < 5; i++ {
				body := `{}`
				if path == "/v1/auth/reauth" {
					body = `{"password":"wrong"}`
				}
				if path == "/v1/auth/password" {
					body = `{"currentPassword":"wrong","newPassword":"valid-new-password"}`
				}
				w := request(http.MethodPost, path, body)
				if w.Code == 429 {
					t.Fatal("failure limited early")
				}
			}
			if w := request(http.MethodGet, "/v1/ping", ""); w.Code != 429 {
				t.Fatalf("auth path did not share budget: %d", w.Code)
			}
			now = now.Add(time.Minute)
			if w := request(http.MethodGet, "/v1/ping", ""); w.Code != 200 {
				t.Fatalf("owner failed to recover: %d", w.Code)
			}
		})
	}
}

func TestOversizedPasswordsRejectedBeforeDatabaseWork(t *testing.T) {
	oversized := strings.Repeat("x", maxPasswordBytes+1)
	if _, _, err := issueReauthToken(context.Background(), nil, authPrincipal{}, oversized); !errors.Is(err, errInvalidPassword) {
		t.Fatal("oversized password reached DB")
	}
	if _, err := bootstrapAdminUser(nil, "owner", oversized); !errors.Is(err, errPasswordPolicy) {
		t.Fatal("oversized bootstrap reached DB")
	}
	if err := changeAdminPassword(context.Background(), nil, authPrincipal{}, oversized, "valid-new-password"); !errors.Is(err, errInvalidPassword) {
		t.Fatal("oversized current password reached DB")
	}
}
