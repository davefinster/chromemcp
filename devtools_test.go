package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The stand-in for chrome-devtools-mcp in these tests is this test binary
// itself, started with stubPassthroughEnv set: an MCP server on stdio with
// a tool that answers, one that takes its time and one that never does.
const stubPassthroughEnv = "CHROMEMCP_TEST_STUB_PASSTHROUGH"

func TestMain(m *testing.M) {
	if os.Getenv(stubPassthroughEnv) != "" {
		runStubPassthrough()
		return
	}
	os.Exit(m.Run())
}

func runStubPassthrough() {
	server := mcp.NewServer(&mcp.Implementation{Name: "stub-devtools", Version: "0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "pid", Description: "this process's id"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return text(strconv.Itoa(os.Getpid())), nil, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "slow", Description: "answers after 800ms"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			time.Sleep(800 * time.Millisecond)
			return text("done"), nil, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "stall", Description: "never answers, whatever the client says"},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			select {}
		})
	server.Run(context.Background(), &mcp.StdioTransport{})
}

// stubPassthrough is a passthrough client whose subprocess is the stub.
func stubPassthrough(t *testing.T, timeout time.Duration) *devtoolsClient {
	t.Helper()
	t.Setenv(stubPassthroughEnv, "1")
	dc := newDevToolsClient("s-test", os.Args[0], 0, timeout, false)
	t.Cleanup(dc.close)
	return dc
}

// stubPID calls the stub's pid tool: which process answered.
func stubPID(t *testing.T, dc *devtoolsClient) int {
	t.Helper()
	res, err := dc.call(context.Background(), "pid", nil, "")
	if err != nil {
		t.Fatalf("pid: %v", err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("pid: %d content items", len(res.Content))
	}
	pid, err := strconv.Atoi(res.Content[0].(*mcp.TextContent).Text)
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// stallInFlight starts a call that the stub never answers and returns once
// the call has its turn, with the channel its outcome arrives on.
func stallInFlight(t *testing.T, dc *devtoolsClient) <-chan error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, err := dc.call(context.Background(), "stall", nil, "")
		errc <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); len(dc.gate) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the call never took its turn")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // for the request to reach the subprocess
	return errc
}

// waitGone fails the test unless the process exits (and is reaped) soon.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; {
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still there", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A call the subprocess never answers ends at the client's timeout, with
// the subprocess stopped and the next call served by a new one.
func TestPassthroughCallDeadline(t *testing.T) {
	const timeout = 2 * time.Second
	dc := stubPassthrough(t, timeout)
	first := stubPID(t, dc)

	began := time.Now()
	_, err := dc.call(context.Background(), "stall", nil, "")
	took := time.Since(began)
	if err == nil || !strings.Contains(err.Error(), "did not answer stall within 2s") {
		t.Fatalf("stalled call: err = %v, want it to say the subprocess did not answer", err)
	}
	if took < timeout || took > timeout+3*time.Second {
		t.Fatalf("stalled call took %s, want about %s", took, timeout)
	}
	waitGone(t, first)

	if second := stubPID(t, dc); second == first {
		t.Fatalf("the call after a stall was answered by the same process (%d)", first)
	}
}

