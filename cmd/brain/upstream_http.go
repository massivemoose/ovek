package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	upstreamControlTimeout   = 30 * time.Second
	imagePullTimeout         = 10 * time.Minute
	maxUpstreamResponseBytes = 4 << 20
	maxUpstreamErrorBytes    = 64 << 10
)

var errUpstreamResponseTooLarge = errors.New("upstream response exceeds size limit")

func readUpstreamBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errUpstreamResponseTooLarge
	}
	return data, nil
}

// The SDK's wait/log/image streams retain their caller's operation context.
type runtimeControlTransport struct {
	base    http.RoundTripper
	timeout time.Duration
}

func (transport runtimeControlTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	path := request.URL.Path
	if strings.HasSuffix(path, "/wait") || strings.HasSuffix(path, "/logs") || strings.HasSuffix(path, "/images/create") {
		return transport.base.RoundTrip(request)
	}
	timeout := transport.timeout
	// A workflow's bounded SIGTERM grace may exceed the ordinary control request limit.
	if request.Method == http.MethodPost && strings.Contains(path, "/containers/") && strings.HasSuffix(path, "/stop") {
		seconds, err := strconv.Atoi(request.URL.Query().Get("t"))
		if err == nil && seconds >= 0 && seconds <= workflowStopTimeoutSeconds {
			timeout = max(timeout, time.Duration(seconds)*time.Second+5*time.Second)
		}
	}
	ctx, cancel := context.WithTimeout(request.Context(), timeout)
	response, err := transport.base.RoundTrip(request.Clone(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	limit := int64(maxUpstreamResponseBytes)
	if response.StatusCode >= http.StatusBadRequest {
		limit = maxUpstreamErrorBytes
	}
	if response.ContentLength > limit {
		response.Body.Close()
		cancel()
		return nil, errUpstreamResponseTooLarge
	}
	response.Body = &runtimeControlBody{ReadCloser: response.Body, reader: &io.LimitedReader{R: response.Body, N: limit + 1}, cancel: cancel}
	return response, nil
}

type runtimeControlBody struct {
	io.ReadCloser
	reader *io.LimitedReader
	cancel context.CancelFunc
}

func (body *runtimeControlBody) Read(p []byte) (int, error) {
	n, err := body.reader.Read(p)
	if body.reader.N == 0 {
		return n, errUpstreamResponseTooLarge
	}
	return n, err
}
func (body *runtimeControlBody) Close() error {
	body.cancel()
	return body.ReadCloser.Close()
}

func newPocketBaseProxyHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = upstreamControlTimeout
	transport.MaxResponseHeaderBytes = 32 << 10
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
