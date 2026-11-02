package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBrainHTTPServerHasHeaderAndIdleBoundsWithoutWriteTimeout(t *testing.T) {
	server := newBrainHTTPServer(http.NotFoundHandler())
	if server.ReadHeaderTimeout != 5*time.Second || server.IdleTimeout != 60*time.Second || server.MaxHeaderBytes != 32<<10 || server.WriteTimeout != 0 {
		t.Fatalf("incorrect server bounds: %+v", server)
	}
}

func TestJSONRequestRequiresOneValueAndRetainsOptionalEmptyBody(t *testing.T) {
	for _, test := range []struct {
		body              string
		allowEmpty, valid bool
	}{
		{`{"value":"ok"}`, false, true}, {"{\"value\":\"ok\"} \n", false, true}, {"", false, false}, {"", true, true}, {`{"value":"one"} {"value":"two"}`, false, false}, {`{"value":"one"}garbage`, false, false}, {`{"unknown":true}`, false, false}, {`{"value":"` + strings.Repeat("x", 64) + `"}`, false, false},
	} {
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(test.body))
		response := httptest.NewRecorder()
		var target struct {
			Value string `json:"value"`
		}
		err := decodeJSONRequest(response, request, &target, 48, test.allowEmpty)
		if (err == nil) != test.valid {
			t.Fatalf("body=%q empty=%v: %v", test.body, test.allowEmpty, err)
		}
		if !test.valid && !request.Close {
			t.Fatal("invalid request remained eligible for connection reuse")
		}
	}
}

func TestJSONRoutesRejectTrailingValuesBeforeMutation(t *testing.T) {
	handler, db := newTestHandler(t, noopEnqueuer{})
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "registry.example.invalid/workflow:v1"})
	for _, test := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/projects/new-app/runs", `{"capsuleRef":"registry.example.invalid/app:v1"} {}`},
		{http.MethodPost, "/v1/projects/new-app/deployments", `{"repoUrl":"https://example.invalid/app.git"} {}`},
		{http.MethodPut, "/v1/projects/demo-app/workflows/new", `{"imageRef":"registry.example.invalid/workflow:v1"} {}`},
		{http.MethodPost, "/v1/projects/demo-app/workflows/daily/runs", `{"payload":{}} {}`},
		{http.MethodPost, "/v1/projects/demo-app/pocketbase/init", `{} {}`},
		{http.MethodPut, "/v1/projects/demo-app/env/KEY", `{"value":"test"} {}`},
	} {
		request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		request.Header.Set(headerAPIKey, "test-key")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		assertAPIError(t, response, http.StatusBadRequest, errorCodeInvalidRequestBody, "invalid request body")
	}
	if queryCount(t, db, "SELECT COUNT(1) FROM jobs") != 0 || queryCount(t, db, "SELECT COUNT(1) FROM workflow_runs") != 0 || queryCount(t, db, "SELECT COUNT(1) FROM workflows") != 1 {
		t.Fatal("invalid JSON mutated durable state")
	}
	prod, authDB := newProdTestHandler(t)
	request := httptest.NewRequest(http.MethodPost, "/v1/auth/bootstrap", strings.NewReader(`{"username":"owner","password":"synthetic-password"} {}`))
	response := httptest.NewRecorder()
	prod.ServeHTTP(response, request)
	assertAPIError(t, response, http.StatusBadRequest, errorCodeInvalidRequestBody, "invalid request body")
	if queryCount(t, authDB, "SELECT COUNT(1) FROM admin_users") != 0 {
		t.Fatal("invalid bootstrap initialized owner")
	}
}

func TestJSONRequestOversizeIsRejectedBeforeJobCreation(t *testing.T) {
	handler, db := newTestHandler(t, noopEnqueuer{})
	request := httptest.NewRequest(http.MethodPost, "/v1/projects/demo-app/runs", strings.NewReader(`{"capsuleRef":"`+strings.Repeat("x", maxJSONRequestBytes)+`"}`))
	request.Header.Set(headerAPIKey, "test-key")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assertAPIError(t, response, http.StatusBadRequest, errorCodeInvalidRequestBody, "invalid request body")
	if queryCount(t, db, "SELECT COUNT(1) FROM projects") != 0 {
		t.Fatal("oversized request created a project")
	}
}

func TestInvalidJSONClosesConnectionThroughProductionAuthContext(t *testing.T) {
	handler, db := newProdTestHandler(t)
	key, err := bootstrapAdminUser(db, "owner", "synthetic-password")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Config = newBrainHTTPServer(handler)
	server.Start()
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/auth/reauth", strings.NewReader(`{"password":"synthetic-password"} {}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set(headerAPIKey, key)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest || !response.Close {
		t.Fatalf("invalid JSON reused connection after auth copied request: status=%d close=%v", response.StatusCode, response.Close)
	}
}

