package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

func TestClientRejectsUnsafeHostsWithoutEchoingCredentials(t *testing.T) {
	for _, host := range []string{"brain.localhost", "/relative", "ftp://brain.localhost", "http://", "http:brain.localhost", "http://owner:sentinel-secret@brain.localhost", "http://brain.localhost?key=sentinel-secret", "http://brain.localhost/#sentinel-secret"} {
		if _, err := New(host, "test-key"); err == nil || strings.Contains(err.Error(), "sentinel-secret") {
			t.Fatalf("unsafe host accepted or echoed: %q, %v", host, err)
		}
	}
	for _, host := range []string{"http://brain.localhost", "https://example.invalid:443/base", "HTTP://brain.localhost"} {
		if _, err := New(host, "test-key"); err != nil {
			t.Fatalf("valid host rejected: %v", err)
		}
	}
}

func TestClientBudgetsAndCallerOwnedClient(t *testing.T) {
	client, err := New("http://example.invalid", "key")
	if err != nil {
		t.Fatal(err)
	}
	if client.httpClient.Timeout != 30*time.Second || client.operationClient.Timeout != 10*time.Minute || client.streamClient.Timeout != 0 {
		t.Fatal("incorrect request/operation/stream budget")
	}
	original := &http.Client{Timeout: time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	custom, err := New("http://example.invalid", "key", WithHTTPClient(original), WithStreamClient(original))
	if err != nil {
		t.Fatal(err)
	}
	if custom.httpClient == original || custom.operationClient == original || custom.streamClient == original || original.Timeout != time.Millisecond {
		t.Fatal("caller-owned client mutated or not copied")
	}
	if err := custom.httpClient.CheckRedirect(httptest.NewRequest(http.MethodGet, "http://example.invalid/same", nil), []*http.Request{httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil)}); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("caller redirect policy lost")
	}
}

func TestClientOrdinaryTimeoutDoesNotLimitStreamsOrImageOperations(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-time.After(80 * time.Millisecond):
				_, _ = io.WriteString(w, "data: still streaming\n\n")
			case <-r.Context().Done():
			}
			return
		}
		if r.Method == http.MethodPut {
			select {
			case <-time.After(80 * time.Millisecond):
				_, _ = io.WriteString(w, `{"name":"daily"}`)
			case <-r.Context().Done():
			}
			return
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	client, err := New(server.URL, "key")
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient.Timeout = 20 * time.Millisecond
	if err := client.Ping(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ordinary request did not time out: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := client.StreamJobLogs(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil || !strings.Contains(string(data), "still streaming") {
		t.Fatalf("ordinary timeout broke SSE: %q %v", data, err)
	}
	if _, err := client.UpsertWorkflow(ctx, "demo-app", "daily", brainapi.UpsertWorkflowRequest{ImageRef: "registry.example.invalid/workflow:v1"}); err != nil {
		t.Fatalf("ordinary timeout broke image operation: %v", err)
	}
}

func TestClientDoesNotSendCredentialsAcrossRedirectOrigins(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/capture", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client, err := New(origin.URL, "api-sentinel")
	if err != nil {
		t.Fatal(err)
	}
	client.SetReauthToken("reauth-sentinel")
	if err := client.Ping(context.Background()); err == nil {
		t.Fatal("ordinary redirect accepted")
	}
	if body, err := client.StreamJobLogs(context.Background(), "run"); err == nil {
		body.Close()
		t.Fatal("stream redirect accepted")
	}
	if response, err := client.ProxyProjectPocketBase(context.Background(), "demo-app", nil); err != nil {
		t.Fatal(err)
	} else {
		response.Body.Close()
		if response.StatusCode != http.StatusTemporaryRedirect || response.Header.Get("Location") != target.URL+"/capture" {
			t.Fatal("proxy did not preserve redirect for browser")
		}
	}
	if _, err := client.UpsertWorkflow(context.Background(), "demo-app", "daily", brainapi.UpsertWorkflowRequest{ImageRef: "registry.example.invalid/workflow:v1"}); err == nil {
		t.Fatal("image operation redirect accepted")
	}
	if hits.Load() != 0 {
		t.Fatalf("redirect destination received %d authenticated requests", hits.Load())
	}
	for _, path := range []string{target.URL + "/capture", "//example.invalid/capture"} {
		if _, err := client.newRequest(context.Background(), http.MethodGet, path, nil); err == nil {
			t.Fatal("direct foreign URL accepted")
		}
	}
}

func TestClientAllowsSameOriginRedirectAndPreservesHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/ping" {
			http.Redirect(w, r, "/same", http.StatusFound)
			return
		}
		if r.Header.Get("X-API-Key") != "key" || r.Header.Get("X-Ovek-Reauth-Token") != "reauth" {
			t.Error("same-origin credentials lost")
		}
		_, _ = io.WriteString(w, "pong")
	}))
	defer server.Close()
	client, err := New(server.URL, "key")
	if err != nil {
		t.Fatal(err)
	}
	client.SetReauthToken("reauth")
	if err := client.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestClientBoundsResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/ping" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, strings.Repeat("x", maxErrorResponseBytes+1))
			return
		}
		_, _ = io.WriteString(w, `{"id":"`+strings.Repeat("x", maxJSONResponseBytes)+`"}`)
	}))
	defer server.Close()
	client, err := New(server.URL, "key")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized error was not bounded: %v", err)
	}
	if _, err := client.CreateRun(context.Background(), "demo-app", brainapi.CreateRunRequest{CapsuleRef: "registry.example.invalid/app:v1"}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized JSON was not bounded: %v", err)
	}
	if _, err := readResponseBytes(strings.NewReader("123456789"), 8); err == nil {
		t.Fatal("bounded reader silently truncated")
	}
}
