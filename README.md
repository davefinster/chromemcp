# chromemcp

A [Model Context Protocol](https://modelcontextprotocol.io) server that gives
an agent Chrome browsers of its own: it launches Chrome instances — headless,
or headful on a private VNC display — drives them, and hands back what the
page looks like after every action. It sits behind an OAuth authorization
server of your choosing (built for WorkOS AuthKit, but any RFC 8414 issuer
works), and can pass each session through to Google's
[chrome-devtools-mcp](https://github.com/ChromeDevTools/chrome-devtools-mcp)
for the low-level work it does not reimplement.

One Go binary, five parts:

| part | what |
|---|---|
| MCP server | Streamable HTTP (or stdio), OAuth-protected: AuthKit issuer, resource identifier, single-account email pin. 36 tools, and one more for the view in the conversation. |
| sessions | One Chrome per session on its own profile directory, like the first launch on a clean workstation, with whatever files the agent has put on it for a page's file picker. Ephemeral: parked when idle (Chrome closed, profile kept, resumable), deleted when old. |
| identities | Named snapshots of a profile the owner has logged into — the persistent part. A session started *as* an identity begins already signed in. |
| live view | Headful sessions render on an Xvnc display; a token link serves noVNC over the server's own websocket bridge, so a person can watch, take over, and sign in where no agent can (passkeys, 2FA). A security-key or passkey request made in the session is passed to the browser the person is watching from, where the key is ([security keys](#security-keys-at-the-live-view)). A session with no display — a node's, or a headless one — gets a screencast view instead: frames from DevTools, mouse and keys sent back. In either, the paste shortcut types the person's own clipboard (a password from their password manager) into the field that has focus in the session. A client that renders MCP Apps (claude.ai) draws the same view inside the conversation, beside the call that opened it ([the live view in the conversation](#the-live-view-in-the-conversation)). |
| nodes | `chromemcp node` on another machine — a Mac — runs sessions' Chrome for the server over mutual TLS, so `device=mac` is a real Mac's Chrome with its own GPU and fonts ([Nodes](#nodes)). |
| exits | `session_start exit=au` sends a session's traffic out through a small machine elsewhere, `chromemcp node -exit`, so sites see that machine's address and country, with nothing going around it ([Exits](#exits)). |

## Tools

**Sessions**

| tool | purpose |
|---|---|
| `session_start` | a new Chrome on a fresh profile, or on a copy of an identity's; `mode` headless (default) or headful; `device` profile (`windows`, the default, or `linux`), `timezone`, `locale`; `viewport`, `label`, `url`; `extensions` to put in the profile (`1password`) |
| `session_list` | running and parked sessions (what can be resumed), plus the saved identities |
| `session_resume` / `session_stop` | relaunch a parked session with its cookies, storage and tabs; park a running one |
| `session_delete` | close and erase a session |
| `session_view` | a live-view link for a person to open: noVNC for a headful session here, a screencast for any other; in a client that renders MCP Apps, the view itself as well, in the conversation |
| `view_ticket` | not for agents, and hidden from them (`_meta.ui.visibility: ["app"]`): what the view in the conversation connects with, asked for by the view itself |

**Identities**

| tool | purpose |
|---|---|
| `identity_list` | the saved identities |
| `identity_save` | snapshot a session's profile and cookie jar under a name (Chrome is closed cleanly around the copy and started again) |
| `identity_delete` | remove one |
| `identity_share` | make identities share one living sign-in for a site (Google by default), so that signing in once serves every session of all of them ([one sign-in for several identities](#one-sign-in-for-several-identities)) |

**Session files** — bytes a page can be given through its file picker,
deleted with the session

| tool | purpose |
|---|---|
| `file_put` | write a file onto a session: `content` (base64, or a `data:` URL) or `text`, under the `name` the site should see; `overwrite` replaces one, `append` adds to the end of one |
| `file_upload_url` | a short-lived link that takes files over plain HTTP — a page to drop them on, or `curl -T`; `name` pins it to one file |
| `file_list` | what a session holds, put or downloaded, with sizes and the type each name implies |
| `file_delete` | remove one — after the upload has gone through: a page given a file holds a reference to it, not a copy |

Up to 20 MB a file and 100 MB (or 50 files) a session. There are three ways
in, and they cost very different amounts:

- **the browser downloads it** — free. Chrome saves what a session downloads
  into the session, where `file_list` shows it and `browser_upload` hands it
  to the next site. Fetching a file from one page and giving it to another
  puts none of it through the agent's context.
- **`file_upload_url`** — free, and the answer when the file is on a
  person's machine: send them the link, they drop the file on the page it
  serves. `curl -T report.pdf <link>report.pdf` does the same from a shell.
- **`file_put`** — base64 inside the tool call, about 1.4 characters of
  context per byte, paid on the way in and again on every turn that
  transcript survives. Right for something small, wrong for a photo.
  `append` sends one in chunks when there is no other road.

**Browser** (every tool takes `session_id`, optionally `tab`; most return a
screenshot, `screenshot=false` turns it off)

| tool | purpose |
|---|---|
| `browser_navigate`, `browser_history` | go to a URL; back / forward / reload |
| `browser_snapshot` | the page's interactive elements with a ref each (`e12`), role, label, value, position; `labels=true` draws them on a screenshot |
| `browser_screenshot` | viewport, full page, or one element; jpeg/png, quality, downscale, ref labels |
| `browser_click`, `browser_hover` | by ref, visible text, CSS selector, or viewport coordinates; the pointer moves there as a hand does and clicks a random point on the element |
| `browser_type`, `browser_press`, `browser_select` | type into a field key by key at a person's pace (optionally clear, submit); press keys with modifiers; choose a `<select>` option |
| `browser_scroll` | scroll the page with trackpad-like wheel swipes, or bring an element into view |
| `browser_upload` | give the page files from the session (`file_list` shows them, put or downloaded) as the file dialog would — the input itself, a hidden one behind its label, or the button whose file chooser is caught |
| `browser_wait` | a delay, or until an element / text appears (or disappears), or the URL changes |
| `browser_read` | the page's rendered text — cheap, no screenshot |
| `browser_evaluate` | JavaScript in the page, result as JSON |
| `browser_fingerprint` | what the page's scripts see of the device — user agent and client hints, platform, languages, time zone, screen, GPU strings, fonts, and the same from a worker — for checking what a device profile presents |
| `browser_console` | console messages and exceptions the tab has logged |
| `browser_tabs`, `browser_tab_new`, `browser_tab_select`, `browser_tab_close` | tabs, aliased `t1`, `t2`, … |

**DevTools passthrough**

| tool | purpose |
|---|---|
| `devtools_tools` | the live tool list and schemas of chrome-devtools-mcp, attached to this session's Chrome |
| `devtools_call` | call one of them; page-scoped tools go to the session's current tab unless a `pageId` is given |

The passthrough is a pair rather than one registered tool per DevTools tool,
so this server's tool list stays stable across chrome-devtools-mcp releases
and an agent reads the schemas when it needs them. Each session gets its own
`chrome-devtools-mcp` process on first use, connected over the session's
DevTools port, and it dies with the session. A call it has not answered
within `-devtools-timeout` (2 minutes) fails, and the process is stopped and
replaced at the next call: it runs its calls one at a time, so one that
stalled would hold up every later one.

## How it works

```
claude.ai ──HTTPS──▶ edge ──▶ chromemcp :8787
                               ├─ /             MCP + OAuth
                               ├─ /view/<tok>/  noVNC + websocket ⇄ Xvnc   (headful sessions)
                               ├─ /app/novnc/   noVNC's modules, for the view in the conversation
                               ├─ /upload/<tok>/ drop page + PUT/POST → sessions/s-…/files/
                               ├─ /healthz
                               └─ sessions/
                                   ├─ s-…/profile/   Chrome --user-data-dir, --headless=new
                                   ├─ s-…/cookies.json
                                   ├─ s-…/files/     what was put there, for a page's file picker
                                   ├─ s-…/downloads/ what Chrome downloaded, offered the same way
                                   └─ s-…/            Xvnc :N ◀── Chrome (headful) ◀── chrome-devtools-mcp
                                  identities/<name>/{profile/, cookies.json, identity.json}
```

- **Chrome is this server's child**, not chromedp's: the server owns the
  profile directory, the display, and the DevTools port (read from Chrome's
  `DevToolsActivePort` file) that the passthrough attaches to. It connects
  over CDP with [chromedp](https://github.com/chromedp/chromedp) and drives
  one tab context per page target.
- **What waits on something else has a limit of its own.** Over stateless
  HTTP the server is not told that a client gave up on a call, so the call
  does not end with it. A wait is therefore bounded where it is made: a
  passthrough call by `-devtools-timeout`, and a session that must be parked
  to make room, when it is in the middle of an action, for a minute, after
  which the new session fails with that session's name. Parking a session
  kills its `chrome-devtools-mcp` without waiting for it, and the reaper
  waits for no session: a busy one is left for its next pass.
- **The snapshot is a script** evaluated in the page (shadow roots and
  same-origin frames included) that lists visible interactive and structural
  elements and keeps the element references on `window`, never in the DOM.
  Refs are renumbered by every snapshot and cleared by navigation; clicking
  by text finds the innermost visible match and promotes it to its link or
  button. Visually hidden native controls fronted by a styled label (the
  usual custom checkbox) are reported and clicked through the label.
- **Input comes from a hand** (`human.go`). A session has one mouse pointer
  for all its tabs, and the live view moves it too. Every click, hover and
  focus-to-type moves the pointer to the target along a curved path, with a
  Fitts's-law duration, a minimum-jerk speed profile and a hand's tremor.
  Long moves sometimes land short or long and correct. The click lands on a
  random point of the element, biased to its middle and hit-tested so the
  element is what is clicked. The press waits a moment and holds the button
  as a finger does, with `buttons` set. A target off screen, in the page or
  in a scrolling box or frame, is brought into view with trackpad swipes: a
  burst of wheel events that ramps up and decays like momentum, made over
  the scroller that holds it, where the pointer is if a wheel there reaches
  it. A page that takes the wheel for itself gets the old jump after two
  swipes that move nothing. The hand reports at its own pace, about 60 a
  second. It sends on the session's own DevTools connection without waiting
  for each reply, so a node's link, with its ~100 ms round trip, gets the
  same rate as a local Chrome. Coordinates
  given to `browser_click` are clicked exactly.
- **Typing is a typist's** (`typing.go`). Each session gets one typist, about
  65–110 words a minute. Every key goes down and comes up, with a DOM
  keyCode and code and a held duration. Gaps vary: quicker across hands,
  slower on the same finger, longer after punctuation, with the odd pause.
  A fast typist rolls over keys. Shift is a key of its own around capitals
  and symbols. A clear is select-all and Backspace (⌘A with its editing
  command on a Mac). `browser_press` presses a chord's modifiers as keys.
  Characters with no US key (é, emoji) are inserted whole, as an IME
  would. A newline is Enter in a textarea or editor and is dropped in a
  one-line field. Text over 160 characters is pasted in one go, so a call
  does not type for minutes.
- **Headless tabs that are not in front are hidden** to Chrome and stop
  rendering — a screenshot of one waits for a frame that never comes. Every
  operation brings its tab to the front first.
- **Cookies are carried by the server as well as by Chrome.** Chrome
  commits cookies to SQLite on a 30-second timer and flushes them on a
  graceful `Browser.close` (sent over a websocket of the server's own, since
  chromedp refuses to send it to a browser it did not launch), but not when
  it has to be signalled instead, and then a login made in the last half
  minute before a park would be lost. So every park also exports the jar
  over CDP to `cookies.json`, and every launch imports it back before the
  first page loads, replacing the on-disk store's contents. The remembered
  tabs are reopened after that. Local storage and IndexedDB are written
  promptly by Chrome and travel with the profile copy.
- **Identities are profile copies** minus caches (`copyProfile` skips the
  cache directories, lock files and the port file) plus the cookie jar.
  Chrome runs with `--password-store=basic` so a profile's encrypted data
  decrypts wherever it is restored. Saving an identity parks the session,
  copies, and relaunches it; the copy is built beside the old identity and
  swapped in, so a failed save never leaves a half identity.
- **The live view's token is its whole authentication**: a browser opening a
  link cannot carry the bearer token the MCP endpoint requires. Tokens are
  48 hex characters, bound to one session, expire (`-view-ttl`, 30 minutes),
  and are revoked when the session is stopped or deleted. Xvnc listens on a
  unix socket only (a loopback port when the path would be too long for a
  socket), and the bridge dials it per websocket. A connected viewer keeps
  the session from being parked.
- **Pasting from the viewer's machine** (`paste.go`) is how a person gets a
  password from their own password manager into a session. Over either view,
  Cmd+V (Ctrl+V off a Mac) moves the focus for that one keystroke to a hidden
  text field, so the browser's own paste lands there with no clipboard
  permission to ask for, and the text goes to the server instead of to the
  remote screen as keys. noVNC's `vnc.html` is served with that hook added;
  it `POST`s to `/view/<tok>/paste`, and the screencast view sends it on its
  websocket. The server types it with `Input.insertText`, which Chrome hands
  to the focused widget, a field in a cross-origin frame included. It never
  passes through a clipboard in the session (not Xvnc's, not Chrome's), so
  nothing is left for a later paste or a middle click, and it is not logged.
  It goes only where the person put the focus. On noVNC, which shows the
  whole display, that is the page whose `document.hasFocus()` is true (read
  in an isolated world, so a page cannot fake it). When none is, the address
  bar or a dialog of Chrome's own has the focus, and the paste is refused
  rather than guessed. Either view also refuses when nothing that takes text
  has the focus, and tells the person which page it pasted into. While a
  paste is on its way the screen's keys wait, so an Enter pressed straight
  after a password cannot arrive before it. Other keys, Ctrl+V on a Mac
  among them, go to the remote as before, and noVNC's own clipboard panel
  is untouched.
- **The view in the conversation is the same view, not another one**
  ([below](#the-live-view-in-the-conversation)): the page a host frames
  connects to the websockets the link's pages use, with a token of the same
  kind, so everything above holds for it too.
- **The upload link is the same idea for bytes.** `file_upload_url` mints a
  token of its own — separate from the view tokens, so a link that lets
  someone watch a browser is not a link that lets them put files in it —
  and `/upload/<tok>/` serves a self-contained drop page (inline style and
  script under a nonce, `default-src 'none'`) that `PUT`s each file with an
  `XMLHttpRequest`. `curl -T file <link>name` and `curl -F` reach the same
  handler, which streams straight to disk and enforces the size limits
  against the stream rather than after buffering it. A file replaces one of
  that name, because a transfer that has to be repeated should not have to
  be renamed. Links last `-upload-ttl` (an hour), survive parking — a
  parked session takes files perfectly well — and die with the session.
- **Uploads go through the file dialog, not around it.** The bytes land in
  `sessions/s-…/files/` — inside the session directory, so they are kept
  while it is parked and deleted with it, and `identity_save`, which copies
  only the profile and the cookie jar, never carries one into another
  session. `sessions/s-…/downloads/` is where Chrome has always put what a
  session downloads, and a listing merges the two: to the page being handed
  a file there is no difference, so a download is uploadable without
  anything having to read it. A name held on both sides resolves to the put
  file, and the listing says the download is there rather than letting it
  disappear. A download still arriving (Chrome's `.crdownload`) is listed
  under the name it will have and refused until it is finished. `browser_upload` then hands them over with
  `DOM.setFileInputFiles`, which fills the input exactly as a person
  choosing the file does, `input` and `change` firing over a real `FileList`
  — nothing a script in the page can construct. It finds the input behind
  the widget (the element itself, a `<label>`'s control, an input nested in
  a drop zone), and a hidden one is fine because no click is needed; where
  the page has no input until its button is clicked, the chooser is
  intercepted (`Page.setInterceptFileChooserDialog`, always turned off
  again so a person at the live view still gets their own dialog) and the
  input Chrome names in the event is filled instead. The answer reads back
  what the input ended up holding, and says so when the file falls outside
  the input's `accept` — which a site silently ignores, looking exactly
  like nothing having happened.
- **Dialogs are accepted** (alert/confirm/prompt/beforeunload) so a page never
  blocks on one nobody can see; the message is reported with the next result.

## Device profiles

A session's Chrome is this server's Chrome: Linux, a container's screen, a
software GPU, and in headless mode a user agent that says `HeadlessChrome`.
A `device` profile on `session_start` changes what the browser says about
the machine it runs on — never the browser itself, since a site can compare
the two and Chrome's version, features and TLS fingerprint stay its own.
The default is `windows`: what most of the web expects of an ordinary
visitor, and what its bot heuristics score as one; `linux` is this Chrome
as it is, for comparing how a site treats the two. A session records the
profile it was started with, so a parked one resumes as what it was (one
from before profiles were recorded is `linux`, which is what it was).

| profile | what sites see |
|---|---|
| `linux` | this Chrome as it is |
| `windows` (default) | a Windows 11 PC running the same Chrome version: `Mozilla/5.0 (Windows NT 10.0; Win64; x64) … Chrome/N.0.0.0 …`; `Sec-CH-UA-Platform: "Windows"` with the high-entropy hints of a 64-bit x86 desktop on 24H2 (`platformVersion` 19.0.0); `navigator.platform` `Win32`; `navigator.userAgentData` to match; a 1920×1080 display at 100 % scale; an NVIDIA GeForce RTX 3060 under ANGLE/D3D11 in `WEBGL_debug_renderer_info`; `navigator.webdriver` false |

Independently of the profile, `timezone` (an IANA zone) and `locale` (a
language tag) set where and in what language the browser runs — `TZ` and
`--accept-lang` plus `LANG`/`LANGUAGE` on the Chrome process, so `Date`,
`Intl`, `Accept-Language` and `navigator.languages` all agree, workers
included. (`Intl`'s default locale is Chrome's UI language for the tag, as
Chrome resolves it: `en-AU` becomes `en-GB`, the way it does on a real
machine.) The defaults are the server's: UTC and `en-US` in the container.

How a profile is applied (`emulate.go`, `device.go`):

- The user agent, `navigator.platform` and the client-hint metadata go on
  **every target** through a second, minimal CDP client on the browser
  websocket that auto-attaches — pages, out-of-process iframes, dedicated,
  shared and service workers — with `waitForDebuggerOnStart`, so Chrome holds
  each new target until the overrides are in place. The client-hint brand
  list (`"Chromium";v="152", "Not?A_Brand";v="24", …`) is generated with
  Chrome's own algorithm for the running version, so it is exactly what this
  Chrome sends unemulated; the integration test checks that against the live
  browser. The same client emulates the viewport in headless mode (it used to
  be done per tab on adoption) and the screen size in both modes.
- The user agent is also on the command line (`--user-agent`), because a
  popup's first navigation and a service worker's script fetch are requested
  by the browser before any DevTools session can reach the new target — the
  `waitForDebuggerOnStart` pause holds the renderer, not the browser-initiated
  document request. The flag fixes the user-agent *string* on those, but not
  the low-entropy client hints, so the same client also turns on **browser-level
  request interception** (`Fetch.enable` on the browser session, which sees
  those first requests) and rewrites `Sec-CH-UA-Platform` — and the brand and
  mobile hints — to the profile's values on any request that still carries
  Chrome's own. It also caps `Sec-CH-Device-Memory` / `Device-Memory` (the
  hint that carries device memory over the wire, which no override touches, so
  the container's host figure — 16 or 32 — leaks into it; a real browser caps
  the hint at 8, making anything larger an impossible value that anti-bots read
  as a VM, and Akamai on mouser.com answers a request bearing it with an HTTP/2
  stream reset the browser shows as `ERR_HTTP2_PROTOCOL_ERROR`). Only hints
  already present are rewritten, never added, so a request sends exactly what
  Chrome chose to, with the machine values corrected; every request is continued
  whatever happens, and Chrome drops the interception by itself if the client
  goes away, so a page never hangs on it.
- A script evaluated in every new document (and in every worker before its
  own script) handles what the protocol cannot, or cannot reliably:
  `navigator.platform` (Blink keeps the protocol's override in per-page
  settings that every attached session — chromedp's included — restores after
  a process swap, the sessions with nothing set included, so it does not
  survive the first navigation; and workers never get it), `navigator.webdriver`
  (true in any Chrome with remote debugging on; the flag that turns it off
  puts an "unsupported command-line flag" bar over headful windows),
  the WebGL vendor and renderer strings, `uaFullVersion` (which Chrome blanks
  when the user agent comes from the command line), `window.outerWidth` /
  `outerHeight` when they read 0 — which a freshly opened tab does for a moment
  and a headless window always does, a "no window" bot signal — reported then
  as the inner size plus a frame, and the machine numbers a container reports
  from its host rather than a consumer PC: `navigator.deviceMemory` (the
  container sees 16 or 32 GB, but a real browser caps this at 8, so anything
  higher is impossible and marks a VM) is pinned to 8 — matching the
  `Sec-CH-Device-Memory` header the request interception caps to the same value
  — `navigator.hardwareConcurrency` (a server's core count) to 8, and
  `screen.availHeight` reserves a 48px taskbar (emulated device metrics
  otherwise leave it equal to the screen height — no desktop chrome), page and
  workers alike. The patched functions report `[native code]` to
  `Function.prototype.toString`.
- Headful sessions run with `--enable-unsafe-swiftshader`, since without a
  GPU headful Chrome otherwise has no WebGL at all (headless falls back to
  SwiftShader by itself), and a browser with no WebGL is nothing like a PC.
- Without an input device Chrome answers `(pointer: none)` and
  `(hover: none)` — headless and on an Xvnc alike — and a site shows its
  touch layout; a profile sets Blink's pointer and hover types on the
  command line (`--blink-settings`) to a mouse's. Its headless window is
  also made a frame's worth bigger than the viewport, so `outerWidth` and
  `outerHeight` exceed the inner ones the way a real window's do.
- **Fonts** are the loudest thing after the user agent: a site lays text
  out in the first family of its stack that exists, and fingerprinting
  scripts measure a list of families to see which do — and, more subtly,
  measure the CSS generic families (`system-ui`, `fantasy`, …) to tell one
  OS and browser from another. The profile gives Chrome a font world of its
  own (`FONTCONFIG_FILE`; `fonts.go`): a directory of links to the image's
  fonts, and a configuration that is the whole of what Chrome can see — the
  system's own is deliberately not included. Each font is renamed, as
  fontconfig scans it, to the families it stands in for and to nothing else:
  Segoe UI is Selawik, Microsoft's own OFL-licensed metric-compatible
  stand-in; Calibri and Cambria are Carlito and Caladea; Arial, Times New
  Roman and Courier New are Liberation; Verdana, Tahoma and the rest of the
  common ones are DejaVu; Impact and the condensed faces are Liberation Sans
  Narrow; the East Asian families are Noto CJK. So the Windows families are
  present because a font really carries those names, and `"DejaVu Sans"` in a
  stylesheet falls through the way it does on Windows because nothing carries
  that name any more. It is generated against what `fc-list` says is
  installed, so a deployment with fewer fonts simply has fewer Windows
  families, and built once per sessions directory (~25ms, `fc-cache` included).

  It was done the other way about until Chrome 154 — the system fonts left in
  place, Windows families aliased onto them, and the image's names hidden by
  rewriting any request that led with one. That rested on Chrome refusing a
  match whose family was not the one asked for; 154 no longer refuses it, and
  every hidden name came back visible while the aliases went on working.
  Renaming the fonts needs no such cooperation.

  One tell survives and cannot be removed here: Skia keeps its own table of
  metric-compatible families and answers a request for either of a pair with
  the other, whatever fontconfig says. A profile that must have Arial
  therefore also answers to Liberation Sans, and likewise Times New
  Roman/Liberation Serif, Courier New/Liberation Mono, Calibri/Carlito and
  Cambria/Caladea. Only the unpaired names — DejaVu, Noto, Selawik, Ubuntu —
  can be made to disappear, and `TestDeviceIntegration` asserts exactly those.
- The **generic font families** — what `system-ui`, `serif`, `fantasy` and
  the rest resolve to — Blink picks from its own preferences, not fontconfig,
  so the profile also seeds the profile's `Default/Preferences` (merged, before
  Chrome opens it) with the family names Chrome ships on Windows: `standard`
  and `serif` Times New Roman, `sansserif` Arial, `fixed` Consolas, `cursive`
  Comic Sans MS, `fantasy` Impact — resolved through the same Windows aliases
  to stand-ins. Without this a script that measures `fantasy` (Impact, narrow
  on Windows) against `system-ui` (Segoe UI) finds them the wrong way round —
  the Linux fallbacks make `fantasy` the wider — and reads the box as Firefox
  on Linux, contradicting the Chrome user agent and scoring the session as
  "tampered". With it the metrics line up as Windows Chrome's do.

What a profile does not change is what a Linux container without a GPU
cannot fake convincingly: the glyph shapes and antialiasing behind the font
names (Selawik is not Segoe UI, and Linux does not render like DirectWrite),
canvas and audio rendering, the media devices and speech voices, and above
all the WebGL *rendering* — the renderer string says GeForce, but the pixels
and the capabilities behind it are SwiftShader's, which a script that hashes a
WebGL draw or reads its limits can still tell apart from real hardware. Nor
does it supply all of a person's behaviour: the pointer, scrolling and typing
are a person's (above), but a fresh profile has no interaction history. Anti-bot services that weigh those — Cloudflare, and the
PerimeterX/HUMAN "press and hold" that Walmart runs — can still challenge a
session the fingerprint alone would pass, especially a "cold" one with no
interaction, and their verdict is probabilistic and reputation-weighted. The
profile makes the machine look like a consumer Windows PC; it does not make an
automated visit look like a person's.

`browser_fingerprint` reports the observable values from inside a session,
and `testdata/fingerprint.js` is the same script: pasted into the DevTools
console of a real Windows Chrome it prints the same object and copies it to
the clipboard, for a side-by-side comparison — the way to check a profile,
or to collect the values for a new one.

## Running

```bash
go build -o chromemcp .

# local: no auth, sessions under $TMPDIR, identities under ~/.local/share/chromemcp
chromemcp serve -http 127.0.0.1:8787

# stdio, for Claude Code / Claude Desktop
chromemcp serve

# the deployment
chromemcp serve -http :8787 \
  -oauth-issuer https://<env>.authkit.app \
  -public-url https://chromemcp.example.com \
  -allowed-email you@example.com \
  -identities-dir /data/identities
```

Every flag has an environment fallback (`chromemcp serve -h`). The ones that
matter:

| flag | env | default |
|---|---|---|
| `-chrome` | `CHROMEMCP_CHROME`, `CHROME_PATH` | first of `google-chrome-stable`, `google-chrome`, `chromium` on PATH |
| `-no-sandbox` | `CHROMEMCP_NO_SANDBOX` | off (on in the container) |
| `-xvnc` | `CHROMEMCP_XVNC` | `Xvnc` on PATH; empty disables headful sessions |
| `-novnc` | `CHROMEMCP_NOVNC` | `/usr/share/novnc` |
| `-devtools-mcp` | `CHROMEMCP_DEVTOOLS_MCP` | `chrome-devtools-mcp` on PATH, else `npx -y chrome-devtools-mcp@1.8.0`; empty disables the passthrough |
| `-devtools-timeout` | `CHROMEMCP_DEVTOOLS_TIMEOUT` | 2m: how long a `devtools_call` may wait for its turn, and then how long it may take before the passthrough's process is stopped |
| `-sessions-dir` | `CHROMEMCP_SESSIONS_DIR` | `$TMPDIR/chromemcp-sessions` |
| `-identities-dir` | `CHROMEMCP_IDENTITIES_DIR` | `~/.local/share/chromemcp/identities` |
| `-viewport` | `CHROMEMCP_VIEWPORT` | `1280x800` |
| `-idle-park`, `-max-age`, `-max-running` | `CHROMEMCP_IDLE_PARK`, … | 30m, 24h, 6 |
| `-view-ttl`, `-view-url` | `CHROMEMCP_VIEW_TTL`, `CHROMEMCP_VIEW_URL` | 30m; `-public-url` |
| `-upload-ttl` | `CHROMEMCP_UPLOAD_TTL` | 1h (upload links; they share `-view-url`) |
| `-app-tools` | `CHROMEMCP_APP_TOOLS` | `session_view`: the tools whose calls open the live view in the conversation, any of `session_view`, `session_start`, `session_resume`; empty turns it off ([the live view in the conversation](#the-live-view-in-the-conversation)) |
| `-guidance`, `-guidance-file` | `CHROMEMCP_GUIDANCE`, `CHROMEMCP_GUIDANCE_FILE` | none ([Deployment guidance](#deployment-guidance)) |
| `-node NAME=URL` | `CHROMEMCP_NODES` (space-separated) | none; repeatable ([Nodes](#nodes)) |
| `-exit NAME=URL` | `CHROMEMCP_EXITS` (space-separated) | none; repeatable ([Exits](#exits)) |
| `-node-cert`, `-node-key`, `-node-ca` | `CHROMEMCP_NODE_CERT`, `…_KEY`, `…_CA` | the client certificate presented to nodes and exits, and the CA theirs chain to |

`GET /healthz` is unauthenticated and reports the version, the session
counts, and whether headful sessions and the passthrough are available.

Built against WorkOS AuthKit, which needs three things set up on its side,
per server: Dynamic Client Registration enabled (claude.ai registers itself),
`-public-url` registered as a **Resource Indicator** (the `resource` claude.ai
sends at authorize time, and the `aud` the tokens must carry — an
unregistered one is refused at the authorization endpoint, which claude.ai
reports as `state: Field required` from its callback), and a JWT template of
`{"email": "{{user.email}}"}` so the `-allowed-email` pin has a claim to
match. Any RFC 8414 issuer that puts those claims in an RS256 access token
works just as well.

### Deployment guidance

What a deployment prefers — which device for what, which identity for which
accounts, headful or not — is the operator's to say, not this repository's.
`-guidance` (or `-guidance-file`) is that text. It goes **first** in the
server's instructions, ahead of the generic text, because a client may cut
instructions short (claude.ai does, at a couple of thousand characters), and
again at the end of `session_start`'s description, which is in front of an
agent when it picks a setup. Keep it short and concrete, for example:

```bash
chromemcp serve ... -guidance 'For anonymous browsing, session_start device="mac" (headless).
For tasks that need my own accounts, device="windows", identity="me", mode="headful".'
```

Without it the server says nothing of the kind, and agents take the
defaults.

### Logging in as yourself

An agent must never be handed a password, and Google's sign-in (passkeys,
2FA, device prompts) could not be scripted anyway. The flow is:

1. The agent starts a headful session and asks for `session_view`.
2. You open the link, sign in to Google (or whatever) in that Chrome, and
   close the tab. The link is good for 30 minutes; the session keeps whatever
   you logged into.
3. The agent (or you, through it) calls `identity_save` with a name, say
   `google-me`.
4. From then on `session_start identity=google-me` begins signed in. Refresh
   the identity the same way when the login expires (`overwrite=true`).

Sessions started from an identity work on a *copy*: nothing they do changes
the identity unless it is saved again.

In claude.ai, step 2 needs no other tab: `session_view` puts the browser in
the conversation, and "Take control" there is the same as opening the link.

### Security keys at the live view

A site that asks for a security key or a passkey gets Chrome's own dialog,
on the machine Chrome runs on, where nobody is. The person is at a live view
somewhere else with the key in their hand. So the request is carried to them
(`keys.go`):

1. The page calls `navigator.credentials.get` or `create`. The session
   catches it and sends it to the live view that is open.
2. The view shows "Use a security key or passkey", with the site that is
   asking. "Use this computer" makes the request in the viewer's own browser,
   against whatever that browser has: a USB key, Touch ID, a phone, a
   password manager.
3. The answer goes back to the page, which carries on as if the key had been
   plugged into the remote machine.

"Leave it to the remote browser" hands the request to the session's Chrome,
as before. So does a view whose browser is not set up (it says so), and so
does a request that arrives while no view is open.

- **Which sessions.** Headful ones, and any started from an identity: the
  ones a person signs in through. Not with `disable_passkeys`. An anonymous
  headless session's pages are left exactly as Chrome made them.
- **The key answers for the real site only.** The origin sent with a request
  is the session page's own, read in a script world the page cannot reach,
  and the viewer's Chrome checks the site's relying-party name against it as
  it would for a page of its own. A look-alike gets a request in the
  look-alike's name, which no credential matches.
- **What is not passed:** the passkey autofill (conditional mediation, which
  is not a prompt), and a request from a frame inside another site's page.
  Those stay with the session's Chrome.
- **Not in the conversation's view.** The view an MCP App draws runs in the
  client's frame, which is not this server's origin. Open the link.

**The one-time setup is on the browser you watch from.** Chrome lets one
origin make a WebAuthn request for another only where a policy names that
origin as a remote desktop client. The origin is the live view's: the scheme
and host of `-view-url` (or `-public-url`).

| Chrome | what it needs |
|---|---|
| 161 and later | the policy `WebAuthenticationRemoteDesktopAllowedOrigins`, listing the view's origin |
| before 161 | the policy `WebAuthenticationRemoteProxiedRequestsAllowed` set to true, and Chrome started with `--webauthn-remote-proxied-requests-allowed-additional-origin=https://chromemcp.example.com` |

Before 161 the list counts only in a profile that an organization manages
from the cloud, which is why the older policy and the switch stand in for
it. Chrome shows its "unsupported command-line flag" bar at each start for
as long as the switch is there. Setting both policies covers both cases.
`chrome://policy` shows what Chrome took.

On Linux the policies are a file, `/etc/opt/chrome/policies/managed/chromemcp.json`:

```json
{
  "WebAuthenticationRemoteProxiedRequestsAllowed": true,
  "WebAuthenticationRemoteDesktopAllowedOrigins": ["https://chromemcp.example.com"]
}
```

On a Mac they are a configuration profile. Save this as
`chromemcp-keys.mobileconfig`, with your own origin in it, open it, and
approve it in System Settings under Device Management:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>PayloadType</key><string>Configuration</string>
  <key>PayloadVersion</key><integer>1</integer>
  <key>PayloadScope</key><string>System</string>
  <key>PayloadIdentifier</key><string>com.example.chromemcp.keys</string>
  <key>PayloadUUID</key><string>8C1B5C0E-0E4B-4C55-9B7A-3D0B3D0C7A11</string>
  <key>PayloadDisplayName</key><string>Chrome: security keys for the chromemcp live view</string>
  <key>PayloadContent</key>
  <array>
    <dict>
      <key>PayloadType</key><string>com.google.Chrome</string>
      <key>PayloadVersion</key><integer>1</integer>
      <key>PayloadIdentifier</key><string>com.example.chromemcp.keys.chrome</string>
      <key>PayloadUUID</key><string>2F6D7C0A-5B1E-4E0C-8A43-6E9C1D2B4F22</string>
      <key>WebAuthenticationRemoteProxiedRequestsAllowed</key><true/>
      <key>WebAuthenticationRemoteDesktopAllowedOrigins</key>
      <array><string>https://chromemcp.example.com</string></array>
    </dict>
  </array>
</dict>
</plist>
```

Then, until Chrome 161, quit Chrome and start it with the switch:

```sh
open -a "Google Chrome" --args --webauthn-remote-proxied-requests-allowed-additional-origin=https://chromemcp.example.com
```

`open` gives `--args` only to a Chrome it starts. If Chrome is still running
it is brought to the front and the switch is dropped, so quit it first
(Cmd+Q, not the window's close button). `chrome://version` shows the switch
under "Command Line" once it has taken.

**When the setup is half done** (the policy, but no switch, or a list
without this origin) Chrome reads a passed request and refuses it on the
spot: `NotAllowedError: This origin is not permitted to use the
'remoteDesktopClientOverride' extension`. The view asks its browser about
this when it opens, with a request that shows nothing. If it would be
refused, the view says what is missing, with the switch for its own origin
to copy, and offers no "Use this computer": requests go to the remote
browser, as with no setup at all. A refusal that only shows at a real
request ends the same way, and never as the page's failed sign-in. The
server's log says which kind of view connected.

**What the setup grants.** It lets the live view's origin ask your browser
for a signature in any site's name. Your browser still shows its own prompt,
naming the site, and a key still wants its touch, so nothing is signed
without you. But the touch is what stands between this server and a sign-in
as you: give it only for a site you were expecting to sign in to, in a
session you are watching.

### A password manager in the session

An extension is part of a profile, so it is part of an identity
(`extensions.go`). Install it once, sign in to it through the live view,
`identity_save`, and every session started from that identity has it:
filling from the vault, with the manager's own check that the page is the
site the login belongs to, and its passkeys. `session_start
extensions=["1password"]` begins that.

- **Installing, on this server's Chrome.** The session must be headful. It
  opens the extension's Chrome Web Store page; the owner clicks "Add to
  Chrome" in the live view and confirms Chrome's prompt, which the noVNC
  view shows like the rest of the window. Google Chrome on Linux has no way
  to be told, for one profile, to install an extension by itself.
- **Installing, on a Mac node.** The screencast shows pages only, so there
  Chrome installs the extension itself: a file in the profile's `External
  Extensions` directory names the Web Store's update URL, Chrome fetches the
  extension at startup, and the server turns it on from a tab nobody sees.
  It takes under a minute. An identity saved on this server brings its
  extensions along the same way, without being asked: Chrome on a Mac drops
  the ones in a profile that another machine wrote, but not what they had
  stored, so the one it installs again finds its account there, locked. The
  view shows its button greyed until then, and `session_start` holds its
  first page back for up to 20 s: Chrome runs an extension only in pages
  loaded since it came on, so one opened sooner has to be reloaded before a
  password manager can fill it. The node says it can with
  `extensions` among the `features` of `GET /v1/info`; `session_start
  extensions=` on an older node is refused.
- **Opening it, in any view.** Chrome's toolbar is not always in the
  picture, so every view has a button for each extension: in the bar, or on
  the noVNC page at the foot of the left edge. It does what the toolbar's
  button does (DevTools' `Extensions.triggerAction`). The popup that opens is
  for the page in front, so a password manager can fill that page from it,
  and going back to the page closes it. The screencast, which shows pages
  and no toolbar, shows the popup as a tab.
- **Where there is no toolbar,** Chrome refuses that. A site's sign-in popup
  is such a window, and covers a headful session's display. There the
  extension opens by itself, in a tab, or on a display in a small window on
  top whose closing goes back to the sign-in. That will do to unlock it, but
  it cannot see the page, and the view says so; what it draws inside the
  page, like the menu under a login field, works there as anywhere.
- **Its other pages** (a welcome page, an unlock prompt, a window it opens to
  save a passkey) appear among the screencast's tabs.
- **Locking itself.** 1Password by default locks when the computer has been
  idle for some hours. Chrome takes that from the machine's own keyboard and
  mouse, which nobody touches on a Mac node, so there it locks again soon
  after it is unlocked, whatever is done at the view. Auto-lock is a setting
  of 1Password's own, and the owner's to change. On this server it takes
  those hours on a headful session's display, and a headless Chrome on Linux
  reports someone there.
- **Updates.** A session's Chrome is normally started with
  `--disable-background-networking`, which also stops Chrome fetching
  extensions and their updates. A profile that holds an extension is started
  without it (`chrome.go`).
- **With security keys.** The extension wraps the page's WebAuthn calls
  after the server's own shim, so it is asked first, and what it does not
  answer goes on to the live view.
- **Agents are kept off its pages, as a courtesy.** The browser tools do not
  adopt an extension's page as a tab and refuse to navigate to one. That is
  not a wall: an agent still drives the pages the extension fills in, and
  the DevTools passthrough reaches everything in the browser. The limit that
  holds is the account the extension is signed in to. Give it one that sees
  only what an agent may use: a separate account, or a vault shared for the
  purpose.

### One sign-in for several identities

An identity is a snapshot, and a session works on a copy of it. Whatever the
session's Chrome does to its cookies afterwards is lost with the session,
unless the identity is saved again. A site that rotates its sign-in cookies
as they are used (Google does) therefore sees each new session arrive with
older cookies than the last one left with, and sooner or later asks for the
password again. And a sign-in done in one device's identity does nothing for
another's.

`identity_share identities=["me","me-mac"]` makes those identities share one
living sign-in (`shared.go`). It is a jar on the server, in
`<identities-dir>/.shared`, holding the named sites' cookies as last seen in
any session. The sites default to `google.com` and `youtube.com`; `domains`
names others, and `name` keeps several jars apart.

- A session started from a member identity takes the jar's cookies over its
  snapshot's before it loads a page.
- While it runs it trades with the jar every 30 seconds, and once more as
  it is parked: what changed in its Chrome goes to the jar, and what changed
  in the jar comes to its Chrome. A sign-in done in one session reaches the
  others that are running within a minute, on this server or on a node.
- `identity_save` of a member puts its cookies in the jar too.
- Only the named sites' cookies are shared. Other sites, local storage and
  whatever a bot check left for one device stay each session's own.
- A cookie that disappears from one session (a sign-out) is not removed
  from the others.
- `identity_share name=google remove=true` ends it. The identities keep
  their own snapshots.

Whether a site accepts on one device the cookies it issued to another is
the site's decision. One that binds a sign-in to the device it was made on
will ask again on the other, shared jar or not.

### The live view in the conversation

`session_view` is also an [MCP App](https://modelcontextprotocol.io/extensions/apps/overview):
its tool names a `ui://` resource, and a client that renders apps — claude.ai,
Claude Desktop, the mobile apps — loads that resource, one HTML document
(`appview.html`), in a sandboxed frame beside the call and shows the session
there. A client that does not render apps sees the tool as it always was. The
link is still in the result either way, and opens the same view in a tab of
its own.

What the view does:

- **Watch, then take control.** It opens watching: nothing a person does over
  it reaches the browser, and the conversation scrolls under the pointer as
  usual. A click on the screen, or "Take control", gives the browser their
  mouse and keyboard; "Release" takes them back. The model's context is told
  of each (`ui/update-model-context`), with the advice to read the page again
  before acting on what it saw earlier, and "Done" also says so in the
  conversation (`ui/message`), where the host takes messages from a view.
- **Two ways to show a session**, the same two the link has. A headful
  session here is shown as its whole display by noVNC's client — Chrome's own
  window, with its tabs, address bar, menus and dialogs — whose modules the
  page imports from this server (`/app/novnc/`). Any other session is shown
  as the page alone, a screencast, and since there is then no browser window
  around it the view has its own: back, forward, reload, an address bar, tabs
  to pick, open and close. A session that has both can be switched between
  them. In both, the bar has a button for each extension
  ([a password manager](#a-password-manager-in-the-session)), there while
  still watching; pressing it takes control as well.
- **The clipboard, both ways.** Paste is the link's paste (above). Copy
  comes back to the viewer's own clipboard: from a view of the page alone,
  what is selected in it at Ctrl+C (Cmd+C on a Mac), read by the server and
  never a password field's; from a whole display, what the session's Chrome
  put on the display's clipboard at its own shortcut.
- **Touch.** A tap clicks, a drag scrolls, a long press is the right button,
  and a keyboard button brings up the phone's keyboard, whose text is
  inserted as it is committed.
- **Expand.** Where the host offers a full-screen mode the view asks for it
  (`ui/request-display-mode`) and fills what it is given; in the conversation
  it is as tall as the session's screen is at the width there is.
- **One view of a session at a time.** Each call leaves a view in the
  conversation. Only the newest is connected; the others say so and can take
  the session back. A view out of sight for two minutes, or with nothing
  happening for twenty, lets go and says "Paused": a connected view keeps a
  session from being parked, and a conversation left open in a tab would
  otherwise keep it for ever.
- **A parked or deleted session** is shown as that. Looking at an old
  conversation does not start a Chrome, nor park the session in use to make
  room for it; "Start it again" does, when asked.

How it gets there:

- The tool's `_meta.ui.resourceUri` names the resource, whose address carries
  a hash of the page, since hosts cache by it; earlier addresses are still
  served, for conversations that hold them. The resource's `_meta.ui.csp`
  declares this server's origin (`-view-url`) for connections and for
  scripts, and nothing else: the page has no other dependency, and speaks the
  host's protocol (JSON-RPC over `postMessage`) itself.
- What a view connects with is a **ticket**: a view token and what it opens.
  One rides in the `_meta` of the result of each tool named in `-app-tools`
  (`_meta`, not `structuredContent`, which some clients show a model in place
  of the result's text). `view_ticket` issues another whenever a view starts
  again or its token has run out — a conversation reopened next week holds
  last week's result — and resumes a parked session only when told to. A
  host that hands a view nothing but the result's text still works: the link
  is in it.
- The server's side of it is the link's: `/view/<tok>/cast.ws` and
  `/view/<tok>/ws`, which take a websocket from any origin since the token is
  the whole authentication, and `/view/<tok>/paste`, which takes a request
  from another origin only when it carries the view's own header
  (`X-Chromemcp-View`), which a browser lets a page send only after asking
  (a preflight).

`-app-tools` says which tools open it. `session_view` alone is the default:
the agent calls it when a person should look. Adding `session_start` (and
`session_resume`) puts a browser in the conversation at every start, which
suits watching an agent work; it also means a client draws a frame for every
session, wanted or not.

What it cannot do is what a frame in someone else's page cannot. It has no
say over the viewer's browser, so whatever needs that browser's leave for
this server's own origin is done at the link, in a tab of its own. And on a
session with no display, Chrome's own dialogs and menus are not in the
picture, as with the screencast link.

### What it logs

The server writes to stderr: what happens to sessions (started, parked,
resumed, deleted), and every tool call, as it begins and as it ends.

```
chromemcp: call 41 began: browser_navigate session=s-d1f08856 url=https://shop.example/cart?…
chromemcp: call 41 ended after 2.31s: browser_navigate session=s-d1f08856: ok (1204 chars, 88 kB image), t1 at https://shop.example/cart?…
chromemcp: call 42 began: devtools_call session=s-d1f08856 arguments={verbose=true} tool=take_snapshot
chromemcp: call 42 still running after 1m0s: devtools_call session=s-d1f08856: waiting for chrome-devtools-mcp to answer take_snapshot (for 1m0s), at https://shop.example/cart?…
chromemcp: call 43 began: browser_click session=s-d1f08856 ref=e12
chromemcp: call 43 abandoned after 4m0s: browser_click session=s-d1f08856: its client stopped waiting and the call goes on: waiting for the session, which is busy (for 4m0s)
```

A session's id finds everything that was asked of it, in order, and
`call 42 ` finds one call from beginning to end.

- **began** is written before the tool does anything, so a call that never
  ends is in the log too. That is the call worth finding.
- **still running** comes after a minute, then at 3, 7 and 15 minutes, then
  every 15, and says what the call is waiting for: the session (another
  call has it), `chrome-devtools-mcp` (and for which tool), a session to
  park, a Chrome to start.
- **abandoned** means the client stopped waiting: it gave up, as claude.ai
  does after four minutes, or its connection dropped. The call is not
  cancelled by that (see "How it works"), so whatever it does afterwards,
  nobody who is still there asked for.
- **ended** gives the outcome: `ok` with the size of the answer, or
  `failed:` with the error, and the tab the call worked on and where that
  tab was.

**What is left out.** Sessions carry their owner's logins, and a log
outlives them, so it says where a session went and what was done there,
never what was said:

- A URL is its scheme, host and path. `?…` and `#…` stand where a query and
  a fragment were. A part of the path that looks generated and not written
  (a document's id, a reset link's token, an email address) is `<id>`.
- Typed text, the words a click or a wait looks for, a chosen option, a
  script, a file's content, a label and a note are given by length:
  `text=<12 chars>`. A file's name is its extension (`*.pdf`). A key is
  named (`Enter`, `Control+a`) unless pressing it types a character.
- Refs, tabs, selectors, numbers and flags are shown as given, and so are
  the names of devices, modes and identities. A selector is the one thing
  shown that an agent writes freely: `input[value="…"]` would be logged
  with its value.
- An argument the list in `calllog.go` does not name is given by length, so
  a new tool's arguments stay out until someone decides otherwise.
- An answer is never logged, only its size. An error is, in 300 characters,
  with the same done to it: an argument it quotes back is replaced, its
  URLs are cut down, and where it goes on to quote the page (what a script
  threw, a select's options) or to list the session's files, it stops.
  Page titles are not logged.

**When it has stopped answering**, `kill -USR1` makes the server (or a
node) write a dump to the same log and carry on: the calls in flight with
what each is waiting for, the sessions, and every goroutine's stack with
how long it has been blocked. Each line begins `chromemcp: dump N:`, so a
dump can be picked out of a log again. In a container the server is
process 1: `kubectl exec <pod> -c mcp -- sh -c 'kill -USR1 1'`.

## Container

`ghcr.io/davefinster/chromemcp`, built for amd64 and arm64 by
`.github/workflows/docker.yml`. Debian trixie with Google Chrome from
Google's own apt repository (which serves both architectures), TigerVNC's
Xvnc, noVNC, Node 20 and `chrome-devtools-mcp` 1.8.0, and the fonts the
device profiles draw on (Liberation, Liberation Sans Narrow — a separate
package from Liberation, and the condensed stand-in for Impact and Arial
Narrow — DejaVu, Carlito, Caladea, Noto, and Selawik from its GitHub release,
checksum pinned); runs as uid 1000 with identities on `/data/identities` and
sessions under `/tmp`:

```bash
docker run -d --name chromemcp -p 127.0.0.1:8787:8787 -v chromemcp:/data --shm-size=1g \
  ghcr.io/davefinster/chromemcp serve -http :8787 \
    -oauth-issuer https://<env>.authkit.app -public-url https://chromemcp.example.com \
    -allowed-email you@example.com
```

The image sets `CHROMEMCP_NO_SANDBOX=1`: Chrome's sandbox needs user
namespaces that container runtimes usually withhold. Drop it on a runtime
that grants them. `--disable-dev-shm-usage` is always on, so a small
`/dev/shm` does not crash tabs, but a real one is kinder.

On Kubernetes: the pod behind whatever reverse proxy terminates TLS for it,
`/healthz` as the backend check, a persistent claim mounted at `/data` for
the identities (the one thing worth keeping), an emptyDir for `/tmp`, and a
memory request that allows for `-max-running` Chromes at a few hundred MB
each. The proxy must pass websockets for `/view/`.

## Nodes

A server in a container runs Chrome on SwiftShader and stand-in fonts, and
the `windows` profile can only describe a GPU it does not have. A **node**
is another machine that runs sessions' Chrome for the server — built for a
Mac, where Chrome is simply a Mac's: its real GPU (Metal, through ANGLE,
headless included), its own fonts and hardware numbers. `session_start
device=mac` places the session on a node whose OS is macOS; nothing else
about the session changes.

```
server ── mutual TLS ──▶ tailscale serve --tcp 9310 ──▶ chromemcp node (127.0.0.1:9310, as a dedicated user)
  │  relay 127.0.0.1:N ◀── chromedp, emulator, cookies,          │  Chrome --headless=new, DevTools on 9300–9309
  │                         chrome-devtools-mcp                   └─ sessions/s-…/{profile,downloads,files}
  └─ sessions/s-…/{session.json, cookies.json, files/}
```

- **The server keeps the session; the node runs the Chrome.** Metadata, the
  cookie jar, put files, the device profile, parking and the reaper stay on
  the server. The node launches and stops Chrome for a session id, relays its
  DevTools endpoint, and holds the profile and whatever Chrome downloads.
- **The DevTools endpoint comes back to loopback.** Each running remote
  session gets a relay on `127.0.0.1` that forwards everything, websockets
  included, to the node, and sends its own address as the `Host` — Chrome
  builds the URLs it advertises from that header — so chromedp, the device
  emulator and chrome-devtools-mcp connect exactly as they do to a local
  Chrome. A put file is copied to the node when a page is about to be given
  it (`DOM.setFileInputFiles` takes a path on Chrome's machine); downloads
  are listed and deleted through the node. A watcher long-polls the node, so
  a Chrome that dies there is noticed here and relaunched on next use.
- **Mutual TLS only.** Both ends present a certificate from the same CA;
  the node admits only the client names given with `-allow-client`, since
  everything that CA signed would otherwise do. Certificates are read again
  whenever their files change, so a short-lived one renewed in place (step-ca
  and the like) needs no restart. The node binds loopback by default; the
  intended way in is `tailscale serve --tcp`, which forwards raw TCP and so
  keeps the TLS end to end.
- **What a server may ask for is bounded.** The node builds Chrome's command
  line itself and accepts only the user agent, Blink settings and language
  flags, and only `TZ`/`LANG`/`LANGUAGE` in the environment — nothing that
  runs a command as its account (`--renderer-cmd-prefix`), moves the profile,
  opens the DevTools port wider or changes how Chrome is loaded (`DYLD_*`).
- **On macOS** it launches Chrome with `--use-mock-keychain` (never the
  account's keychain, and no dialog nobody can answer), keeps the GPU on in
  headless mode, turns off Chrome's own DNS client by default (`-disable-features
  AsyncDns`, so names resolve through mDNSResponder rather than by this
  account's packets to the LAN resolver), and sets the session's language
  through Chrome's `AppleLanguages` preference just before each launch —
  Chrome on macOS ignores `--lang` and the environment for it. `TZ` works as
  on Linux.
- **Headful on a Mac is a real window nobody sees.** The node's account has
  no login session, yet a non-headless Chrome launched by it renders all the
  same — the Metal GPU, screenshots, a user agent with no `HeadlessChrome` in
  it natively — in a window WindowServer never shows. The node turns off the
  throttling Chrome applies to occluded windows, which that window would
  otherwise count as. A Linux node has no display and stays headless-only.
- **The live view of a node session is a screencast** (`castview.go`), since
  there is no framebuffer for VNC: `Page.startScreencast` frames to a small
  page under the same token as the noVNC view (`/view/<tok>/cast`), and the
  viewer's mouse, wheel and keys go back as `Input.dispatch*`, and a paste as
  typing (see the live view above). It follows tabs as they open (a sign-in
  popup), lists them to switch between, and brings the one it shows to the
  front. It cannot reach what the page never sees: a native dialog, the
  browser's toolbar. Two things that used to be out of reach have their own
  way in: a security-key request is passed to the viewer's browser
  ([security keys](#security-keys-at-the-live-view)), and an extension's
  popup opens as a tab from a button in the view
  ([a password manager](#a-password-manager-in-the-session)). Any session
  without a display gets one, headless sessions here included. Its pictures
  go out only as fast as the viewer draws them (`castpace.go`): the viewer
  acknowledges each, a few at most are on their way, and of those that wait
  only the newest is kept, so a click or a change of tab over a slow link
  shows after one or two pictures and not after everything queued before it.
- **`disable_passkeys` where a key cannot be passed.** A security-key or
  passkey request that is not passed to the live view opens the browser's
  own WebAuthn dialog, which no live view can show, and which on a Mac node
  holds the page's input while it waits (Google's 2-Step Verification, "Try
  another way" unclickable). That is still what happens when the viewer's
  browser has not been set up to pass keys. With `session_start
  disable_passkeys=true` the session's pages see no WebAuthn at all
  (`passkeys.go`: no `PublicKeyCredential`, `navigator.credentials` refusing
  any `publicKey` request at once), so the site offers its other methods,
  and nothing is passed to the view either. Opt-in, because a Chrome without
  WebAuthn is itself unusual.
- **Forgotten sessions are reaped on the node.** The server deletes a
  session it is done with, but one whose record it lost (its sessions
  directory is scratch space, gone with the pod) would keep its profile —
  logins included — on the node for good. The node marks each session on
  every call about it and deletes those untouched for `-max-age` (72h, well
  beyond the server's own day).
- **Identities cross over as profile archives.** `session_start identity=`
  on a node sends the identity's profile there (a gzipped tar, minus the
  caches `copyProfile` skips; unpacked only as plain files beneath the
  profile); `identity_save` parks the session, fetches the profile back and
  saves it with the cookie jar the server already holds. An identity records
  the device it was saved from, and a session on another device is told
  what does not come across: the saved passwords, encrypted per machine,
  and the site's sense of which device it has seen before.

Run it as a dedicated standard account that owns nothing else, from launchd —
not from an SSH session, which on macOS can hand its processes the Full Disk
Access that Remote Login holds:

```xml
<!-- /Library/LaunchDaemons/com.example.chromemcp-node.plist -->
<plist version="1.0"><dict>
  <key>Label</key><string>com.example.chromemcp-node</string>
  <key>UserName</key><string>chromenode</string>
  <key>ProgramArguments</key><array>
    <string>/usr/local/bin/chromemcp</string><string>node</string>
    <string>-tls-cert</string><string>/usr/local/etc/chromemcp-node/node.crt</string>
    <string>-tls-key</string><string>/usr/local/etc/chromemcp-node/node.key</string>
    <string>-client-ca</string><string>/usr/local/etc/chromemcp-node/ca.crt</string>
    <string>-allow-client</string><string>chromemcp.example.com</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>/Users/chromenode/Library/Logs/chromemcp-node.log</string>
</dict></plist>
```

and firewall that account to the public internet: a browser loads arbitrary
pages, and on the same machine as other services a page is local code. With
pf, `user` rules drop its TCP and UDP to loopback, the private, link-local,
CGNAT (tailnet) and multicast ranges, and the LAN by interface
(`(en0:network)`: a LAN's IPv6 prefix is usually a global one). Two things
to get right: a `pass out` for loopback 9300–9309 so it can reach its own
Chrome, and a `pass in … keep state` for loopback 9300–9310, because `user`
matches the *sending* socket and the replies from its own listeners would
otherwise meet the block. `chromemcp node -h` lists the rest: `-ports`,
`-max-running` (default 1), `-max-age` (72h), `-sessions-dir` (`~/Library/Caches/chromemcp-node`).

The binary comes from the repository's releases: every `v*` tag attaches
`chromemcp-darwin-arm64` (and darwin/amd64, linux/amd64, linux/arm64) with a
`SHA256SUMS` to pin against (`.github/workflows/release.yml`).

Then on the server:

```bash
chromemcp serve ... -node mac=https://mac.example.ts.net:9310 \
  -node-cert client.crt -node-key client.key -node-ca ca.crt
```

`mac` is offered in `session_start`'s device list whenever a node is
configured, and placed on the first node that reports macOS; a node's own
`-max-running` is its limit, and the server parks the least recently used of
that node's sessions to make room. One in the middle of an action is waited
for, for up to a minute; then the new session fails, naming it.

## Exits

What a site shows depends on where its visitor is. An **exit** is a machine
somewhere else — a Raspberry Pi on a home connection is plenty — that makes
a session's connections, while its Chrome runs on this server as ever.
`session_start exit=au` starts such a session; without `exit` nothing changes.

```
Chrome ── SOCKS5, 127.0.0.1:N ──▶ server ── mutual TLS, CONNECT ──▶ chromemcp node -exit ──▶ the site
```

- **An exit is a node** ([Nodes](#nodes)) started with `-exit`: the same
  binary, port, certificates and `-allow-client`, and no Chrome needed. It
  takes `CONNECT host:port`, looks the name up itself, and connects. An exit
  node of a VPN is the usual tool for this, but it is a setting of a whole
  machine, and here one session leaves through it while the next does not.
- **It connects to the public internet only.** A page is somebody else's
  code, and must not find the exit's own network at the other end: private,
  link-local and CGNAT (tailnet) addresses are refused, as is any network the
  machine is attached to, checked on the address after the lookup. Firewall
  its account the same way, and there refuse one address more, which the
  exit cannot know behind NAT: its own router's public one, where many show
  their admin page to the inside.
- **Nothing goes around it** (`exit.go`). A proxy setting alone leaks: with
  only that, WebRTC sent a page's STUN request straight out and told the page
  this server's own address (Chrome 158). So WebRTC is held to the proxy,
  Chrome's own lookups are turned off, and loopback and link-local addresses
  go to the exit too, which refuses them. Chrome does not use QUIC through a
  SOCKS proxy.
- **It fails closed.** With the exit down a session does not start or resume,
  and a page does not load, with the exit's reason in the error.
- **The session matches the place.** Time zone and language default to the
  exit's (`-exit-timezone`, `-exit-locale`); `timezone` and `locale` override.
- **Distance is paid for once.** The server keeps a few connections to an
  exit in use open and authenticated ahead of need. At a 170 ms round trip
  that took a news site's front page from 9.5 to 7.0 s, and its first
  response from 1.6 to 0.8.
- **Not with `device=mac`.** A node's Chrome uses that machine's connection.

```bash
chromemcp node -exit -exit-timezone Australia/Sydney -exit-locale en-AU -listen :9310 \
  -tls-cert exit.crt -tls-key exit.key -client-ca ca.crt -allow-client chromemcp.example.com
chromemcp serve ... -exit au=https://pi.example.ts.net:9310 \
  -node-cert client.crt -node-key client.key -node-ca ca.crt
```

Over a long way with any packet loss, let the exit listen itself, as here,
with the firewall admitting the server alone, rather than behind `tailscale
serve`: that carries the traffic on tailscaled's own TCP, without the
kernel's better handling of loss, and the exit is the side that sends.

## Tests

`go test ./...` runs the OAuth stack against a fake authorization server,
the identity store and profile copy, the snapshot rendering, key and flag
parsing, the device profiles, the view handler, the call log (every tool is
called with marked arguments, and none that the log is to leave out may
appear in it), and the tool registry over an in-memory transport. With a Chrome on PATH it also runs
`TestBrowserIntegration`: a real headless session against a local test page
— navigate, snapshot, type, submit, select, click through a label,
scroll-into-view, screenshots, park and resume with cookies and tabs,
identity save and seed, and the `-max-running` eviction — and
`TestDeviceIntegration`: the `windows` profile with a timezone and locale
against a server that records request headers and asks for the high-entropy
client hints, checked on the page, in a worker, in a service worker, in a
popup (where the platform hint on the popup's own first navigation is checked,
the request-interception path), after a park and resume, and (with an Xvnc on
PATH) headful, including the framed outer-window size and that the `fantasy`
generic measures narrower than `system-ui`; and the `linux` profile's brand
list against the algorithm; and `TestHumanInput` / `TestHumanTools`: what a
page records of the hand, which is a curved path that slows onto the target,
press points that differ, a held button, swipes of uneven size that add up to
what was asked, and a button in a scrolling box wheeled to over the box, then
the same through the tools; `TestHumanOverSlowLink` checks the hand's rate,
button hold and key holds through a proxy that adds a round trip longer than
a node's; `TestTypingPlan` / `TestTypingRhythm` / `TestTypingTools`: a plan
that types exactly the text, with Shift only between keys, an uneven rhythm
with rollover, and, on a real page, trusted key events with real keyCodes, a
clear by Backspace, Enter in a textarea, inserted accents, a chord's
modifiers, and a long text pasted; and `TestUploadIntegration` / `TestUploadTools`:
the three shapes a site asks for a file in — a plain input, a hidden one
behind its styled label, and a button that builds its input only when
clicked — checked by what the page's own `change` handler reports, the
second of the two over the MCP wire from `file_put` to `file_delete`; and
`TestDropPageInChrome`, which opens the upload link's own page in a session
and chooses a file through it, because that page's JavaScript only ever runs
in a browser; and `TestNodeSessionIntegration`, a node in the test process
over mutual TLS on loopback with this machine's Chrome, driven through the
manager: placement, the device profile through the relay, a put file copied
over and given to a page, a download listed and deleted through the node,
park and resume with the cookie carried back, a Chrome killed on the node
noticed and relaunched, and deletion reaching the node. `TestNodeMutualTLS`
and `TestCertReload` need no Chrome: an unlisted certificate, one from
another CA and none at all are refused, the launch request is bounded, and a
renewed certificate is served without a restart. `TestExitSessionIntegration`
loads pages through an exit in the test process and tries the ways around it,
WebRTC and loopback, first in a session without an exit, where they must get
through, then in one with, where they must not; then it takes the exit away.
`TestExitTunnel`, `TestExitWarm` and `TestPublicAddr` need no Chrome. `TestPasteViewerCast`
opens a screencast view in a second session and presses the paste shortcut,
as on Linux and as on a Mac, then a key straight after it. It checks that the
session's field gets the text and then the key, and that the viewer says so.
`TestPasteViewerNoVNC` does the same through noVNC's own page on a headful
session, but only with `CHROMEMCP_TEST_NOVNC` set to a noVNC directory and an
Xvnc at hand, which only a workstation has. `TestAppRegistry` reads the live
view's declarations as a host does; `TestAppView` frames the app's page from
another origin, under the strictest content security policy its resource's
declaration allows, in a page that does a host's half of the protocol, and
goes through it as a person would: the click that takes control and goes no
further, a click, typing, a paste and a copy, the address bar, tabs, full
screen, "Done", a newer view taking over, a parked session left parked and
then resumed, a deleted one. `TestAppViewFromText` gives a view only the
result's words, then takes the server away and checks that the view stops
trying. `TestAppViewRFB` does the whole display, noVNC's modules
imported across origins, a paste posted across them and a copy brought
back, under the same conditions as `TestPasteViewerNoVNC`. `TestCastViewControls` and
`TestPasteAcrossOrigins` check the server's side of those alone.
`TestAppReferenceHost` is the check on all of that, since the page speaks
the host's protocol by hand: it runs the app, unchanged, in the reference
host — `examples/basic-host` of
[modelcontextprotocol/ext-apps](https://github.com/modelcontextprotocol/ext-apps),
which is the SDK's own bridge behind a sandbox page of another origin — and
goes through the handshake, the policy made from the resource's declaration,
the frame's height, control and the model's context, full screen, a link, a
parked session resumed through the host's tool call, a second view, and the
teardown. It needs that example built (`npm install`, then `vite build` once
with `INPUT=index.html` and once with `INPUT=sandbox.html`), its directory in
`CHROMEMCP_TEST_BASIC_HOST`, node 24 to run its `serve.ts`, and port 8081,
which the example's page has built in, free. They skip themselves where there
is no Chrome, as in the image's build stage; `CHROMEMCP_TEST_NO_CHROME=1`
skips them anywhere.

`TestKeysRelay` asks a page for a key with a stand-in for the live view on
the other end of the websocket: with no view the session's own (virtual)
authenticator answers; a view that can answer is sent the request as JSON
with the page's real origin, and its answer becomes a credential the page
can use; an error, a refusal, the page's own abort and a second view are
each carried the right way; and the wrapped functions look native to the
page. `TestKeysViewer` puts a second Chrome at the screencast view, with a
virtual key of its own, and registers and signs in through the buttons a
person would press; `TestKeysViewerNoVNC` does the same at noVNC's page on
a headful session. Both skip unless this machine's Chrome has the policy
that lets a page pass keys (above; the test adds the switch itself).
`TestSharedExchange` is the jar's arithmetic alone, and `TestSharedSignIn`
runs it between real sessions: the first one fills the jar, the next starts
from it, a change in one running session reaches the other, and a park
trades once more. `TestStartExtensions`, `TestProfileExtensions` and
`TestExtensionTabsAreNotTheSessions` cover what `extensions` accepts, where
a profile is found to hold one, and that an extension's page is neither
adopted as a tab nor navigated to. `extview_test.go` loads a stand-in
extension into running sessions and presses the views' buttons for it: one
that arrives while the screencast is open, one that fills the page it was
opened on, one opened over a site's sign-in popup, and both kinds of the
view in the conversation.
`TestNodeCarriesExtensions` checks that an identity's extension is named for
a node's Chrome. Installing a real extension is not in the suite: it needs
the Web Store, and a Mac.

## Licence

[MIT](LICENSE).
