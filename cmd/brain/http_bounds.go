package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

const (
	maxJSONRequestBytes    = 1 << 20
	requestBodyReadTimeout = 15 * time.Second
)

func newBrainHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
		// SSE streams use their request contexts, not a global write deadline.
	}
}

func withRequestBodyBounds(routes *http.ServeMux, next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := routes.Handler(r)
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		controller := http.NewResponseController(w)
		if pattern != "/v1/projects/{projectName}/pocketbase/proxy" {
			r.Body = http.MaxBytesReader(w, r.Body, maxJSONRequestBytes)
		}
		defer func() {
			// Close/drain under the deadline even when authentication rejects first.
			if err := r.Body.Close(); err != nil {
				r.Close = true
			}
			_ = controller.SetReadDeadline(time.Time{})
		}()
		if err := controller.SetReadDeadline(time.Now().Add(timeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			writeJSONError(w, http.StatusRequestTimeout, errorCodeInvalidRequestBody, "request body unavailable")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decodeJSONRequest(w http.ResponseWriter, r *http.Request, target any, limit int64, allowEmpty bool) (err error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	defer func() {
		if err != nil {
			r.Close = true
			w.Header().Set("Connection", "close")
		}
		if closeErr := r.Body.Close(); closeErr != nil {
			r.Close = true
			w.Header().Set("Connection", "close")
		}
		// Long image/lifecycle operations must not retain the body-read deadline.
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	}()
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("request must contain exactly one JSON value")
	}
	return nil
}
