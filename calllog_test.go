package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// logLines collects what a call log writes.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// find returns the first line holding every one of parts, waiting a while
// for it to be written.
func (l *logLines) find(t *testing.T, parts ...string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, line := range l.all() {
			ok := true
			for _, p := range parts {
				ok = ok && strings.Contains(line, p)
			}
			if ok {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line with %q in:\n%s", parts, strings.Join(l.all(), "\n"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// testCallLog is a call log that writes to the returned lines and reports
// a running call after 40ms, then every 80ms.
func testCallLog() (*callLog, *logLines) {
	lines := &logLines{}
	cl := newCallLog()
	cl.logf, cl.first, cl.most = lines.logf, 40*time.Millisecond, 80*time.Millisecond
	return cl, lines
}

func TestLogURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"https://www.example.com/", "https://www.example.com/"},
		{"https://WWW.Example.com/a/b.html", "https://www.example.com/a/b.html"},
		{"https://shop.example/search?q=blue+suede+shoes&page=2", "https://shop.example/search?…"},
		{"https://app.example/inbox#/thread/abc", "https://app.example/inbox#…"},
		{"https://example.com/cb?code=SECRETCODE#access_token=SECRETTOKEN", "https://example.com/cb?…#…"},
		{"https://dave:hunter2@example.com:8443/x", "https://example.com:8443/x"},
		// What is written stays; what is generated goes.
		{"https://www.amazon.com/dp/B0CHX1W1XY", "https://www.amazon.com/dp/B0CHX1W1XY"},
		{"https://blog.example/how-to-descale-a-kettle-in-2026", "https://blog.example/how-to-descale-a-kettle-in-2026"},
		{"https://www.amazon.com/gp/your-account/order-details/113-1234567-1234567", "https://www.amazon.com/gp/your-account/order-details/113-1234567-1234567"},
		{"https://docs.google.com/document/d/1BxiMVs0XRA5nFMdKvBdBZjgmUUqptlbs74OgvE2upms/edit", "https://docs.google.com/document/d/<id>/edit"},
		{"https://example.com/reset/9f8e7d6c5b4a39281706f5e4d3c2b1a0", "https://example.com/reset/<id>"},
		{"https://example.com/share/550e8400-e29b-41d4-a716-446655440000/view", "https://example.com/share/<id>/view"},
		{"https://example.com/t/a1B-c2D_e3F-g4H_i5J-k6L", "https://example.com/t/<id>"},
		{"https://example.com/auth/eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.SflKxwRJSMeKKF2QT4fw", "https://example.com/auth/<id>"},
		{"https://mail.example/u/someone@example.org/inbox", "https://mail.example/u/<id>/inbox"},
		{"https://mail.example/u/someone%40example.org/inbox", "https://mail.example/u/<id>/inbox"},
		{"https://pay.example/card/4111111111111111", "https://pay.example/card/<id>"},
		// Not addresses of pages.
		{"about:blank", "about:blank"},
		{"data:text/html,<h1>secret</h1>", "data:text/html,…"},
		{"data:image/png;base64,iVBORw0KGgo=", "data:image/png,…"},
		{"javascript:alert('secret')", "javascript:…"},
		{"mailto:someone@example.org", "mailto:…"},
		{"file:///home/dave/taxes-2025.pdf", "file:…"},
		{"blob:https://example.com/550e8400-e29b-41d4-a716-446655440000", "blob:https://example.com/<id>"},
		{"chrome://settings/passwords", "chrome://settings/passwords"},
		// As an agent may give them.
		{"example.com/a?token=abc", "example.com/a?…"},
		{"  https://example.com/x  ", "https://example.com/x"},
		{"", ""},
		{"https://exa mple.com/%zz", "<24 chars, not a URL>"},
	} {
		if got := logURL(c.in); got != c.want {
			t.Errorf("logURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	long := logURL("https://example.com/" + strings.Repeat("ab/", 200))
	if len([]rune(long)) > 201 || !strings.Contains(long, "…") {
		t.Errorf("a long URL was not cut short: %d characters", len([]rune(long)))
	}
}

func TestLogKey(t *testing.T) {
	for in, want := range map[string]string{
		"Enter": "Enter", "ArrowDown": "ArrowDown", "F5": "F5", "Control+a": "Control+a", "Meta+Shift+z": "Meta+Shift+z",
		"a": "<a character>", "7": "<a character>", "Shift+a": "<a character>", "shift + A": "<a character>", "+": "<a character>",
		"é": "<a character>", "Enter\nfake line": "<15 chars>", "hunter2": "<7 chars>", "Control+hunter2": "<15 chars>",
	} {
		if got := logKey(in); got != want {
			t.Errorf("logKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLogArgs(t *testing.T) {
	for _, c := range []struct{ tool, args, session, want string }{
		{"session_list", ``, "", ""},
		{"browser_click", `{"session_id":"s-d1f08856","ref":"e12","screenshot":false}`, "s-d1f08856", "ref=e12 screenshot=false"},
		{"browser_click", `{"session_id":"s-1","text":"Pay with PayPal","x":10.5,"y":220}`, "s-1", "text=<15 chars> x=10.5 y=220"},
		{"browser_type", `{"session_id":"s-1","selector":"input[name=q]","text":"hunter2","clear":true,"submit":true}`, "s-1",
			`clear=true selector="input[name=q]" submit=true text=<7 chars>`},
		{"browser_navigate", `{"session_id":"s-1","url":"https://shop.example/cart?promo=XYZ","timeout_ms":5000}`, "s-1",
			"timeout_ms=5000 url=https://shop.example/cart?…"},
		{"browser_press", `{"session_id":"s-1","key":"Enter","repeat":3}`, "s-1", "key=Enter repeat=3"},
		{"browser_press", `{"session_id":"s-1","key":"4"}`, "s-1", "key=<a character>"},
		{"browser_evaluate", `{"session_id":"s-1","expression":"document.cookie"}`, "s-1", "expression=<15 chars>"},
		{"browser_select", `{"session_id":"s-1","ref":"e3","value":"1987"}`, "s-1", "ref=e3 value=<4 chars>"},
		{"browser_wait", `{"session_id":"s-1","text":"Order placed","url_contains":"/thank-you","gone":false}`, "s-1",
			`gone=false text=<12 chars> url_contains="/thank-you"`},
		{"browser_upload", `{"session_id":"s-1","ref":"e9","files":["passport scan.PDF","me.jpeg","notes"]}`, "s-1",
			"files=3 (*.pdf, *.jpeg, *) ref=e9"},
		{"file_put", `{"session_id":"s-1","name":"tax-return-2025.pdf","content":"JVBERi0xLjcK"}`, "s-1", "name=*.pdf content=<12 chars>"},
		{"identity_save", `{"session_id":"s-1","name":"dave-personal","note":"logged into the bank","overwrite":true}`, "s-1",
			"name=dave-personal note=<20 chars> overwrite=true"},
		{"session_start", `{"device":"mac","mode":"headful","identity":"dave-personal-mac","label":"Order the modem","viewport":"1280x800","timezone":"America/Los_Angeles","url":"https://example.com/?a=b"}`, "",
			"device=mac identity=dave-personal-mac label=<15 chars> mode=headful timezone=America/Los_Angeles url=https://example.com/?… viewport=1280x800"},
		{"devtools_call", `{"session_id":"s-1","tool":"fill","arguments":{"uid":"1_7","value":"4111 1111 1111 1111","pageId":2,"includeSnapshot":true}}`, "s-1",
			"arguments={includeSnapshot=true pageId=2 uid=1_7 value=<19 chars>} tool=fill"},
		{"devtools_call", `{"session_id":"s-1","tool":"evaluate_script","arguments":{"function":"() => localStorage.token","args":[{"uid":"1_2"}]}}`, "s-1",
			"arguments={args=<list of 1> function=<24 chars>} tool=evaluate_script"},
		{"devtools_call", `{"session_id":"s-1","tool":"navigate_page","arguments":{"type":"url","url":"https://example.com/a?b=c"}}`, "s-1",
			"arguments={type=url url=https://example.com/a?…} tool=navigate_page"},
		// What nobody listed is shown by its length, or its shape.
		{"some_new_tool", `{"session_id":"s-1","password":"hunter2","count":2,"opts":{"k":"v"},"list":["a","b"],"none":null}`, "s-1",
			"count=2 list=<list of 2> opts=<object> password=<7 chars>"},
		// A listed word that is no word.
		{"session_start", `{"device":"mac\nchromemcp: call 1 ended","mode":"a mode with a space"}`, "", `device=<27 chars> mode="a mode with a space"`},
		{"browser_read", `{"session_id":"not an id / at all"}`, "<18 chars>", ""},
		{"browser_read", `["not","an","object"]`, "", "arguments=<21 bytes, not an object>"},
	} {
		session, got, _ := logArgs(c.tool, json.RawMessage(c.args))
		if session != c.session || got != c.want {
			t.Errorf("logArgs(%s, %s)\n got session %q, %q\nwant session %q, %q", c.tool, c.args, session, got, c.session, c.want)
		}
	}
}

func TestScrub(t *testing.T) {
	_, _, hidden := logArgs("browser_type", json.RawMessage(
		`{"session_id":"s-1","text":"correct horse battery staple","selector":"#pw","value":"ab"}`))
	for _, c := range []struct{ in, want string }{
		{`typing "correct horse battery staple" into #pw: no such element`, `typing <text> into #pw: no such element`},
		{`typing correct horse battery staple: failed`, `typing <text>: failed`},
		// Short values are common words: only where they are quoted.
		{`value "ab" is not an option in the table`, `value <value> is not an option in the table`},
		// A long value quoted in part: nothing of the text is kept.
		{`typed "correct horse batt…" and then the page closed`, `<52 chars of error text, withheld: it repeats part of an argument>`},
		{"navigating to https://example.com/a/b?token=SECRET: net::ERR_ABORTED", "navigating to https://example.com/a/b?…: net::ERR_ABORTED"},
		{"two\nlines\tand   spaces", "two lines and spaces"},
		// Where an error quotes a page or lists a session's files, the log stops.
		{"javascript threw: Error: balance is 1,234.56", "javascript threw: <26 chars>"},
		{`no option "ab"; options: Mr | Mrs | Dr`, "no option <value>; options: <13 chars>"},
		{`session s-1 has no file "x.pdf"; it holds passport.pdf, taxes.xlsx (file_put adds one)`, `session s-1 has no file "x.pdf"; it holds <44 chars>`},
	} {
		if got := scrub(c.in, hidden); got != c.want {
			t.Errorf("scrub(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	// A URL that was an argument is shown as the call's first line showed
	// it, however the error spells it.
	_, _, hidden = logArgs("browser_navigate", json.RawMessage(`{"session_id":"s-1","url":"example.com/a?token=SECRETSECRET"}`))
	if got, want := scrub("navigating to https://example.com/a?token=SECRETSECRET: timeout", hidden), "navigating to https://example.com/a?…: timeout"; got != want {
		t.Errorf("scrub of an echoed URL\n got %q\nwant %q", got, want)
	}
	if got := scrub(strings.Repeat("x", 1000), nil); len([]rune(got)) != 301 {
		t.Errorf("a long error was not cut to 300 characters: %d", len([]rune(got)))
	}
}

// connectTo returns a client of server over an in-memory transport.
func connectTo(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// Every tool this server has is called with a marked value in each of its
// arguments, and nothing the log is to leave out may come back in it:
// not in the line a call begins with, and not in the error it ends with.
// A tool added later is covered without a word here, and an argument of
// its own is left out of the log until shownArgs lists it.
func TestCallLogLeavesOutWhatWasSaid(t *testing.T) {
	cl, lines := testCallLog()
	mgr := bareManager(t)
	mgr.cfg.DevToolsMCP = "/nonexistent"
	cs := connectTo(t, newMCPServer(&mcpApp{mgr: mgr, calls: cl}, nil))
	ctx := context.Background()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A parked session, so that calls get as far as their arguments.
	bareSession(t, mgr, "s-0badc0de", time.Now())

	const mark = "Zq9"
	var kept, left []string
	for _, tool := range tools.Tools {
		schema, _ := json.Marshal(tool.InputSchema)
		var in struct {
			Properties map[string]struct {
				Type any `json:"type"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(schema, &in); err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		args := map[string]any{}
		for name, p := range in.Properties {
			word := mark + name + "x" + tool.Name
			switch typ := fmt.Sprint(p.Type); {
			case name == "session_id":
				args[name] = "s-0badc0de"
			case name == "url":
				args[name] = "https://example.test/page?query=" + word + "#" + word
				left = append(left, word)
			case name == "arguments":
				args[name] = map[string]any{"value": word, "uid": "1_2", "url": "https://example.test/?q=" + word}
				left = append(left, word)
			case strings.Contains(typ, "string"):
				args[name] = word
				if k := shownArgs[name]; k == argWord || k == argLocator || (name == "name" && strings.HasPrefix(tool.Name, "identity_")) {
					kept = append(kept, word)
				} else {
					left = append(left, word)
				}
			case strings.Contains(typ, "array"):
				args[name] = []any{word + ".pdf"}
				left = append(left, word)
			case strings.Contains(typ, "boolean"):
				args[name] = true
			case strings.Contains(typ, "integer"), strings.Contains(typ, "number"):
				args[name] = 1
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		cs.CallTool(cctx, &mcp.CallToolParams{Name: tool.Name, Arguments: args})
		cancel()
		lines.find(t, "began: "+tool.Name)
		lines.find(t, " ended after ", ": "+tool.Name)
	}
	if len(left) < 20 || len(kept) < 10 {
		t.Fatalf("the tools' schemas gave %d values to leave out and %d to keep; the test is not reading them", len(left), len(kept))
	}
	log := strings.Join(lines.all(), "\n")
	for _, word := range left {
		if strings.Contains(log, word) {
			i := strings.Index(log, word)
			from := strings.LastIndex(log[:i], "\n") + 1
			t.Errorf("the log repeats %s: %s", word, strings.SplitN(log[from:], "\n", 2)[0])
		}
	}
	shown := 0
	for _, word := range kept {
		if strings.Contains(log, word) {
			shown++
		}
	}
	if shown < len(kept)*3/4 {
		t.Errorf("only %d of %d plain arguments are in the log; it says too little to follow a session by", shown, len(kept))
	}
	if t.Failed() || testing.Verbose() {
		t.Logf("the log:\n%s", log)
	}
}

// stubTools is a server with the call log and three tools: one that
// answers, one that fails quoting its argument, and one that waits for the
// test, saying what for.
func stubTools(cl *callLog, release <-chan struct{}) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "0"}, nil)
	server.AddReceivingMiddleware(cl.middleware)
	type in struct {
		SessionID string `json:"session_id,omitempty"`
		Text      string `json:"text,omitempty"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "answer"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ in) (*mcp.CallToolResult, any, error) {
		callSession(ctx, "s-made")
		callWhere(ctx, "t2", "https://example.test/basket?item=41")
		return &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: "twelve chars"}, &mcp.ImageContent{Data: make([]byte, 2600), MIMEType: "image/png"}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "fail"}, func(_ context.Context, _ *mcp.CallToolRequest, in in) (*mcp.CallToolResult, any, error) {
		return nil, nil, fmt.Errorf("no element with text %q at https://example.test/a?k=v", in.Text)
	})
	mcp.AddTool(server, &mcp.Tool{Name: "wait"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ in) (*mcp.CallToolResult, any, error) {
		stage(ctx, "waiting for the test")
		<-release
		return text("done"), nil, nil
	})
	return server
}

func TestCallLogLines(t *testing.T) {
	cl, lines := testCallLog()
	release := make(chan struct{})
	cs := connectTo(t, stubTools(cl, release))
	ctx := context.Background()

	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "answer", Arguments: map[string]any{"text": "hello"}}); err != nil {
		t.Fatal(err)
	}
	if got, want := lines.find(t, "call 1 began"), "call 1 began: answer text=<5 chars>"; got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	got := lines.find(t, "call 1 ended")
	for _, want := range []string{"call 1 ended after ", ": answer session=s-made: ok (12 chars, 3 kB image), t2 at https://example.test/basket?…"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q does not have %q", got, want)
		}
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fail", Arguments: map[string]any{"session_id": "s-1", "text": "Dave Finster"}})
	if err != nil || !res.IsError {
		t.Fatalf("fail: res %+v, err %v", res, err)
	}
	if got, want := lines.find(t, "call 2 began"), "call 2 began: fail session=s-1 text=<12 chars>"; got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	got = lines.find(t, "call 2 ended")
	if want := ": fail session=s-1: failed: no element with text <text> at https://example.test/a?…"; !strings.HasSuffix(got, want) {
		t.Errorf("%q does not end with %q", got, want)
	}

	// A call that goes on is reported again and again, with what it is
	// waiting for, and is in the list of calls in flight.
	done := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "wait", Arguments: map[string]any{"session_id": "s-1"}})
		done <- err
	}()
	lines.find(t, "call 3 began: wait session=s-1")
	time.Sleep(250 * time.Millisecond)
	reports := 0
	for _, line := range lines.all() {
		if strings.HasPrefix(line, "call 3 still running after ") {
			reports++
			if !strings.Contains(line, ": wait session=s-1: waiting for the test (for ") {
				t.Errorf("a report that does not say what the call waits for: %q", line)
			}
		}
	}
	// At 40ms and then every 80ms: three in 250ms, or more on a machine
	// that sleeps longer than it was asked to.
	if reports < 2 || reports > 8 {
		t.Errorf("%d reports of a call running for 250ms, want about 3:\n%s", reports, strings.Join(lines.all(), "\n"))
	}
	flying := cl.inFlight()
	if len(flying) != 1 || !strings.HasPrefix(flying[0], "call 3, ") || !strings.Contains(flying[0], "wait session=s-1: waiting for the test (for ") {
		t.Errorf("calls in flight: %q", flying)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	lines.find(t, "call 3 ended after ", ": wait session=s-1: ok (4 chars)")
	if flying := cl.inFlight(); len(flying) != 0 {
		t.Errorf("calls in flight after the last ended: %q", flying)
	}
	before := len(lines.all())
	time.Sleep(200 * time.Millisecond)
	if after := lines.all(); len(after) != before {
		t.Errorf("a call that ended is still reported: %q", after[before:])
	}
}

// A client that stops waiting cancels nothing here (see rememberRequest),
// so the log has to say that it happened: the call goes on, and what it
// does later was asked for by nobody who is still there.
func TestCallLogSaysWhenTheClientLeaves(t *testing.T) {
	cl, lines := testCallLog()
	cl.first, cl.most = time.Hour, time.Hour
	release := make(chan struct{})
	handler, err := newHTTPHandler(stubTools(cl, release), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":{"session_id":"s-1"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	lines.find(t, "call 1 began: wait session=s-1")
	for _, line := range lines.all() {
		if strings.Contains(line, "abandoned") {
			t.Fatalf("abandoned while its client waits: %q", line)
		}
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-gone
	got := lines.find(t, "call 1 abandoned after ")
	if want := ": wait session=s-1: its client stopped waiting and the call goes on: waiting for the test (for "; !strings.Contains(got, want) {
		t.Errorf("%q does not have %q", got, want)
	}
	if flying := cl.inFlight(); len(flying) != 1 || !strings.Contains(flying[0], "; its client stopped waiting ") {
		t.Errorf("calls in flight: %q", flying)
	}
	close(release)
	got = lines.find(t, "call 1 ended after ")
	if !strings.Contains(got, ": wait session=s-1: ok (4 chars); its client had stopped waiting ") {
		t.Errorf("the end of an abandoned call does not say so: %q", got)
	}

	// One that is answered while its client waits is never called abandoned.
	release2 := make(chan struct{})
	close(release2)
	cl2, lines2 := testCallLog()
	handler, _ = newHTTPHandler(stubTools(cl2, release2), nil, nil)
	srv2 := httptest.NewServer(handler)
	defer srv2.Close()
	req, _ = http.NewRequest("POST", srv2.URL, strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait","arguments":{}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	lines2.find(t, "call 1 ended after ")
	time.Sleep(100 * time.Millisecond)
	for _, line := range lines2.all() {
		if strings.Contains(line, "abandoned") || strings.Contains(line, "stopped waiting") {
			t.Errorf("an answered call was called abandoned: %q", line)
		}
	}
}

// What a call is waiting for is noted where the waiting is done: behind
// the session's lock, and behind chrome-devtools-mcp.
func TestCallLogSaysWhatACallWaitsFor(t *testing.T) {
	cl, _ := testCallLog()
	cl.first, cl.most = time.Hour, time.Hour
	stageOf := func(c *toolCall) string {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.stage
	}
	waitFor := func(c *toolCall, want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); stageOf(c) != want; {
			if time.Now().After(deadline) {
				t.Fatalf("the call's stage is %q, want %q", stageOf(c), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	mgr := bareManager(t)
	s := bareSession(t, mgr, "s-busy", time.Now())
	c := cl.begin("browser_click", json.RawMessage(`{"session_id":"s-busy"}`))
	ctx := context.WithValue(context.Background(), callKey{}, c)
	if got := stageOf(c); got != "running" {
		t.Errorf("a call that has just begun is %q", got)
	}
	s.mu.Lock()
	locked := make(chan struct{})
	go func() {
		s.lock(ctx)
		close(locked)
	}()
	waitFor(c, "waiting for the session, which is busy")
	s.mu.Unlock()
	<-locked
	waitFor(c, "working")
	s.mu.Unlock()
	c.end(text("ok"), nil)

	dc := stubPassthrough(t, time.Minute)
	stubPID(t, dc)
	c = cl.begin("devtools_call", json.RawMessage(`{"session_id":"s-busy","tool":"stall"}`))
	ctx = context.WithValue(context.Background(), callKey{}, c)
	first := make(chan error, 1)
	go func() {
		_, err := dc.call(ctx, "stall", nil, "")
		first <- err
	}()
	waitFor(c, "waiting for chrome-devtools-mcp to answer stall")
	c2 := cl.begin("devtools_call", json.RawMessage(`{"session_id":"s-busy","tool":"pid"}`))
	second := make(chan error, 1)
	go func() {
		_, err := dc.call(context.WithValue(context.Background(), callKey{}, c2), "pid", nil, "")
		second <- err
	}()
	waitFor(c2, "waiting for chrome-devtools-mcp to end an earlier call on the session")
	dc.close()
	<-first
	<-second
}

func TestDump(t *testing.T) {
	cl, _ := testCallLog()
	cl.first, cl.most = time.Hour, time.Hour
	mgr := bareManager(t)
	bareSession(t, mgr, "s-free", time.Now().Add(-90*time.Second))
	busy := bareSession(t, mgr, "s-busy", time.Now())
	busy.mu.Lock()
	defer busy.mu.Unlock()
	app := &mcpApp{mgr: mgr, calls: cl}
	c := cl.begin("browser_wait", json.RawMessage(`{"session_id":"s-busy","text":"never"}`))
	defer c.end(text("ok"), nil)

	var out bytes.Buffer
	writeDump(&out, 3, app.dumpState)
	dump := out.String()
	for _, line := range strings.Split(strings.TrimRight(dump, "\n"), "\n") {
		if !strings.HasPrefix(line, "chromemcp: dump 3: ") {
			t.Fatalf("a line of the dump without its mark: %q", line)
		}
	}
	for _, want := range []string{
		"dump 3: on SIGUSR1 at ",
		"dump 3: calls in flight: 1",
		"old: browser_wait session=s-busy: running (for ",
		"dump 3: sessions: 2",
		"s-busy: parked, busy, headless",
		"s-free: parked, headless, device linux, last used 1m30s ago, 0 watching",
		"dump 3: goroutines:",
		"dump 3: goroutine ",
		"TestDump", // this goroutine's stack
		"dump 3: end\n",
	} {
		if !strings.Contains(dump, want) {
			t.Errorf("the dump does not have %q", want)
		}
	}
	if strings.Contains(dump, "never") {
		t.Error("the dump repeats an argument the log leaves out")
	}
	if t.Failed() {
		t.Logf("the dump:\n%s", dump)
	}

	// The stacks come out even when asking for the state hangs.
	defer func(d time.Duration) { dumpStateWait = d }(dumpStateWait)
	dumpStateWait = 50 * time.Millisecond
	out.Reset()
	stuck := make(chan struct{})
	defer close(stuck)
	writeDump(&out, 4, func(io.Writer) { <-stuck })
	if dump := out.String(); !strings.Contains(dump, "dump 4: no answer in ") || !strings.Contains(dump, "dump 4: goroutine ") {
		t.Errorf("a dump whose state hangs:\n%s", dump)
	}
}

// The same on a real page: what is typed, chosen, thrown, uploaded and
// asked for there stays out of the log, in the lines calls begin with and
// in the errors they end with, and so does what the page itself says.
func TestCallLogOnARealPage(t *testing.T) {
	mgr := testChrome(t)
	cl, lines := testCallLog()
	cl.first, cl.most = time.Hour, time.Hour
	cs := connectTo(t, newMCPServer(&mcpApp{mgr: mgr, calls: cl}, nil))
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<title>Zq9TITLE</title><input id=i><input id=f type=file>
<select id=s><option>Zq9OPTIONA<option>Zq9OPTIONB</select><p>Zq9BODY</p>`))
	}))
	defer page.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return resultText(res)
	}
	started := call("session_start", map[string]any{"device": "linux", "label": "Zq9LABEL",
		"url": page.URL + "/reset/9f8e7d6c5b4a39281706f5e4d3c2b1a0?k=Zq9QUERY#Zq9FRAGMENT"})
	i := strings.Index(started, "s-")
	if i < 0 {
		t.Fatalf("session_start: %s", started)
	}
	sid := started[i : i+10]
	defer mgr.remove(sid)
	quiet := map[string]any{"session_id": sid, "screenshot": false}
	with := func(more map[string]any) map[string]any {
		args := map[string]any{}
		for k, v := range quiet {
			args[k] = v
		}
		for k, v := range more {
			args[k] = v
		}
		return args
	}
	call("browser_type", with(map[string]any{"selector": "#i", "text": "Zq9TYPED"}))
	call("browser_select", with(map[string]any{"selector": "#s", "value": "Zq9NOSUCHOPTION"}))
	call("browser_evaluate", with(map[string]any{"expression": "(() => { throw new Error('Zq9THROWN ' + document.title) })()"}))
	call("browser_click", with(map[string]any{"text": "Zq9NOTTHERE"}))
	call("file_put", map[string]any{"session_id": sid, "name": "Zq9HELD.txt", "text": "Zq9CONTENT"})
	call("browser_upload", with(map[string]any{"selector": "#f", "files": []any{"Zq9MISSING.pdf"}}))
	call("browser_read", with(nil))
	call("browser_navigate", with(map[string]any{"url": page.URL + "/next?token=Zq9TOKEN"}))

	log := strings.Join(lines.all(), "\n")
	if i := strings.Index(log, "Zq9"); i >= 0 {
		from := strings.LastIndex(log[:i], "\n") + 1
		t.Errorf("the log repeats what a page or a caller said: %s", strings.SplitN(log[from:], "\n", 2)[0])
	}
	host := strings.TrimPrefix(page.URL, "http://")
	for _, want := range []string{
		"began: session_start device=linux label=<8 chars> url=http://" + host + "/reset/<id>?…#…",
		": session_start session=" + sid + ": ok (",
		"t1 at http://" + host + "/reset/<id>?…#…",
		"began: browser_type session=" + sid + ` screenshot=false selector="#i" text=<8 chars>`,
		": browser_select session=" + sid + ": failed: no option <value>; options: <",
		": browser_evaluate session=" + sid + ": failed: javascript threw: <",
		": browser_click session=" + sid + ": failed: no visible element with text <text>",
		"began: browser_upload session=" + sid + ` files=1 (*.pdf) screenshot=false selector="#f"`,
		": browser_upload session=" + sid + ": failed: session " + sid + " has no file <files>; it holds <",
		": browser_navigate session=" + sid + ": ok (",
		"t1 at http://" + host + "/next?…",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not have %q", want)
		}
	}
	if t.Failed() || testing.Verbose() {
		t.Logf("the log:\n%s", log)
	}
}
