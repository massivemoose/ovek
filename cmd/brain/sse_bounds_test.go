package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestSSEStalledReaderReleasesHandler(t *testing.T) {
	for _, cancelWrite := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancellation"}[cancelWrite], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			done := make(chan error, 1)
			timeout := 50 * time.Millisecond
			if cancelWrite {
				timeout = 10 * time.Second
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stream, release := newSSEWriter(ctx, w, timeout)
				defer release()
				close(started)
				data := strings.Repeat("x", 64<<10)
				for i := 0; i < 4096; i++ {
					if _, err := io.WriteString(stream, data); err != nil {
						done <- err
						return
					}
					if err := flushSSE(stream); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}))
			defer server.Close()
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetReadBuffer(1024)
			}
			if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			<-started
			if cancelWrite {
				time.Sleep(50 * time.Millisecond)
				cancel()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("non-reading client consumed entire stream")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("stalled reader kept handler alive")
			}
		})
	}
}

func TestSSEHealthyIdleStreamAndConnectionReuse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			_, _ = io.WriteString(w, "reused")
			return
		}
		stream, release := newSSEWriter(r.Context(), w, 20*time.Millisecond)
		defer release()
		for i := 0; i < 3; i++ {
			if err := writeSSEEvent(stream, "", "healthy"); err != nil {
				return
			}
			if flushSSE(stream) != nil {
				return
			}
			time.Sleep(60 * time.Millisecond)
		}
	}))
	defer server.Close()
	client := server.Client()
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || strings.Count(string(data), "data: healthy") != 3 {
		t.Fatalf("idle stream interrupted: %q %v", data, err)
	}
	reused := false
	request, err := http.NewRequest(http.MethodGet, server.URL+"/next", nil)
	if err != nil {
		t.Fatal(err)
	}
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}))
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err = io.ReadAll(response.Body)
	if err != nil || string(data) != "reused" {
		t.Fatalf("deadline contaminated next request: %q %v", data, err)
	}
	if !reused {
		t.Fatal("healthy stream did not preserve connection reuse")
	}
}

type failingSSEFlusher struct {
	*httptest.ResponseRecorder
	flushes int
}

func (writer *failingSSEFlusher) FlushError() error { writer.flushes++; return io.ErrClosedPipe }

func TestSSEFlushFailureStopsBeforeReadingMoreLogs(t *testing.T) {
	writer := &failingSSEFlusher{ResponseRecorder: httptest.NewRecorder()}
	stream, release := newSSEWriter(context.Background(), writer, time.Second)
	defer release()
	reader := io.NopCloser(strings.NewReader("first\nsecond\n"))
	err := streamSSELogReader(context.Background(), stream, stream, reader)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("flush error ignored: %v", err)
	}
	if _, err := stream.Write([]byte("error event")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("failed stream retried: %v", err)
	}
	if writer.flushes != 1 {
		t.Fatalf("failed flush retried %d times", writer.flushes)
	}
}

func TestSSERuntimeReaderClosesOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	response := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() { done <- streamSSELogReader(ctx, response, response, reader) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("runtime log reader remained blocked")
	}
	if _, err := writer.Write([]byte("after cancel")); err == nil {
		t.Fatal("runtime reader was not closed")
	}
}
