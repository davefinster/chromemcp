package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The call log says what the server was asked to do, in order: a line when
// a tool call begins, a line when it ends, and lines in between for a call
// that is taking long, with what it is waiting for.
//
//	call 41 began: browser_navigate session=s-d1f08856 url=https://shop.example/cart?…
//	call 41 ended after 2.31s: browser_navigate session=s-d1f08856: ok (1204 chars, 88 kB image), t1 at https://shop.example/cart?…
//	call 42 began: devtools_call session=s-d1f08856 arguments={verbose=true} tool=take_snapshot
//	call 42 still running after 1m0s: devtools_call session=s-d1f08856: waiting for chrome-devtools-mcp to answer take_snapshot (for 1m0s)
//	call 43 abandoned after 4m0s: browser_click session=s-d1f08856: its client stopped waiting and the call goes on: waiting for the session, which is busy (for 4m0s)
//
// The line at the beginning is the one that matters when something hangs: a
// call that never ends writes no other, and nothing outside the server can
// supply it, because the edge in front sees every call as the same POST.
// The call that once stalled a session for a day and a half left nothing
// behind to say which tool it was, or what the session had been doing.
//
// The lines say where a session went and what was done there, never what
// was said: sessions carry their owner's logins, and the log outlives them.
// logArgs and logURL decide what is left out.
type callLog struct {
	logf func(format string, args ...any)

	// A call still running after first says so, and again after twice as
	// long each time, up to every most: a call stuck for a day is then a
	// hundred lines and not thousands, and never more than most out of date.
	first, most time.Duration

	seq   atomic.Uint64
	mu    sync.Mutex
	calls map[uint64]*toolCall // in flight
}

func newCallLog() *callLog {
	return &callLog{logf: logf, first: time.Minute, most: 15 * time.Minute, calls: map[uint64]*toolCall{}}
}

// A toolCall is one tool call in flight.
type toolCall struct {
	log    *callLog
	id     uint64
	tool   string
	hidden []hiddenValue
	began  time.Time

	mu      sync.Mutex
	session string
	stage   string    // what it is doing or waiting for
	since   time.Time // since when
	where   string    // the tab it works on and where that tab is, at its last look
	left    time.Time // when its client stopped waiting; zero while it waits
	ended   bool
	timer   *time.Timer
	wait    time.Duration
}

type callKey struct{}

func callOf(ctx context.Context) *toolCall {
	c, _ := ctx.Value(callKey{}).(*toolCall)
	return c
}

// stage notes what the tool call behind ctx is doing or waiting for from
// now on. The "still running" lines repeat it, with how long it has lasted,
// so a call that is stuck says where. It does nothing for a ctx with no call
// behind it (the reaper's, a test's).
func stage(ctx context.Context, format string, args ...any) {
	if c := callOf(ctx); c != nil {
		c.mu.Lock()
		c.stage, c.since = fmt.Sprintf(format, args...), time.Now()
		c.mu.Unlock()
	}
}

// callSession names the session a call turned out to be about: session_start
// has none to name until it has made one.
func callSession(ctx context.Context, id string) {
	if c := callOf(ctx); c != nil {
		c.mu.Lock()
		c.session = id
		c.mu.Unlock()
	}
}

// callWhere notes the tab a call works on (its alias; "" when it matters
// little) and where that tab is.
func callWhere(ctx context.Context, tab, rawURL string) {
	c := callOf(ctx)
	if c == nil || rawURL == "" {
		return
	}
	where := "at " + logURL(rawURL)
	if tab != "" {
		where = tab + " " + where
	}
	c.mu.Lock()
	c.where = where
	c.mu.Unlock()
}

// httpRequestKey is where rememberRequest keeps an HTTP request's context.
type httpRequestKey struct{}

// rememberRequest makes an HTTP request's own context reachable from the
// tool call it carries. The SDK hands a tool its request's values but not
// its cancellation (stateless Streamable HTTP: a client that goes away
// cancels nothing), so this is the only way the call log can tell that
// nobody is waiting for a call any more.
func rememberRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), httpRequestKey{}, r.Context())))
	})
}

// middleware logs tool calls and nothing else: a client's other requests
// are its housekeeping.
func (cl *callLog) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		params, _ := req.GetParams().(*mcp.CallToolParamsRaw)
		if method != "tools/call" || params == nil {
			return next(ctx, method, req)
		}
		c := cl.begin(params.Name, params.Arguments)
		if rc, ok := ctx.Value(httpRequestKey{}).(context.Context); ok {
			defer context.AfterFunc(rc, c.clientLeft)()
		}
		returned := false
		defer func() {
			if !returned { // a panic, on its way up
				c.end(nil, fmt.Errorf("the handler panicked"))
			}
		}()
		res, err := next(context.WithValue(ctx, callKey{}, c), method, req)
		returned = true
		c.end(res, err)
		return res, err
	}
}