// A call waiting behind a stalled one gives up too, rather than queue for
// as long as the stall lasts.
func TestPassthroughCallWaitsItsTurnOnlySoLong(t *testing.T) {
	dc := stubPassthrough(t, time.Minute)
	stubPID(t, dc)
	stalled := stallInFlight(t, dc)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err := dc.call(ctx, "pid", nil, "")
	if err == nil || !strings.Contains(err.Error(), "still busy with an earlier call") {
		t.Fatalf("queued call: err = %v, want it to say the passthrough is busy", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("queued call took %s to give up", took)
	}
	dc.close()
	<-stalled
}

// The time a call is allowed starts when it has its turn. A call that
// waited behind a slow one is not cut short for the time it waited, and
// its subprocess, which did nothing wrong, is not stopped.
func TestPassthroughCallTimeStartsAtItsTurn(t *testing.T) {
	dc := stubPassthrough(t, 1400*time.Millisecond)
	pid := stubPID(t, dc)
	first := make(chan error, 1)
	go func() {
		_, err := dc.call(context.Background(), "slow", nil, "")
		first <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); len(dc.gate) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the first call never took its turn")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 800ms behind the first and 800ms of its own: more than the 1.4s
	// allowed to a call, if the wait counted.
	if _, err := dc.call(context.Background(), "slow", nil, ""); err != nil {
		t.Fatalf("the call that waited its turn: %v", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("the first call: %v", err)
	}
	if again := stubPID(t, dc); again != pid {
		t.Fatalf("the subprocess was replaced (%d, then %d) though every call was answered", pid, again)
	}
}

// close returns at once with a call in flight, the call fails, the
// subprocess is gone, and no later call starts another.
func TestPassthroughCloseDuringCall(t *testing.T) {
	dc := stubPassthrough(t, time.Minute)
	pid := stubPID(t, dc)
	stalled := stallInFlight(t, dc)

	began := time.Now()
	dc.close()
	if took := time.Since(began); took > time.Second {
		t.Fatalf("close took %s with a call in flight; it must not wait for it", took)
	}
	select {
	case err := <-stalled:
		if !errors.Is(err, errDevToolsClosed) {
			t.Fatalf("stalled call: err = %v, want errDevToolsClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled call did not end when its subprocess was closed")
	}
	waitGone(t, pid)
	if _, err := dc.call(context.Background(), "pid", nil, ""); !errors.Is(err, errDevToolsClosed) {
		t.Fatalf("call after close: err = %v, want errDevToolsClosed", err)
	}
	if _, err := dc.listTools(context.Background()); !errors.Is(err, errDevToolsClosed) {
		t.Fatalf("listTools after close: err = %v, want errDevToolsClosed", err)
	}
}

// bareManager is a manager with no Chrome to launch: for what happens
// around sessions rather than in them.
func bareManager(t *testing.T) *manager {
	t.Helper()
	mgr, err := newManager(&managerConfig{
		SessionsDir: filepath.Join(t.TempDir(), "s"), IdentitiesDir: filepath.Join(t.TempDir(), "i"),
		Chrome: "/nonexistent", ViewportW: 1280, ViewportH: 800,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// bareSession registers a parked session: metadata and a directory.
func bareSession(t *testing.T, mgr *manager, id string, lastUsed time.Time) *session {
	t.Helper()
	dir := filepath.Join(mgr.cfg.SessionsDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &session{mgr: mgr, dir: dir, meta: sessionMeta{ID: id, Mode: modeHeadless, Created: lastUsed, Width: 1280, Height: 800}}
	s.lastUsed.Store(lastUsed.UnixNano())
	mgr.mu.Lock()
	mgr.sessions[id] = s
	mgr.mu.Unlock()
	return s
}

// Parking a session does not wait for a passthrough call that never
// returns. It did once: the park held the session's lock for as long as
// the call lasted, and everything that then wanted the session -- the
// reaper, on its way to every other session, and each new session that
// needed this one parked first -- waited with it.
func TestParkDoesNotWaitForPassthrough(t *testing.T) {
	mgr := bareManager(t)
	s := bareSession(t, mgr, "s-stalled", time.Now())
	s.devtools = stubPassthrough(t, time.Minute)
	stubPID(t, s.devtools)
	stalled := stallInFlight(t, s.devtools)

	parked := make(chan struct{})
	go func() {
		s.mu.Lock()
		s.park()
		s.mu.Unlock()
		close(parked)
	}()
	select {
	case <-parked:
	case <-time.After(3 * time.Second):
		t.Fatal("park is waiting for a passthrough call that never returns")
	}
	if s.devtools != nil {
		t.Fatal("the parked session kept its passthrough")
	}
	select {
	case err := <-stalled:
		if !errors.Is(err, errDevToolsClosed) {
			t.Fatalf("stalled call: err = %v, want errDevToolsClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled call outlived the park")
	}
}

func TestPassthroughTimeoutDefault(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		if got := newDevToolsClient("s", "x", 0, d, false).timeout; got != defaultDevToolsTimeout {
			t.Errorf("timeout %s: got %s, want the default %s", d, got, defaultDevToolsTimeout)
		}
	}
	if got := newDevToolsClient("s", "x", 0, 5*time.Second, false).timeout; got != 5*time.Second {
		t.Errorf("timeout 5s: got %s", got)
	}
}
