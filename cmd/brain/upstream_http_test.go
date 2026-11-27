package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dockertypes "github.com/docker/docker/api/types"
	dockercontainer "github.com/docker/docker/api/types/container"
)

func TestRuntimeControlTimeoutDoesNotLimitWaitStreams(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-time.After(100 * time.Millisecond):
			_, _ = io.WriteString(w, `{"StatusCode":0}`)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	client := &http.Client{Transport: runtimeControlTransport{base: http.DefaultTransport, timeout: 20 * time.Millisecond}}
	for _, path := range []string{"/v1.44/containers/test/json", "/v1.44/containers/test/wait", "/v1.44/containers/test/logs", "/v1.44/images/create"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		response, err := client.Do(request)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		_, err = io.ReadAll(response.Body)
		response.Body.Close()
		cancel()
		if strings.HasSuffix(path, "/json") {
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("control body did not time out: %v", err)
			}
		} else if err != nil {
			t.Fatalf("short control timeout broke %s: %v", path, err)
		}
	}
}

type stalledPocketBaseExecClient struct {
	*fakeDockerClient
	writer net.Conn
}

func (client *stalledPocketBaseExecClient) ContainerExecAttach(context.Context, string, dockercontainer.ExecAttachOptions) (dockertypes.HijackedResponse, error) {
	writer, reader := net.Pipe()
	client.writer = writer
	return dockertypes.HijackedResponse{Conn: reader, Reader: bufio.NewReader(reader)}, nil
}

func TestPocketBaseExecCancellationClosesHijackedStream(t *testing.T) {
	client := &stalledPocketBaseExecClient{fakeDockerClient: &fakeDockerClient{containerInspectResponse: managedRunningPocketBaseInspectResponse("demo-app", "pb-id")}}
	runtime := newDockerRuntime(client)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := runtime.UpsertProjectPocketBaseSuperuser(ctx, "demo-app", "synthetic@example.invalid", "sentinel-password")
	if client.writer != nil {
		defer client.writer.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "sentinel-password") {
		t.Fatalf("hijacked exec did not cancel safely: %v", err)
	}
}

func TestPocketBaseExecOutputAndFrameSizesAreBounded(t *testing.T) {
	for _, output := range []string{strings.Repeat("x", maxUpstreamErrorBytes+1), string([]byte{1, 0, 0, 0, 255, 255, 255, 255})} {
		client := &fakeDockerClient{containerInspectResponse: managedRunningPocketBaseInspectResponse("demo-app", "pb-id"), containerExecAttachOutput: output}
		if err := newDockerRuntime(client).UpsertProjectPocketBaseSuperuser(context.Background(), "demo-app", "synthetic@example.invalid", "sentinel-password"); err == nil {
			t.Fatal("oversized/malformed exec output accepted")
		}
	}
}

func TestRegistryCleanupHonorsShorterCallerDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := newRegistryArtifactCleaner("registry.test", server.URL, nil).CleanupImage(ctx, "registry.test/app:v1")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cleanup ignored caller deadline: %v", err)
	}
}

func TestPocketBaseProxyForwardsRedirectWithoutFollowingIt(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/destination", http.StatusFound)
	}))
	defer upstream.Close()
	db := newTestDB(t)
	runtime := &fakeProjectPocketBaseRuntime{proxyTarget: upstream.URL}
	service, _, _, _ := newTestProjectPocketBaseServiceWithRuntime(t, db, runtime)
	request := httptest.NewRequest(http.MethodGet, "/proxy?target=/", nil)
	request.Header.Set("Authorization", "Bearer synthetic-secret")
	response := httptest.NewRecorder()
	if err := service.Proxy(response, request, "demo-app"); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusFound || response.Header().Get("Location") != target.URL+"/destination" || hits.Load() != 0 {
		t.Fatal("proxy followed a credential-bearing upstream redirect")
	}
}

func TestRuntimeControlBodyIsBoundedAndCancelClosesContext(t *testing.T) {
	var captured context.Context
	transport := runtimeControlTransport{timeout: time.Second, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		captured = r.Context()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", maxUpstreamResponseBytes+1)))}, nil
	})}
	request := httptest.NewRequest(http.MethodGet, "http://runtime/v1.44/containers/test/json", nil)
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(response.Body); !errors.Is(err, errUpstreamResponseTooLarge) {
		t.Fatalf("response was not bounded: %v", err)
	}
	response.Body.Close()
	if !errors.Is(captured.Err(), context.Canceled) {
		t.Fatal("response close retained control timer/context")
	}
}