func (cl *callLog) begin(tool string, rawArgs json.RawMessage) *toolCall {
	session, args, hidden := logArgs(tool, rawArgs)
	if !wordRE.MatchString(tool) || strings.Contains(tool, " ") {
		tool = length(tool) // no tool of this server's
	}
	now := time.Now()
	c := &toolCall{log: cl, id: cl.seq.Add(1), tool: tool, hidden: hidden, began: now,
		session: session, stage: "running", since: now, wait: cl.first}
	cl.mu.Lock()
	cl.calls[c.id] = c
	cl.mu.Unlock()
	line := c.tool
	if session != "" {
		line += " session=" + session
	}
	if args != "" {
		line += " " + args
	}
	cl.logf("call %d began: %s", c.id, line)
	c.mu.Lock()
	c.timer = time.AfterFunc(c.wait, c.stillRunning)
	c.mu.Unlock()
	return c
}

// name is the call as its later lines repeat it. c.mu is held.
func (c *toolCall) name() string {
	if c.session != "" {
		return c.tool + " session=" + c.session
	}
	return c.tool
}

// doing is what the call is at, and for how long. c.mu is held.
func (c *toolCall) doing(now time.Time) string {
	s := fmt.Sprintf("%s (for %s)", c.stage, span(now.Sub(c.since)))
	if c.where != "" {
		s += ", " + c.where
	}
	return s
}

func (c *toolCall) stillRunning() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	now := time.Now()
	gone := ""
	if !c.left.IsZero() {
		gone = fmt.Sprintf("; its client stopped waiting %s ago", span(now.Sub(c.left)))
	}
	c.log.logf("call %d still running after %s: %s: %s%s", c.id, span(now.Sub(c.began)), c.name(), c.doing(now), gone)
	c.wait = min(2*c.wait, c.log.most)
	c.timer.Reset(c.wait)
}

// clientLeft runs when the HTTP request that carried the call is over
// before the call is: the client gave up, or its connection dropped.
// Nothing stops the call. It may be waiting for the session behind another
// call, and it will then run whenever that one ends.
func (c *toolCall) clientLeft() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	c.left = time.Now()
	c.log.logf("call %d abandoned after %s: %s: its client stopped waiting and the call goes on: %s",
		c.id, span(c.left.Sub(c.began)), c.name(), c.doing(c.left))
}

func (c *toolCall) end(res mcp.Result, err error) {
	c.log.mu.Lock()
	delete(c.log.calls, c.id)
	c.log.mu.Unlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	if c.timer != nil {
		c.timer.Stop()
	}
	now := time.Now()
	outcome := "ok"
	result, _ := res.(*mcp.CallToolResult)
	switch {
	case err != nil:
		outcome = "failed: " + scrub(err.Error(), c.hidden)
	case result != nil && result.IsError:
		outcome = "failed: " + scrub(resultText(result), c.hidden)
	case result != nil:
		outcome += resultSize(result)
	}
	if c.where != "" {
		outcome += ", " + c.where
	}
	if !c.left.IsZero() {
		outcome += fmt.Sprintf("; its client had stopped waiting %s before", span(now.Sub(c.left)))
	}
	c.log.logf("call %d ended after %s: %s: %s", c.id, span(now.Sub(c.began)), c.name(), outcome)
}

// inFlight is a line for each call in flight, the oldest first.
func (cl *callLog) inFlight() []string {
	cl.mu.Lock()
	calls := make([]*toolCall, 0, len(cl.calls))
	for _, c := range cl.calls {
		calls = append(calls, c)
	}
	cl.mu.Unlock()
	sort.Slice(calls, func(i, j int) bool { return calls[i].id < calls[j].id })
	now := time.Now()
	lines := make([]string, 0, len(calls))
	for _, c := range calls {
		c.mu.Lock()
		line := fmt.Sprintf("call %d, %s old: %s: %s", c.id, span(now.Sub(c.began)), c.name(), c.doing(now))
		if !c.left.IsZero() {
			line += fmt.Sprintf("; its client stopped waiting %s ago", span(now.Sub(c.left)))
		}
		c.mu.Unlock()
		lines = append(lines, line)
	}
	return lines
}

