package main

import (
	"crypto/subtle"
	"net/http"
)

func apiKeyMiddleware(expectedAPIKey string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt, ok := beginAuthAttempt(w, r)
		if !ok {
			return
		}
		defer attempt.finish(false)
		providedAPIKey := r.Header.Get(headerAPIKey)
		if subtle.ConstantTimeCompare([]byte(providedAPIKey), []byte(expectedAPIKey)) != 1 {
			attempt.finish(true)
			writeJSONError(w, http.StatusUnauthorized, errorCodeUnauthorized, "unauthorized")
			return
		}

		attempt.finish(false)
		next.ServeHTTP(w, r)
	})
}