func TestRuntimeControlWrapperPreservesSDKDialer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.44")
		w.Header().Set("Ostype", "linux")
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			return
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	client, err := newDockerCompatClient("tcp://" + server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := client.Dialer()(ctx)
	if err != nil {
		t.Fatalf("exec/hijack dialer broken: %v", err)
	}
	conn.Close()
	short, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if _, err := client.ContainerInspect(short, "test"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SDK ignored shorter context: %v", err)
	}
}

func TestPodmanPullBoundsResponseAndKeepsCredentialRedirectPrivate(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("reference") == "redirect" {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", maxUpstreamResponseBytes+1))
	}))
	defer server.Close()
	puller, err := newPodmanImagePuller(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	credential := &registryCredentialSecret{Username: "synthetic", Password: "sentinel-secret"}
	if err := puller.PullImage(context.Background(), "oversize", false, credential); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("oversized pull response accepted: %v", err)
	}
	if err := puller.PullImage(context.Background(), "redirect", false, credential); err == nil || strings.Contains(err.Error(), "sentinel-secret") {
		t.Fatalf("redirect accepted or credential exposed: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("Podman redirect leaked credential-bearing URL via Referer")
	}
}

func TestPodmanPullHasOperationDeadlineAndHonorsCallerCancellation(t *testing.T) {
	var captured context.Context
	puller := &podmanServiceImagePuller{baseURL: "http://runtime", client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		captured = r.Context()
		deadline, ok := captured.Deadline()
		if !ok || time.Until(deadline) > imagePullTimeout {
			t.Error("pull has no operation deadline")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	if err := puller.PullImage(context.Background(), "test", false, nil); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(captured.Err(), context.Canceled) {
		t.Fatal("pull context was not released")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	pullerInterface, err := newPodmanImagePuller(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := pullerInterface.PullImage(ctx, "test", false, nil); err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("pull ignored shorter caller budget")
	}
}

type unusedRegistryBody struct{ closed bool }

func (body *unusedRegistryBody) Read([]byte) (int, error) {
	return 0, errors.New("registry body must not be drained")
}
func (body *unusedRegistryBody) Close() error { body.closed = true; return nil }

func TestRegistryCleanupBoundsOperationWithoutReadingUnusedBodies(t *testing.T) {
	var bodies []*unusedRegistryBody
	cleaner := newRegistryArtifactCleaner("registry.test", "http://registry.test", registryHTTPClientFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > upstreamControlTimeout {
			t.Fatal("cleanup not bounded")
		}
		body := &unusedRegistryBody{}
		bodies = append(bodies, body)
		status := http.StatusAccepted
		if r.Method == http.MethodGet {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Docker-Content-Digest": []string{"sha256:test"}}, Body: body}, nil
	}))
	if err := cleaner.CleanupImage(context.Background(), "registry.test/app:v1"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || !bodies[0].closed || !bodies[1].closed {
		t.Fatal("unused registry bodies not closed")
	}
}

func TestPocketBaseProxySetupIsBoundedButTransfersAreNotTimedOut(t *testing.T) {
	client := newPocketBaseProxyHTTPClient()
	transport := client.Transport.(*http.Transport)
	if client.Timeout != 0 || transport.ResponseHeaderTimeout != upstreamControlTimeout || transport.MaxResponseHeaderBytes != 32<<10 {
		t.Fatal("incorrect proxy setup/stream bounds")
	}
	transport.ResponseHeaderTimeout = 20 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stall" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-time.After(80 * time.Millisecond):
			_, _ = io.WriteString(w, "streamed")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	if response, err := client.Get(server.URL + "/stall"); err == nil {
		response.Body.Close()
		t.Fatal("stalled upstream header accepted")
	}
	response, err := client.Get(server.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || string(data) != "streamed" {
		t.Fatalf("header deadline limited response transfer: %q %v", data, err)
	}
}

func TestWorkflowStopControlDeadlineFitsGraceAndHonorsParent(t *testing.T) {
	for _, tc := range []struct {
		query  string
		parent time.Duration
		want   time.Duration
	}{
		{"45", time.Minute, 50 * time.Second}, {"45", time.Second, time.Second}, {"5", time.Minute, upstreamControlTimeout}, {"-1", time.Minute, upstreamControlTimeout}, {"999999", time.Minute, upstreamControlTimeout},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), tc.parent)
		transport := runtimeControlTransport{timeout: upstreamControlTimeout, base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			remaining := time.Until(deadline)
			if !ok || remaining > tc.want || remaining < tc.want-time.Second/2 {
				t.Fatalf("stop t=%s parent=%s remaining=%s want=%s", tc.query, tc.parent, remaining, tc.want)
			}
			return &http.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://fixture/v1.41/containers/fixture/stop?t="+tc.query, nil)
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		cancel()
	}
}