// span is a duration as a log line gives it: to the millisecond under a
// second, to the second over a minute.
func span(d time.Duration) string {
	switch {
	case d < time.Second:
		return d.Round(time.Millisecond).String()
	case d < time.Minute:
		return d.Round(10 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

func resultText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, " ")
}

// resultSize is how much a successful call sent back, and never what.
func resultSize(res *mcp.CallToolResult) string {
	var parts []string
	chars, images, bytes := 0, 0, 0
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			chars += utf8.RuneCountInString(c.Text)
		case *mcp.ImageContent:
			images++
			bytes += len(c.Data)
		}
	}
	if chars > 0 {
		parts = append(parts, fmt.Sprintf("%d chars", chars))
	}
	if images == 1 {
		parts = append(parts, fmt.Sprintf("%d kB image", (bytes+500)/1000))
	} else if images > 1 {
		parts = append(parts, fmt.Sprintf("%d images, %d kB", images, (bytes+500)/1000))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// ---- what the log shows of a call ----

// argKind is how much of an argument the call log shows.
type argKind int

const (
	// How long it is and never what it says. This is what happens to an
	// argument nobody has listed, so a new tool's are kept out of the log
	// until someone decides otherwise. It is what happens to everything
	// that goes into a page (typed text, a chosen option, a script, a
	// file's content) and to every text taken from one (the words a click
	// or a wait looks for).
	argLength argKind = iota
	// As given, when it is short and plain: a name from a fixed vocabulary
	// or one the server made up (a ref, a tab, a device, an identity).
	argWord
	// As given, clipped: a CSS selector, a piece of a URL to wait for.
	argLocator
	argURL   // see logURL
	argKey   // see logKey
	argFiles // file names: how many, and their extensions
	// The arguments of a chrome-devtools-mcp tool, each by the same rules.
	argNested
)

// shownArgs is every argument of this server's tools that the log shows
// something of besides its length. Numbers and flags are always shown.
var shownArgs = map[string]argKind{
	"tab": argWord, "ref": argWord, "mode": argWord, "identity": argWord, "device": argWord,
	"timezone": argWord, "locale": argWord, "exit": argWord, "viewport": argWord, "action": argWord,
	"direction": argWord, "button": argWord, "modifiers": argWord, "levels": argWord,
	"format": argWord, "tool": argWord,
	"selector": argLocator, "url_contains": argLocator,
	"url": argURL, "key": argKey, "files": argFiles, "arguments": argNested,
}

// shownPassthroughArgs is the same for chrome-devtools-mcp's tools, whose
// arguments arrive inside devtools_call's.
var shownPassthroughArgs = map[string]argKind{
	"uid": argWord, "from_uid": argWord, "to_uid": argWord, "type": argWord, "format": argWord,
	"mode": argWord, "device": argWord, "action": argWord, "dialogAction": argWord,
	"handleBeforeUnload": argWord, "colorScheme": argWord, "networkConditions": argWord,
	"insightName": argWord,
	"url":         argURL, "key": argKey, "submitKey": argKey,
}

// A hiddenValue is an argument's value that the log does not show, with
// what stands in for it. An error's text is logged, and errors quote their
// arguments back.
type hiddenValue struct {
	value, shown string
	url          bool // shown is logURL's form of it, which begins as it does
}

var wordRE = regexp.MustCompile(`^[A-Za-z0-9 _.,:/+-]{1,48}$`)

// logArgs is a tool call's arguments as the log shows them, the session
// they name, and the values that were left out.
func logArgs(tool string, raw json.RawMessage) (session, shown string, hidden []hiddenValue) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", "", nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var args map[string]any
	if err := dec.Decode(&args); err != nil {
		return "", fmt.Sprintf("arguments=<%d bytes, not an object>", len(raw)), nil
	}
	if id, ok := args["session_id"].(string); ok {
		delete(args, "session_id")
		if session = id; !wordRE.MatchString(id) || strings.ContainsAny(id, " /") {
			session = length(id)
			hidden = append(hidden, hiddenValue{value: id, shown: "<session_id>"})
		}
	}
	if name, ok := args["name"]; ok {
		// A name is an identity's, which the owner chose as a label, or a
		// file's, which may say what the file is.
		delete(args, "name")
		kind := argFiles
		if strings.HasPrefix(tool, "identity_") {
			kind = argWord
		}
		if s := showArg("name", name, kind, &hidden); s != "" {
			shown = "name=" + s
		}
	}
	rest := showArgs(args, shownArgs, &hidden)
	if shown != "" && rest != "" {
		shown += " "
	}
	shown += rest
	// The longest first: one hidden value may be part of another.
	sort.SliceStable(hidden, func(i, j int) bool { return len(hidden[i].value) > len(hidden[j].value) })
	return session, clip(shown, 600), hidden
}

