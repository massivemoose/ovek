package main

import "net/http"

const (
	maxLabelBytes            = 256
	maxIdempotencyKeyBytes   = 256
	maxOpaqueCredentialBytes = 512
	maxDiagnosticBytes       = 4096
	maxDiagnosticPathBytes   = 512
	maxOwnerUsernameBytes    = 256
)

// Omit the entire value so a size limit cannot expose a partial secret.
func boundedDiagnostic(value string, limit int) string {
	if len(value) > limit {
		return "[omitted: size limit exceeded]"
	}
	return value
}

func withCredentialHeaderBounds(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range []string{headerAPIKey, headerReauthToken, headerWorkflowTriggerToken} {
			size := 0
			for _, value := range r.Header.Values(name) {
				size += len(value)
			}
			if size > maxOpaqueCredentialBytes {
				attempt, allowed := beginAuthAttempt(w, r)
				if !allowed {
					return
				}
				attempt.finish(true)
				writeJSONError(w, http.StatusUnauthorized, errorCodeUnauthorized, "unauthorized")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
