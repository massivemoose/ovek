package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const sseWriteTimeout = 15 * time.Second

type sseWriter struct {
	writer     http.ResponseWriter
	controller *http.ResponseController
	ctx        context.Context
	timeout    time.Duration
	err        error
}

func newSSEWriter(ctx context.Context, w http.ResponseWriter, timeout time.Duration) (*sseWriter, func()) {
	stream := &sseWriter{writer: w, controller: http.NewResponseController(w), ctx: ctx, timeout: timeout}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = stream.controller.SetWriteDeadline(time.Now())
	})
	return stream, func() {
		if !stop() {
			<-done
		}
		if ctx.Err() != nil || stream.err != nil {
			_ = stream.controller.SetWriteDeadline(time.Now())
		} else {
			_ = stream.controller.SetWriteDeadline(time.Time{})
		}
	}
}

func (stream *sseWriter) prepareWrite() error {
	if stream.err != nil {
		return stream.err
	}
	if err := stream.controller.SetWriteDeadline(time.Now().Add(stream.timeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		stream.err = err
	}
	if err := stream.ctx.Err(); err != nil {
		stream.err = err
	}
	return stream.err
}

func (stream *sseWriter) Write(data []byte) (int, error) {
	if err := stream.prepareWrite(); err != nil {
		return 0, err
	}
	n, err := stream.writer.Write(data)
	stream.err = err
	return n, err
}

func (stream *sseWriter) Flush() {
	_ = stream.FlushError()
}

func (stream *sseWriter) FlushError() error {
	if stream.prepareWrite() != nil {
		return stream.err
	}
	stream.err = stream.controller.Flush()
	return stream.err
}

func flushSSE(flusher http.Flusher) error {
	if flusher, ok := flusher.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	flusher.Flush()
	return nil
}