func showArgs(args map[string]any, kinds map[string]argKind, hidden *[]hiddenValue) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		if s := showArg(k, args[k], kinds[k], hidden); s != "" {
			parts = append(parts, clip(printable(k), 40)+"="+s)
		}
	}
	return strings.Join(parts, " ")
}

func showArg(key string, v any, kind argKind, hidden *[]hiddenValue) string {
	stand := "<" + clip(printable(key), 40) + ">"
	switch v := v.(type) {
	case nil:
		return ""
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return clip(v.String(), 24)
	case string:
		switch kind {
		case argWord:
			if wordRE.MatchString(v) {
				if strings.Contains(v, " ") {
					return strconv.Quote(v)
				}
				return v
			}
		case argLocator:
			return strconv.Quote(clip(v, 80))
		case argURL:
			shown := logURL(v)
			*hidden = append(*hidden, hiddenValue{value: v, shown: shown, url: true})
			return shown
		case argKey:
			shown := logKey(v)
			if shown != v {
				*hidden = append(*hidden, hiddenValue{value: v, shown: stand})
			}
			return shown
		case argFiles:
			*hidden = append(*hidden, hiddenValue{value: v, shown: stand})
			return fileKind(v)
		}
		*hidden = append(*hidden, hiddenValue{value: v, shown: stand})
		return length(v)
	case []any:
		hideStrings(v, stand, hidden)
		if kind != argFiles {
			return fmt.Sprintf("<list of %d>", len(v))
		}
		var exts []string
		for i, f := range v {
			if i == 8 {
				exts = append(exts, "…")
				break
			}
			name, _ := f.(string)
			exts = append(exts, fileKind(name))
		}
		return fmt.Sprintf("%d (%s)", len(v), strings.Join(exts, ", "))
	case map[string]any:
		if kind != argNested {
			hideStrings(v, stand, hidden)
			return "<object>"
		}
		return "{" + showArgs(v, shownPassthroughArgs, hidden) + "}"
	}
	return "<?>"
}

// hideStrings adds every string inside v to the hidden values.
func hideStrings(v any, stand string, hidden *[]hiddenValue) {
	switch v := v.(type) {
	case string:
		*hidden = append(*hidden, hiddenValue{value: v, shown: stand})
	case []any:
		for _, e := range v {
			hideStrings(e, stand, hidden)
		}
	case map[string]any:
		for _, e := range v {
			hideStrings(e, stand, hidden)
		}
	}
}

func length(s string) string {
	return fmt.Sprintf("<%d chars>", utf8.RuneCountInString(s))
}

// fileKind is what the log shows of a file's name: its extension.
func fileKind(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if len(ext) < 2 || len(ext) > 9 || !wordRE.MatchString(ext) || strings.ContainsAny(ext, " /") {
		return "*"
	}
	return "*" + ext
}

// logKey is a pressed key as the log shows it: its name (Enter, ArrowDown,
// Control+a), unless pressing it types a character, because keys pressed
// one at a time spell what browser_type would have typed. What is no key's
// name is not shown either: it is something else, sent as a key by mistake.
func logKey(key string) string {
	parts := strings.Split(key, "+")
	last := strings.TrimSpace(parts[len(parts)-1])
	types := utf8.RuneCountInString(last) <= 1
	for _, mod := range parts[:len(parts)-1] {
		if mod = strings.TrimSpace(mod); mod != "" && !strings.EqualFold(mod, "shift") {
			types = false // a shortcut
		}
	}
	if types {
		return "<a character>"
	}
	if _, _, err := parseKey(key); err != nil || !wordRE.MatchString(key) {
		return length(key)
	}
	return key
}

