package main

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"
)

const defaultShutdownTimeout = 5 * time.Second

// sleepContext waits for d or returns false immediately if ctx is cancelled.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// connectionLifetime manages the WhatsApp socket context so SIGINT/SIGTERM
// cancels connection attempts during startup/pairing, but once detached for
// steady-state operation the established socket stays alive through HTTP drain
// and is cancelled only at the explicit disconnect step.
type connectionLifetime struct {
	ctx         context.Context
	cancel      context.CancelFunc
	stopForward func() bool
}

func newConnectionLifetime(startupCtx context.Context) *connectionLifetime {
	ctx, cancel := context.WithCancel(context.Background())
	var stopForward func() bool
	if startupCtx != nil {
		stopForward = context.AfterFunc(startupCtx, cancel)
	}
	return &connectionLifetime{
		ctx:         ctx,
		cancel:      cancel,
		stopForward: stopForward,
	}
}

func (l *connectionLifetime) Context() context.Context {
	if l == nil {
		return context.Background()
	}
	return l.ctx
}

// DetachFromStartup stops forwarding startupCtx cancellation to the connection
// context. Returns false if startupCtx had already fired before detachment.
func (l *connectionLifetime) DetachFromStartup() bool {
	if l == nil {
		return false
	}
	if l.stopForward != nil && !l.stopForward() {
		return false
	}
	return l.ctx.Err() == nil
}

func (l *connectionLifetime) Cancel() {
	if l == nil {
		return
	}
	if l.stopForward != nil {
		l.stopForward()
	}
	l.cancel()
}

// managedHTTPServer wraps an *http.Server with a cancellable shutdown/request
// base context and an in-flight handler WaitGroup so shutdown can drain
// gracefully first, then cancel lingering handlers and wait for them to unwind
// before disconnecting or closing storage.
type managedHTTPServer struct {
	server      *http.Server
	ln          net.Listener
	shutdownCtx context.Context
	cancelReqs  context.CancelFunc
	wg          sync.WaitGroup
}

func newManagedHTTPServer(handler http.Handler) *managedHTTPServer {
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	return newManagedHTTPServerWithContext(reqCtx, cancelReqs, handler)
}

func newManagedHTTPServerWithContext(reqCtx context.Context, cancelReqs context.CancelFunc, handler http.Handler) *managedHTTPServer {
	if reqCtx == nil {
		reqCtx, cancelReqs = context.WithCancel(context.Background())
	}
	m := &managedHTTPServer{
		shutdownCtx: reqCtx,
		cancelReqs:  cancelReqs,
	}
	tracked := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.wg.Add(1)
		defer m.wg.Done()
		handler.ServeHTTP(w, r)
	})
	m.server = &http.Server{
		Handler:     tracked,
		BaseContext: func(net.Listener) context.Context { return reqCtx },
	}
	return m
}

func (m *managedHTTPServer) waitHandlers(timeout time.Duration) bool {
	if m == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// bgTracker coordinates bridge background goroutines (history sync, contact
// sync, LID migration, app-state fetch) so shutdown cancels them and waits for
// them to finish before disconnecting or closing storage.
type bgTracker struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func newBGTracker(parent context.Context) *bgTracker {
	ctx, cancel := context.WithCancel(parent)
	return &bgTracker{ctx: ctx, cancel: cancel}
}

// Go starts fn in a tracked goroutine unless shutdown has already started.
func (b *bgTracker) Go(fn func(context.Context)) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return false
	}
	b.wg.Add(1)
	b.mu.Unlock()

	go func() {
		defer b.wg.Done()
		fn(b.ctx)
	}()
	return true
}

// Cancel marks the tracker closed to new tasks and cancels its context.
func (b *bgTracker) Cancel() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cancel()
}

// CancelAndWait cancels all tracked background work and waits up to timeout for
// running tasks to finish. Returns true if all tasks exited within timeout.
func (b *bgTracker) CancelAndWait(timeout time.Duration) bool {
	if b == nil {
		return true
	}
	b.Cancel()

	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// shutdownBridge performs ordered graceful shutdown:
//  1. Cancel background tasks so they begin unwinding immediately.
//  2. Stop accepting new HTTP requests and drain in-flight requests up to
//     timeout without cancelling their request context yet. If graceful drain
//     times out, cancel the server's request BaseContext, close lingering
//     connections, and wait for active handlers to unwind.
//  3. Wait for tracked background work to finish within timeout.
//  4. Disconnect the WhatsApp client (if any).
//  5. Close storage handles only after active HTTP handlers and background
//     tasks have exited (so storage is never closed out from under active work).
//
// Returns true if all active handlers and background tasks exited cleanly
// before storage was closed.
func shutdownBridge(
	srv *managedHTTPServer,
	bg *bgTracker,
	disconnect func(),
	closeStorage func(),
	timeout time.Duration,
) bool {
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}

	// Signal background tasks to begin unwinding immediately.
	if bg != nil {
		bg.Cancel()
	}

	httpDrained := true
	if srv != nil && srv.server != nil {
		httpCtx, cancel := context.WithTimeout(context.Background(), timeout)
		err := srv.server.Shutdown(httpCtx)
		cancel()
		if err != nil {
			// Graceful drain expired: cancel active handlers' request/shutdown
			// context, force-close lingering sockets, and wait for handlers to unwind.
			if srv.cancelReqs != nil {
				srv.cancelReqs()
			}
			_ = srv.server.Close()
			httpDrained = srv.waitHandlers(timeout)
		} else {
			// Wait for any already-accepted handler whose caller disconnected
			// before cancelling the server's shutdown context.
			httpDrained = srv.waitHandlers(timeout)
			if srv.cancelReqs != nil {
				srv.cancelReqs()
			}
			if !httpDrained {
				httpDrained = srv.waitHandlers(timeout)
			}
		}
	}

	bgDone := true
	if bg != nil {
		bgDone = bg.CancelAndWait(timeout)
	}

	if disconnect != nil {
		disconnect()
	}

	// If anything was still unwinding when disconnect ran, give it one brief
	// chance to exit after network disconnection before closing storage.
	if !httpDrained && srv != nil {
		httpDrained = srv.waitHandlers(timeout)
	}
	if !bgDone && bg != nil {
		bgDone = bg.CancelAndWait(timeout)
	}

	if httpDrained && bgDone && closeStorage != nil {
		closeStorage()
	}
	return httpDrained && bgDone
}