func TestSlowHeadersAndOversizedHeadersAreBounded(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprint(oversized), func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.NotFoundHandler())
			server.Config = newBrainHTTPServer(http.NotFoundHandler())
			server.Config.ReadHeaderTimeout = 30 * time.Millisecond
			server.Config.MaxHeaderBytes = 1024
			server.Start()
			defer server.Close()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			text := "GET / HTTP/1.1\r\nHost: localhost\r\nX-Slow: "
			if oversized {
				text += strings.Repeat("x", 8192) + "\r\n\r\n"
			}
			if _, err := io.WriteString(conn, text); err != nil {
				t.Fatal(err)
			}
			line, err := bufio.NewReader(conn).ReadString('\n')
			if oversized {
				if err != nil || !strings.Contains(line, "431") {
					t.Fatalf("oversized header accepted: %q %v", line, err)
				}
			} else {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() {
					t.Fatal("slow headers exceeded server budget")
				}
				if err != nil && !errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestSlowBodyAndRejectedBodyCannotHoldConnection(t *testing.T) {
	for _, rejectFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(rejectFirst), func(t *testing.T) {
			routes := http.NewServeMux()
			var mutations atomic.Int64
			routes.HandleFunc("POST /json", func(w http.ResponseWriter, r *http.Request) {
				if rejectFirst {
					writeJSONError(w, http.StatusUnauthorized, errorCodeUnauthorized, "unauthorized")
					return
				}
				var target map[string]string
				if err := decodeJSONRequest(w, r, &target, maxJSONRequestBytes, false); err != nil {
					writeJSONError(w, http.StatusBadRequest, errorCodeInvalidRequestBody, "invalid request body")
					return
				}
				mutations.Add(1)
			})
			handler := withRequestBodyBounds(routes, routes, 30*time.Millisecond)
			server := httptest.NewUnstartedServer(handler)
			server.Config = newBrainHTTPServer(handler)
			server.Start()
			defer server.Close()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			if _, err := io.WriteString(conn, "POST /json HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n{\"value\":\"unfinished"); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			want := http.StatusBadRequest
			if rejectFirst {
				want = http.StatusUnauthorized
			}
			if response.StatusCode != want || mutations.Load() != 0 {
				t.Fatal("stalled body escaped bounds or mutated state")
			}
		})
	}
}

func TestBodyDeadlineClearsBeforeLongWorkAndConnectionReuse(t *testing.T) {
	routes := http.NewServeMux()
	routes.HandleFunc("POST /json", func(w http.ResponseWriter, r *http.Request) {
		var target map[string]string
		if err := decodeJSONRequest(w, r, &target, maxJSONRequestBytes, false); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case <-time.After(150 * time.Millisecond):
			_, _ = io.WriteString(w, "ok")
		case <-r.Context().Done():
			t.Error("body deadline canceled completed JSON operation")
		}
	})
	routes.HandleFunc("GET /next", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "next") })
	handler := withRequestBodyBounds(routes, routes, 50*time.Millisecond)
	server := httptest.NewUnstartedServer(handler)
	server.Config = newBrainHTTPServer(handler)
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Timeout = 2 * time.Second
	response, err := client.Post(server.URL+"/json", "application/json", strings.NewReader(`{"value":"done"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatal("long operation failed after decoding")
	}
	var reused bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/next", nil)
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !reused {
		t.Fatal("deadline contaminated keep-alive connection")
	}
}

func TestBodyLimitsExcludePocketBaseUploadsAndLogStreams(t *testing.T) {
	routes := http.NewServeMux()
	routes.HandleFunc("/v1/projects/{projectName}/pocketbase/proxy", func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n <= maxJSONRequestBytes {
			t.Errorf("proxy upload bounded as JSON: %d %v", n, err)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	routes.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(80 * time.Millisecond):
			_, _ = io.WriteString(w, "data: alive\n\n")
		case <-r.Context().Done():
			t.Error("stream inherited body deadline")
		}
	})
	handler := withRequestBodyBounds(routes, routes, 20*time.Millisecond)
	server := httptest.NewUnstartedServer(handler)
	server.Config = newBrainHTTPServer(handler)
	server.Start()
	defer server.Close()
	client := server.Client()
	client.Timeout = 2 * time.Second
	response, err := client.Post(server.URL+"/v1/projects/demo-app/pocketbase/proxy", "application/octet-stream", strings.NewReader(strings.Repeat("x", maxJSONRequestBytes+128)))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal("upload rejected")
	}
	response, err = client.Get(server.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || !strings.Contains(string(data), "alive") {
		t.Fatalf("stream broken: %q %v", data, err)
	}
}

func TestUnauthenticatedProxyBodyStillHasReadDeadline(t *testing.T) {
	routes := http.NewServeMux()
	routes.HandleFunc("/v1/projects/{projectName}/pocketbase/proxy", func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, http.StatusUnauthorized, errorCodeUnauthorized, "unauthorized")
	})
	handler := withRequestBodyBounds(routes, routes, 30*time.Millisecond)
	server := httptest.NewUnstartedServer(handler)
	server.Config = newBrainHTTPServer(handler)
	server.Start()
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(conn, "POST /v1/projects/demo-app/pocketbase/proxy HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\npartial"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatal("unauthenticated proxy request escaped bounds")
	}
}