// logURL is a URL as the log shows it: the site and the page, and not what
// was asked of it. That is the scheme, the host and the path. The query and
// the fragment are left out, with a mark where one was, since that is
// where search terms, tokens and sign-in codes travel. Any credentials are
// dropped. A part of the path that looks generated and not written (a
// document's id, a reset link's token, an address) becomes <id>: some of
// those open the page to anyone who holds them.
func logURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Sprintf("<%d chars, not a URL>", utf8.RuneCountInString(raw))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "" && !wordRE.MatchString(scheme) {
		return fmt.Sprintf("<%d chars, not a URL>", utf8.RuneCountInString(raw))
	}
	switch {
	case scheme == "about":
		return "about:" + clip(printable(u.Opaque), 40)
	case scheme == "data":
		media, _, _ := strings.Cut(u.Opaque, ",")
		media, _, _ = strings.Cut(media, ";")
		if !wordRE.MatchString(media) || strings.Contains(media, " ") {
			media = ""
		}
		return "data:" + media + ",…"
	case scheme == "blob":
		return "blob:" + logURL(u.Opaque)
	case u.Opaque != "", scheme != "" && u.Host == "":
		// javascript:, mailto:, file: and the like: all of it is content.
		return scheme + ":…"
	}
	var b strings.Builder
	if scheme != "" {
		b.WriteString(scheme)
		b.WriteString("://")
	}
	b.WriteString(printable(strings.ToLower(u.Host)))
	b.WriteString(logPath(u.EscapedPath()))
	if u.RawQuery != "" || u.ForceQuery {
		b.WriteString("?…")
	}
	if u.Fragment != "" {
		b.WriteString("#…")
	}
	return clip(b.String(), 200)
}

func logPath(escaped string) string {
	segs := strings.Split(escaped, "/")
	if len(segs) > 12 {
		segs = append(segs[:12], "…")
	}
	for i, seg := range segs {
		if generated(seg) {
			segs[i] = "<id>"
		} else {
			segs[i] = printable(seg)
		}
	}
	return strings.Join(segs, "/")
}

// generated says whether a part of a path looks made by a machine: long
// runs with no word boundary, letters and digits mixed together, or more
// digits than an order number has. Words do none of that, so
// /dp/B0CHX1W1XY and /how-to-descale-a-kettle-in-2026 stay as they are and
// /d/1BxiMVs0XRA5nFMdKvBdBZjgmUUqptlbs74OgvE2upms does not. It errs
// towards hiding: a product page named like a part number is hidden too.
func generated(seg string) bool {
	plain, err := url.PathUnescape(seg)
	if err != nil || strings.ContainsRune(plain, '@') {
		return true
	}
	mixed := 0
	for _, piece := range strings.FieldsFunc(plain, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		n := utf8.RuneCountInString(piece)
		letters := strings.IndexFunc(piece, unicode.IsLetter) >= 0
		digits := strings.IndexFunc(piece, unicode.IsDigit) >= 0
		switch {
		case n >= 24, n >= 13 && !letters:
			return true
		case letters && digits:
			mixed += n
		}
	}
	return mixed >= 12
}

// quotingErrors are the words after which an error of this server's goes on
// to quote a page (what a script threw, a select's options) or to list the
// files a session holds. The log stops there: none of that was the
// caller's to begin with, and the caller has it in the answer.
var quotingErrors = []string{"javascript threw:", "; options:", "; it holds"}

var urlInText = regexp.MustCompile(`(?i)\b(?:https?|wss?|ftp|file)://[^\s"'<>\\]+|\b(?:data|blob|javascript):[^\s"'<>\\]+`)

// scrub is an error's text as the log shows it: on one line, clipped, its
// URLs as logURL gives them, and with nothing in it of an argument the
// log left out. Errors quote arguments back ("no file \"…\""), so each
// hidden value is replaced wherever it stands. A long one may be quoted
// only in part, and then the text is withheld whole.
func scrub(msg string, hidden []hiddenValue) string {
	for _, q := range quotingErrors {
		if i := strings.Index(msg, q); i >= 0 {
			rest := msg[i+len(q):]
			msg = fmt.Sprintf("%s <%d chars>", msg[:i+len(q)], utf8.RuneCountInString(strings.TrimSpace(rest)))
		}
	}
	for _, h := range hidden {
		if h.value == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, strconv.Quote(h.value), h.shown)
		if len(h.value) >= 4 {
			msg = strings.ReplaceAll(msg, h.value, h.shown)
		}
	}
	for _, h := range hidden {
		const start = 12
		if r := []rune(h.value); !h.url && len(r) > start && strings.Contains(msg, string(r[:start])) {
			return fmt.Sprintf("<%d chars of error text, withheld: it repeats part of an argument>", utf8.RuneCountInString(msg))
		}
	}
	msg = urlInText.ReplaceAllStringFunc(msg, func(m string) string {
		tail := ""
		for len(m) > 0 && strings.ContainsRune(".,;:)]", rune(m[len(m)-1])) {
			m, tail = m[:len(m)-1], m[len(m)-1:]+tail
		}
		return logURL(m) + tail
	})
	return clip(printable(strings.Join(strings.Fields(msg), " ")), 300)
}

// clip cuts s to at most max characters.
func clip(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

// printable keeps a value from starting a log line of its own or from
// dressing one up: control characters become spaces.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
