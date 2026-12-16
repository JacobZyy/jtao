package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openOverviewStream(t *testing.T, base string) *http.Response {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(base + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("unexpected stream response: %s %v", res.Status, res.Header)
	}
	const comment = ": connected\n\n"
	buf := make([]byte, len(comment))
	if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != comment {
		t.Fatalf("initial comment = %q, err = %v", buf, err)
	}
	return res
}

func waitForReaders(t *testing.T, s *Server, n int) *snapshotCall {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.snapshots.mu.Lock()
		for _, call := range s.snapshots.entries {
			if call.waiters == n {
				s.snapshots.mu.Unlock()
				return call
			}
		}
		s.snapshots.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %d readers sharing one snapshot", n)
	return nil
}

func TestEventsFlushBeforeCollectionAndShareOverview(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	var calls atomic.Int32
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	s := &Server{
		PollInterval: time.Minute,
		ResolveWorkspaces: func() ([]string, error) {
			calls.Add(1)
			<-gate
			return nil, nil
		},
		ScanFunc: func(string, int) ([]string, error) { return nil, nil },
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(release)

	// The gate stays closed until both clients have received the entire comment.
	first := openOverviewStream(t, ts.URL)
	second := openOverviewStream(t, ts.URL)
	get := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleOverview(get, httptest.NewRequest("GET", "/api/overview", nil))
	}()
	waitForReaders(t, s, 3)
	first.Body.Close()
	waitForReaders(t, s, 2)
	release()
	<-done
	if get.Code != 200 || !json.Valid(get.Body.Bytes()) {
		t.Fatalf("overview: %d %s", get.Code, get.Body)
	}
	readFrame := func(res *http.Response) string {
		t.Helper()
		reader := bufio.NewReader(res.Body)
		if line, err := reader.ReadString('\n'); err != nil || line != "event: overview\n" {
			t.Fatalf("event = %q, err = %v", line, err)
		}
		line, err := reader.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "data: ") {
			t.Fatalf("data = %q, err = %v", line, err)
		}
		return strings.TrimSpace(strings.TrimPrefix(line, "data: "))
	}
	if readFrame(second) != strings.TrimSpace(get.Body.String()) || readFrame(openOverviewStream(t, ts.URL)) != strings.TrimSpace(get.Body.String()) || calls.Load() != 1 {
		t.Fatalf("expected identical snapshots from one collection, calls = %d", calls.Load())
	}

	resp, err := http.Post(ts.URL+"/api/workspaces/scan", "application/json", strings.NewReader(`{"rootDir":"."}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	readFrame(openOverviewStream(t, ts.URL))
	if resp.StatusCode != 200 || calls.Load() != 2 {
		t.Fatalf("scan status = %d, collections = %d", resp.StatusCode, calls.Load())
	}
}

func TestEventsShutdownDuringCollection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	gate := make(chan struct{})
	s := &Server{ResolveWorkspaces: func() ([]string, error) {
		<-gate
		return nil, nil
	}}
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	ts.Start()
	defer ts.Close()
	defer cancel()
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	stream := openOverviewStream(t, ts.URL)
	defer stream.Body.Close()
	call := waitForReaders(t, s, 1)
	cancel()
	timeout, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	if err := ts.Config.Shutdown(timeout); err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case <-call.done:
	case <-timeout.Done():
		t.Fatal("abandoned collection did not exit")
	}
	if len(s.snapshots.entries) != 0 {
		t.Fatal("abandoned snapshot retained")
	}
}

type disconnectedStream struct {
	*httptest.ResponseRecorder
}

func (w disconnectedStream) Write(p []byte) (int, error) {
	if w.Flushed {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func TestEventsStopsOnFailedOverviewWrite(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	s := &Server{ResolveWorkspaces: func() ([]string, error) { return nil, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	w := disconnectedStream{httptest.NewRecorder()}
	s.handleEvents(w, httptest.NewRequestWithContext(ctx, "GET", "/api/events", nil))
	if ctx.Err() != nil || w.Body.String() != ": connected\n\n" {
		t.Fatalf("expected handler to exit on first failed frame, context = %v, body = %q", ctx.Err(), w.Body)
	}
}
