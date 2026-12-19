package main

// The MCP tools (see mcp.go): they drive the active tab, as the http
// pages do, and take turns with them on the browser (browserMu). With
// -vnc a person sees what the agent does, and the tab is the one VNC shows.
// Elements have numbers (refs) from read: the text calls a link [About][12]
// and click ref 12 clicks it. The refs live in WRP's isolated world
// (selWorld), where the page's scripts cannot see them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

const (
	mcpMaxPx   = 1568  // the longest side of a picture: a larger one the model sees smaller
	mcpTextMax = 15000 // characters of page text in one answer
	mcpTiles   = 6     // pictures of a whole page, a viewport each
)

var (
	mcpW, mcpH int64  = 1280, 800 // -mcpg: the viewport, without -vnc
	mcpScale          = 1.0       // CSS px a px of the last screenshot: x,y of a click
	mcpDlDir   string             // downloads stay here for the agent
)

// mcpInit reads -mcpg
func mcpInit() error {
	switch *mcpMode {
	case "", "stdio", "http":
	default:
		return fmt.Errorf("-mcp %q: stdio or http", *mcpMode)
	}
	if n, err := fmt.Sscanf(*mcpGeom, "%dx%d", &mcpW, &mcpH); err != nil || n != 2 || mcpW < 100 || mcpH < 100 {
		return fmt.Errorf("-mcpg %q: width x height, as 1280x800", *mcpGeom)
	}
	mcpDlDir = filepath.Join(os.TempDir(), "wrp-downloads")
	return nil
}

// the tabs WRP drives for MCP without -vnc, by target: the contexts stay,
// so a tab is not attached twice. order: as they came.
var mcpTabs = struct {
	sync.Mutex
	ctx   map[target.ID]mcpTabCtx
	order []target.ID
	notes []string // dialogs: told in the next answer
}{ctx: map[target.ID]mcpTabCtx{}}

type mcpTabCtx struct {
	ctx  context.Context
	cncl context.CancelFunc
}

func mcpNote(format string, args ...any) {
	mcpTabs.Lock()
	mcpTabs.notes = append(mcpTabs.notes, fmt.Sprintf(format, args...))
	mcpTabs.Unlock()
}

// mcpT is one tool call on one tab
type mcpT struct {
	cctx context.Context // the call: cancelled with it
	tab  context.Context
}

// mcpRq: the http request the shared waits log as
func mcpRq() *wrpReq {
	return &wrpReq{r: &http.Request{RemoteAddr: "MCP"}}
}

func mcpCall(cctx context.Context, name string, a map[string]any) *mcpRes {
	st := time.Now()
	browserMu.Lock()
	defer browserMu.Unlock()
	vncCheckBrowser() // a browser that went away comes back
	t := &mcpT{cctx: cctx, tab: brCtx()}
	if err := t.prep(); err != nil {
		return mcpFail("browser: %v", err)
	}
	var r *mcpRes
	switch name {
	case "navigate":
		r = t.navigate(a)
	case "search":
		r = t.search(a)
	case "read":
		r = &mcpRes{}
		t.status(r)
		if err := t.text(r, a); err != nil {
			r = mcpFail("read: %v", err)
		}
	case "screenshot":
		r = &mcpRes{}
		t.status(r)
		if err := t.shot(r, argBool(a, "full", false), int(argNum(a, "ref", 0))); err != nil {
			r = mcpFail("screenshot: %v", err)
		}
	case "click":
		r = t.click(a)
	case "hover":
		r = t.hover(a)
	case "type":
		r = t.typeText(a)
	case "key":
		r = t.key(a)
	case "scroll":
		r = t.scroll(a)
	case "select":
		r = t.selectOpt(a)
	case "history":
		r = t.history(a)
	case "wait":
		r = t.wait(a)
	case "eval":
		r = t.eval(a)
	case "tabs":
		r = t.tabs(a)
	case "upload":
		r = t.upload(a)
	default:
		r = mcpFail("no tool %q", name)
	}
	t.notes(r)
	mcpLogf("%s %vms", name, time.Since(st).Milliseconds())
	return r
}

// run runs acts on the tab, at most to long, and stops when the call is
// cancelled. A tab is opened (attached) on its own context first, as in
// vncRun: a deadline must not own it.
func (t *mcpT) run(to time.Duration, acts ...act) error {
	ctx := t.tab
	if ctx == nil {
		return errors.New("no browser")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c := chromedp.FromContext(ctx); c == nil || c.Target == nil {
		if err := chromedp.Do(ctx); err != nil {
			return err
		}
	}
	tctx, cncl := context.WithTimeout(ctx, to)
	defer cncl()
	stop := context.AfterFunc(t.cctx, cncl)
	defer stop()
	return chromedp.Do(tctx, acts...)
}

func (t *mcpT) eval(a map[string]any) *mcpRes {
	js := argStr(a, "js")
	if js == "" {
		return mcpFail("eval: no js")
	}
	var v json.RawMessage
	var err error
	if argStr(a, "world") == "page" {
		err = t.run(30*time.Second, af(func(ctx context.Context) error {
			return evalTo(ctx, js, &v, chromedp.EvalAwaitPromise)
		}))
	} else {
		err = t.wrp(30*time.Second, js, &v)
	}
	if err != nil {
		return mcpFail("eval: %v", err)
	}
	s := string(v)
	if s == "" {
		s = "undefined"
	}
	if len(s) > 50000 {
		s = s[:50000] + "... (cut at 50000 bytes)"
	}
	return &mcpRes{text: []string{s}}
}

// wrp runs js in WRP's isolated world (wrpEval)
func (t *mcpT) wrp(to time.Duration, js string, res any) error {
	return t.run(to, af(func(ctx context.Context) error {
		return wrpEval(ctx, js, res)
	}))
}

func tabID(ctx context.Context) target.ID {
	if c := chromedp.FromContext(ctx); c != nil && c.Target != nil {
		return c.Target.TargetID
	}
	return ""
}

// prep makes the tab ready: attached, known, its dialogs answered, its
// viewport -mcpg (the http pages set their own size)
func (t *mcpT) prep() error {
	if err := t.run(vncTabTO); err != nil {
		return err
	}
	if vncOn() {
		return nil // the viewport and the dialogs are VNC's
	}
	id := tabID(t.tab)
	mcpTabs.Lock()
	_, known := mcpTabs.ctx[id]
	if !known {
		for k, c := range mcpTabs.ctx { // a new browser: the old tabs are gone
			if c.ctx.Err() != nil {
				delete(mcpTabs.ctx, k)
				mcpTabs.order = slices.DeleteFunc(mcpTabs.order, func(o target.ID) bool { return o == k })
			}
		}
		mcpTabs.ctx[id] = mcpTabCtx{t.tab, brCncl()}
		mcpTabs.order = append(mcpTabs.order, id)
	}
	mcpTabs.Unlock()
	if !known {
		mcpDialogs(t.tab)
	}
	return t.run(vncActTO, metrics(mcpW, mcpH, 1))
}

// mcpDialogs answers the tab's dialogs: one that only tells something is
// accepted, one that asks is refused, as VNC does (vncDialog). Headless has
// nobody to show them to, and the tab waits for an answer.
func mcpDialogs(ctx context.Context) {
	chromedp.Listen(ctx, func(ev any) {
		e, ok := ev.(*page.EventJavascriptDialogOpening)
		if !ok {
			return
		}
		go func() {
			yes := e.Type == page.DialogTypeAlert || e.Type == page.DialogTypeBeforeunload
			err := vncRun(ctx, vncActTO, af(func(cx context.Context) error {
				_, err := chromedp.Call(cx, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: yes})
				return err
			}))
			how := "refused"
			if yes {
				how = "accepted"
			}
			if err != nil {
				how += fmt.Sprintf(" (%v)", err)
			}
			mcpNote("The page showed a dialog (%s) %q: %s.", e.Type, e.Message, how)
		}()
	})
}

func (t *mcpT) notes(r *mcpRes) {
	mcpTabs.Lock()
	n := mcpTabs.notes
	mcpTabs.notes = nil
	mcpTabs.Unlock()
	r.text = append(r.text, n...)
}

// status: the page's title and address
func (t *mcpT) status(r *mcpRes) {
	var s []string
	if err := t.wrp(5*time.Second, `[document.title, location.href]`, &s); err != nil || len(s) != 2 {
		var title, loc string
		t.run(5*time.Second, af(func(ctx context.Context) error {
			title, _ = runT(ctx, chromedp.Title())
			loc, _ = runT(ctx, chromedp.Location())
			return nil
		}))
		s = []string{title, loc}
	}
	r.add("Title: %s\nURL: %s", s[0], s[1])
	if !vncOn() {
		mcpTabs.Lock()
		n := len(mcpTabs.order)
		mcpTabs.Unlock()
		if n > 1 {
			r.add("Tabs: %d (tabs lists them)", n)
		}
	}
}

// look answers an action: the status, and what look asks for
func (t *mcpT) look(r *mcpRes, a map[string]any, def string) *mcpRes {
	if r == nil {
		r = &mcpRes{}
	}
	t.status(r)
	l := argStr(a, "look")
	if l == "" {
		l = def
	}
	if l == "text" || l == "both" {
		if err := t.text(r, a); err != nil {
			r.add("No text: %v", err)
		}
	}
	if l == "screenshot" || l == "both" {
		if err := t.shot(r, false, 0); err != nil {
			r.add("No screenshot: %v", err)
		}
	}
	return r
}

// act runs a (a click, keys, a navigation) and waits for what it started:
// a new page in the tab (waitNav), a new tab, a download, a bot check, and
// the render (waitForRender)
func (t *mcpT) act(r *mcpRes, a act) error {
	return t.actNav(r, waitNav(a))
}

// actNav is act for an action that waits for its page itself
func (t *mcpT) actNav(r *mcpRes, a act) error {
	resetDownloadState()
	before := t.pageIDs()
	rq := mcpRq()
	if err := t.run(*delay+20*time.Second, a); err != nil {
		return err
	}
	t.download(r)
	nt := t.newTab(r, before)
	t.run(20*time.Second, rq.waitBotCheck(), waitForRender())
	if !nt && t.newTab(r, before) {
		t.run(20*time.Second, rq.waitBotCheck(), waitForRender())
	}
	return nil
}

// ---- navigate, search, history ----

// mcpURL: an address as given, https:// before a host name, or a search for
// words
func mcpURL(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case strings.Contains(s, "://"), strings.HasPrefix(s, "about:"), strings.HasPrefix(s, "data:"),
		strings.HasPrefix(s, "chrome:"), strings.HasPrefix(s, "brave:"), strings.HasPrefix(s, "view-source:"):
		return s
	case strings.HasPrefix(s, "localhost"), strings.HasPrefix(s, "127.0.0.1"), strings.HasPrefix(s, "[::1]"):
		return "http://" + s
	case !strings.ContainsAny(s, " \t") && strings.Contains(strings.SplitN(s, "/", 2)[0], "."):
		return "https://" + s
	}
	return *searchEng + url.QueryEscape(s)
}

func (t *mcpT) navigate(a map[string]any) *mcpRes {
	u := argStr(a, "url")
	if strings.TrimSpace(u) == "" {
		return mcpFail("navigate: no url")
	}
	return t.goTo(mcpURL(u), a, "screenshot")
}

func (t *mcpT) goTo(u string, a map[string]any, def string) *mcpRes {
	mcpLogf("navigate %s", u)
	r := &mcpRes{}
	if err := t.act(r, vncNav(u)); err != nil {
		r.add("Navigation error: %v", err)
		r.isErr = true
	}
	return t.look(r, a, def)
}

var mcpEngines = map[string]string{
	"duckduckgo": "https://duckduckgo.com/?q=",
	"google":     "https://www.google.com/search?q=",
	"bing":       "https://www.bing.com/search?q=",
	"brave":      "https://search.brave.com/search?q=",
	"startpage":  "https://www.startpage.com/do/search?q=",
}

func (t *mcpT) search(a map[string]any) *mcpRes {
	q := strings.TrimSpace(argStr(a, "query"))
	if q == "" {
		return mcpFail("search: no query")
	}
	e := *searchEng
	if s, ok := mcpEngines[argStr(a, "engine")]; ok {
		e = s
	}
	return t.goTo(e+url.QueryEscape(q), a, "text")
}

func (t *mcpT) history(a map[string]any) *mcpRes {
	r := &mcpRes{}
	var step act // back and forward wait for the page: from the cache it has no load event
	switch argStr(a, "go") {
	case "back":
		step = navigateHistory(-1)
	case "forward":
		step = navigateHistory(1)
	case "reload":
		step = waitNav(cmd(page.Reload, page.ReloadParams{}))
	default:
		return mcpFail("history: go is back, forward or reload")
	}
	if err := t.actNav(r, step); err != nil {
		r.add("Error: %v", err)
		r.isErr = true
	}
	return t.look(r, a, "screenshot")
}

// ---- tabs ----

// pageIDs: the page targets now, to find a tab that an action opens
func (t *mcpT) pageIDs() map[target.ID]bool {
	if vncOn() {
		return nil // VNC adopts the new tabs (vncTabSync)
	}
	infos, err := t.targets()
	if err != nil {
		return nil
	}
	m := map[target.ID]bool{}
	for _, ti := range infos {
		m[ti.TargetID] = true
	}
	return m
}

// targets: the tabs, not the browser's own pages (Brave Origin's purchase
// dialog) or devtools
func (t *mcpT) targets() ([]*target.Info, error) {
	ctx, cncl := context.WithTimeout(brRoot(), vncTabTO)
	defer cncl()
	infos, err := chromedp.Targets(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(infos, func(ti *target.Info) bool {
		return ti.Type != "page" || strings.HasPrefix(ti.URL, "chrome") || strings.HasPrefix(ti.URL, "brave:") ||
			strings.HasPrefix(ti.URL, "devtools:")
	}), nil
}

// newTab: a tab the page opened from this one (a link to _blank,
// window.open) becomes the active one, as in a browser
func (t *mcpT) newTab(r *mcpRes, before map[target.ID]bool) bool {
	if before == nil {
		return false
	}
	cur := tabID(t.tab)
	infos, err := t.targets()
	if err != nil {
		return false
	}
	for _, ti := range infos {
		if before[ti.TargetID] || ti.OpenerID != cur {
			continue
		}
		if err := t.switchTo(ti.TargetID); err != nil {
			r.add("The page opened a new tab, not switched to it: %v", err)
			return false
		}
		r.add("The page opened a new tab, now the active one.")
		return true
	}
	return false
}

// mcpAttach attaches to tab id, at most vncTabTO. The tab belongs to the
// context of its first Run, so that one has no deadline (see vncRun): a
// cancel stops it. A popup of bot-detector.rebrowser.net never answered
// chromedp's Runtime.enable.
func mcpAttach(id target.ID) (context.Context, context.CancelFunc, error) {
	nctx, ncncl := chromedp.NewContext(brRoot(), chromedp.WithTargetID(id), chromedp.WithRuntimeDisabled())
	done := make(chan error, 1)
	go func() { done <- chromedp.Do(nctx) }()
	select {
	case err := <-done:
		if err != nil {
			ncncl()
			return nil, nil, err
		}
		return nctx, ncncl, nil
	case <-time.After(vncTabTO):
		ncncl()
		return nil, nil, fmt.Errorf("tab %s does not answer", id)
	}
}

// switchTo makes tab id the active one, attached once
func (t *mcpT) switchTo(id target.ID) error {
	mcpTabs.Lock()
	c, ok := mcpTabs.ctx[id]
	mcpTabs.Unlock()
	if !ok || c.ctx.Err() != nil {
		nctx, ncncl, err := mcpAttach(id)
		if err != nil {
			return err
		}
		uaApply(nctx)
		winMinimize(nctx)
		selPopupInstall(nctx)
		mcpDialogs(nctx)
		c = mcpTabCtx{nctx, ncncl}
		mcpTabs.Lock()
		mcpTabs.ctx[id] = c
		if !slices.Contains(mcpTabs.order, id) {
			mcpTabs.order = append(mcpTabs.order, id)
		}
		mcpTabs.Unlock()
	}
	setBrCtx(c.ctx, c.cncl)
	t.tab = c.ctx
	// a tab behind another one in its window is hidden: no frames, and
	// the wheel waited for one
	return t.run(vncActTO, cmd(page.BringToFront, cdp.Empty{}), metrics(mcpW, mcpH, 1))
}

// tabList: the tabs in their order, closed ones out, new ones in
func (t *mcpT) tabList() ([]*target.Info, error) {
	infos, err := t.targets()
	if err != nil {
		return nil, err
	}
	by := map[target.ID]*target.Info{}
	for _, ti := range infos {
		by[ti.TargetID] = ti
	}
	mcpTabs.Lock()
	defer mcpTabs.Unlock()
	mcpTabs.order = slices.DeleteFunc(mcpTabs.order, func(id target.ID) bool {
		if by[id] == nil {
			if c, ok := mcpTabs.ctx[id]; ok {
				if c.ctx != brRoot() {
					c.cncl()
				}
				delete(mcpTabs.ctx, id)
			}
			return true
		}
		return false
	})
	for _, ti := range slices.Backward(infos) { // Targets lists the newest first
		if !slices.Contains(mcpTabs.order, ti.TargetID) {
			mcpTabs.order = append(mcpTabs.order, ti.TargetID)
		}
	}
	l := make([]*target.Info, 0, len(mcpTabs.order))
	for _, id := range mcpTabs.order {
		l = append(l, by[id])
	}
	return l, nil
}

func (t *mcpT) tabs(a map[string]any) *mcpRes {
	if vncOn() {
		return t.vncTabs(a)
	}
	what := argStr(a, "action")
	i := int(argNum(a, "index", 0))
	l, err := t.tabList()
	if err != nil {
		return mcpFail("tabs: %v", err)
	}
	cur := tabID(t.tab)
	switch what {
	case "", "list":
		r := &mcpRes{}
		for n, ti := range l {
			m := " "
			if ti.TargetID == cur {
				m = "*"
			}
			r.add("%s %d: %s — %s", m, n+1, ti.Title, ti.URL)
		}
		return r
	case "switch":
		if i < 1 || i > len(l) {
			return mcpFail("tabs: index 1 to %d", len(l))
		}
		if err := t.switchTo(l[i-1].TargetID); err != nil {
			return mcpFail("tabs: %v", err)
		}
		return t.look(nil, a, "screenshot")
	case "new":
		u := "about:blank"
		if s := argStr(a, "url"); s != "" {
			u = mcpURL(s)
		}
		var id target.ID
		err := t.run(vncTabTO, af(func(ctx context.Context) error {
			r, err := chromedp.CallBrowser(ctx, target.CreateTarget, target.CreateTargetParams{URL: "about:blank", NewWindow: new(true)})
			id = r.TargetID
			return err
		}))
		if err == nil {
			err = t.switchTo(id)
		}
		if err != nil {
			return mcpFail("tabs: %v", err)
		}
		if u == "about:blank" {
			return t.look(nil, a, "none")
		}
		return t.goTo(u, a, "screenshot")
	case "close":
		if i == 0 {
			i = slices.IndexFunc(l, func(ti *target.Info) bool { return ti.TargetID == cur }) + 1
		}
		if i < 1 || i > len(l) {
			return mcpFail("tabs: index 1 to %d", len(l))
		}
		if len(l) == 1 {
			return mcpFail("tabs: the last tab stays; navigate it to about:blank")
		}
		id := l[i-1].TargetID
		if id == cur { // another tab first: the closed one's context goes
			next := l[0].TargetID
			if next == id {
				next = l[1].TargetID
			}
			if err := t.switchTo(next); err != nil {
				return mcpFail("tabs: %v", err)
			}
		}
		// on the browser: chromedp refuses it on a tab
		err := t.run(vncTabTO, af(func(ctx context.Context) error {
			_, err := chromedp.CallBrowser(ctx, target.CloseTarget, target.CloseTargetParams{TargetID: id})
			return err
		}))
		if err != nil {
			return mcpFail("tabs: %v", err)
		}
		mcpTabs.Lock()
		if c, ok := mcpTabs.ctx[id]; ok {
			if c.ctx != brRoot() { // the first tab's context holds the browser
				c.cncl()
			}
			delete(mcpTabs.ctx, id)
		}
		mcpTabs.order = slices.DeleteFunc(mcpTabs.order, func(o target.ID) bool { return o == id })
		mcpTabs.Unlock()
		return t.look(nil, a, "none")
	}
	return mcpFail("tabs: action is list, switch, new or close")
}

// vncTabs: with -vnc the tabs are VNC's. Its calls take browserMu.
func (t *mcpT) vncTabs(a map[string]any) *mcpRes {
	i := int(argNum(a, "index", 0))
	vncSrv.Lock()
	n := len(vncSrv.tabs)
	vncSrv.Unlock()
	unlocked := func(f func()) {
		browserMu.Unlock()
		defer browserMu.Lock()
		f()
	}
	switch argStr(a, "action") {
	case "", "list":
		r := &mcpRes{}
		vncSrv.Lock()
		for k, tb := range vncSrv.tabs {
			m := " "
			if k == vncSrv.active {
				m = "*"
			}
			r.add("%s %d: %s — %s", m, k+1, tb.title, tb.url)
		}
		vncSrv.Unlock()
		return r
	case "switch":
		if i < 1 || i > n {
			return mcpFail("tabs: index 1 to %d", n)
		}
		unlocked(func() { vncSwitchTab(i - 1) })
	case "new":
		unlocked(vncNewTab)
		if s := argStr(a, "url"); s != "" {
			t.tab = brCtx()
			return t.goTo(mcpURL(s), a, "screenshot")
		}
	case "close":
		if i < 1 || i > n {
			return mcpFail("tabs: index 1 to %d", n)
		}
		unlocked(func() { vncCloseTab(i - 1) })
	default:
		return mcpFail("tabs: action is list, switch, new or close")
	}
	t.tab = brCtx()
	return t.look(nil, a, "screenshot")
}

// ---- downloads ----

// download: a file the action downloaded goes to mcpDlDir
func (t *mcpT) download(r *mcpRes) {
	dlTrack.Lock()
	on := dlTrack.ev != nil
	dlTrack.Unlock()
	if !on {
		return
	}
	f := waitForDownload()
	if f == nil {
		r.add("A download began, and did not end.")
		return
	}
	if err := os.MkdirAll(mcpDlDir, 0o755); err != nil {
		r.add("Download %s not saved: %v", f.name, err)
		return
	}
	name := filepath.Base(f.name)
	if name == "." || name == "/" || name == "" {
		name = "download"
	}
	p := filepath.Join(mcpDlDir, name)
	ext := filepath.Ext(name)
	for n := 1; ; n++ {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			break
		}
		p = filepath.Join(mcpDlDir, fmt.Sprintf("%s-%d%s", strings.TrimSuffix(name, ext), n, ext))
	}
	if err := os.WriteFile(p, f.data, 0o644); err != nil {
		r.add("Download %s not saved: %v", f.name, err)
		return
	}
	typ := mime.TypeByExtension(ext)
	if typ == "" {
		typ = http.DetectContentType(f.data)
	}
	r.add("Downloaded: %s (%d bytes, %s)", p, len(f.data), typ)
}

// ---- text ----

// mcpReadJS: the page as text, in the order a person reads it, with what
// can be used as [what][n]: links, buttons, inputs. n is a ref. Hidden
// parts are left out. Shadow DOM is read, frames are not.
const mcpReadJS = `(function(){
var refs=[null],links={},out=[],size=0;
window.__wrpRefs=refs;
var SKIP={script:1,style:1,noscript:1,template:1,head:1,meta:1,link:1,title:1,svg:1,canvas:1,object:1,embed:1,datalist:1};
var BLOCK=/^(block|flex|grid|list-item|table|table-row|table-caption|flow-root|table-row-group|table-header-group|table-footer-group)$/;
var ROLE=/^(button|link|tab|menuitem|menuitemcheckbox|menuitemradio|option|checkbox|radio|switch|treeitem|combobox)$/;
function sp(s){return (s||'').replace(/\s+/g,' ').trim()}
function cut(s,n){return s.length>n?s.slice(0,n-1)+'…':s}
function q(s){return '"'+cut(sp(s),80).replace(/"/g,"'")+'"'}
function put(s){out.push(s);size+=s.length}
function name(e){
 var s=e.getAttribute('aria-label')||'';
 if(!s&&e.labels&&e.labels.length)s=e.labels[0].innerText;
 if(!s)s=e.getAttribute('placeholder')||e.getAttribute('title')||e.getAttribute('name')||'';
 return sp(s)}
function text(e){
 var s=sp(e.innerText);
 if(!s)s=sp(e.getAttribute('aria-label')||e.getAttribute('title'));
 if(!s){var i=e.querySelector('img[alt]');if(i)s=sp(i.alt)}
 if(!s){var t=e.querySelector('svg title');if(t)s=sp(t.textContent)}
 return cut(s,120)}
function ref(e,s){refs.push(e);var n=refs.length-1;put(' ['+s+']['+n+'] ');return n}
function nm(e){var s=name(e);return s?' '+q(s):''}
function kids(n,pre,hid){for(var c=n.firstChild;c;c=c.nextSibling)walk(c,pre,hid)}
function walk(n,pre,hid){
 if(size>400000)return;
 if(n.nodeType===3){if(!hid)put(pre?n.data:n.data.replace(/\s+/g,' '));return}
 if(n.nodeType===11){kids(n,pre,hid);return}
 if(n.nodeType!==1)return;
 var e=n,t=e.localName;
 if(SKIP[t])return;
 var s=getComputedStyle(e);
 if(s.display==='none')return;
 hid=s.visibility!=='visible';
 var role=e.getAttribute('role')||'';
 if(t==='br'){put('\n');return}
 if(t==='hr'){put('\n---\n');return}
 if(t==='img'){if(!hid&&sp(e.alt))put(' [image: '+cut(sp(e.alt),80)+'] ');return}
 if(t==='iframe'||t==='frame'){if(!hid&&e.src)put(' [frame: '+cut(e.src,100)+'] ');return}
 if(!hid){
  if(t==='a'&&e.hasAttribute('href')){links[ref(e,text(e)||'link')]=e.href;return}
  if(t==='input'){
   var ty=(e.type||'text').toLowerCase();
   if(ty==='hidden')return;
   if(/^(submit|button|reset|image)$/.test(ty)){ref(e,'button: '+cut(sp(e.value||e.alt||name(e)||ty),80));return}
   if(ty==='checkbox'||ty==='radio'){ref(e,ty+(e.checked?' checked':'')+nm(e));return}
   if(ty==='file'){ref(e,'file input'+nm(e));return}
   var v=ty==='password'?(e.value?'***':''):e.value;
   ref(e,'input'+(ty!=='text'?' '+ty:'')+nm(e)+' = '+q(v));return}
  if(t==='textarea'){ref(e,'textarea'+nm(e)+' = '+q(e.value));return}
  if(t==='select'){
   var o=[].slice.call(e.options,0,25).map(function(o){return sp(o.text)}).join(' | ');
   ref(e,'select'+nm(e)+' = '+q(e.selectedIndex>=0?e.options[e.selectedIndex].text:'')+' options: '+cut(o,300));return}
  if(t==='button'||t==='summary'||ROLE.test(role)){
   var w=t==='summary'?'summary':role&&role!=='button'?role:'button';
   var c=e.getAttribute('aria-checked')||e.getAttribute('aria-selected')||e.getAttribute('aria-pressed')||e.getAttribute('aria-expanded');
   var l=text(e)||name(e);ref(e,w+(c==='true'?' (on)':'')+(l?': '+l:''));return}
  if(e.isContentEditable&&!(e.parentElement&&e.parentElement.isContentEditable)){ref(e,'editable'+nm(e)+' = '+q(e.innerText));return}
 }
 var h=/^h([1-6])$/.exec(t);
 if(h){put('\n\n'+'######'.slice(0,+h[1])+' ');kids(e,pre,hid);put('\n\n');return}
 if(t==='li'){put('\n- ');kids(e,pre,hid);return}
 if(t==='td'||t==='th'){put(' | ');kids(e,pre,hid);return}
 if(t==='tr'){put('\n');kids(e,pre,hid);put(' |\n');return}
 if(t==='pre')pre=true;
 var blk=BLOCK.test(s.display);
 if(blk)put('\n');
 if(e.shadowRoot)kids(e.shadowRoot,pre,hid);
 else if(t==='slot'){var as=e.assignedNodes({flatten:true});if(as.length)as.forEach(function(c){walk(c,pre,hid)});else kids(e,pre,hid)}
 else kids(e,pre,hid);
 if(blk)put('\n');
}
if(document.body)walk(document.body,false,false);
var txt=out.join('').replace(/[ \t\u00a0]+/g,' ').replace(/ *\n */g,'\n').replace(/\n- *\n+/g,'\n- ').replace(/\n{3,}/g,'\n\n').trim();
return {title:document.title,url:location.href,text:txt,links:links};
})()`

var mcpRefRE = regexp.MustCompile(`\]\[(\d+)\]`)

// text adds the page as text (mcpReadJS): max-chars from offset, then the
// addresses of the links in that part
func (t *mcpT) text(r *mcpRes, a map[string]any) error {
	var pg struct {
		Text  string            `json:"text"`
		Links map[string]string `json:"links"`
	}
	if err := t.wrp(20*time.Second, mcpReadJS, &pg); err != nil {
		return err
	}
	max := int(argNum(a, "max-chars", mcpTextMax))
	off := int(argNum(a, "offset", 0))
	rs := []rune(pg.Text)
	if off < 0 || off > len(rs) {
		off = 0
	}
	end := len(rs)
	if max > 0 && off+max < end {
		end = off + max
	}
	part := string(rs[off:end])
	if part == "" {
		part = "(no text)"
	}
	r.add("\n%s", part)
	if end < len(rs) || off > 0 {
		r.add("\n[characters %d to %d of %d; more with read offset %d]", off, end, len(rs), end)
	}
	if argBool(a, "links", true) {
		var l []string
		for _, m := range mcpRefRE.FindAllStringSubmatch(part, -1) {
			if h, ok := pg.Links[m[1]]; ok && !strings.HasPrefix(h, "javascript:") {
				l = append(l, fmt.Sprintf("[%s]: %s", m[1], h))
			}
		}
		if len(l) > 0 {
			r.add("\nLinks:\n%s", strings.Join(l, "\n"))
		}
	}
	return nil
}

// ---- screenshots ----

// mcpBoxJS: the box of ref %d in the page (CSS px), scrolled into view
const mcpBoxJS = `(function(n){var e=(window.__wrpRefs||[])[n];if(!e||!e.isConnected)return null;
e.scrollIntoView({block:'center',inline:'center',behavior:'instant'});
var r=e.getBoundingClientRect();return {x:r.left+scrollX,y:r.top+scrollY,w:r.width,h:r.height}})(%d)`

// shot adds a JPEG of the viewport, of the whole page (full: in pictures of
// a viewport each), or of ref's box. A picture is at most mcpMaxPx on its
// longest side: Chrome makes it smaller (the clip's scale).
func (t *mcpT) shot(r *mcpRes, full bool, ref int) error {
	var vv *page.VisualViewport
	var cs *dom.Rect
	err := t.run(10*time.Second, af(func(ctx context.Context) error {
		m, err := layout(ctx)
		vv, cs = m.CSSVisualViewport, m.CSSContentSize
		return err
	}))
	if err != nil {
		return err
	}
	vw, vh := vv.ClientWidth, vv.ClientHeight
	if vw < 1 || vh < 1 {
		return fmt.Errorf("the viewport is %vx%v", vw, vh)
	}
	scale := math.Min(1, mcpMaxPx/math.Max(vw, vh))
	switch {
	case ref > 0:
		var b struct{ X, Y, W, H float64 }
		if err := t.wrp(5*time.Second, fmt.Sprintf(mcpBoxJS, ref), &b); err != nil {
			return err
		}
		if b.W < 1 || b.H < 1 {
			return fmt.Errorf("ref %d is not on the page (or has no size): read again", ref)
		}
		p := 8.0
		c := page.Viewport{X: math.Max(0, b.X-p), Y: math.Max(0, b.Y-p), Width: b.W + 2*p, Height: b.H + 2*p}
		c.Scale = math.Min(1, mcpMaxPx/math.Max(c.Width, c.Height))
		img, err := t.capture(c, true)
		if err != nil {
			return err
		}
		r.images = append(r.images, img)
		r.add("Picture of ref %d, for looking only: click by ref.", ref)
	case full:
		n := 0
		for y := 0.0; y < cs.Height && n < mcpTiles; y += vh {
			img, err := t.capture(page.Viewport{X: 0, Y: y, Width: vw, Height: math.Min(vh, cs.Height-y), Scale: scale}, true)
			if err != nil {
				return err
			}
			r.images = append(r.images, img)
			n++
		}
		more := ""
		if float64(n)*vh < cs.Height {
			more = fmt.Sprintf(", %d px of it in these %d pictures", int(float64(n)*vh), n)
		}
		r.add("The whole page: %d px tall%s. For looking only: click by ref, or scroll and take a screenshot.", int(cs.Height), more)
	default:
		img, err := t.capture(page.Viewport{X: vv.PageX, Y: vv.PageY, Width: vw, Height: vh, Scale: scale}, false)
		if err != nil {
			return err
		}
		r.images = append(r.images, img)
		if cfg, err := jpeg.DecodeConfig(bytes.NewReader(img)); err == nil && cfg.Width > 0 {
			mcpScale = vw / float64(cfg.Width)
		}
	}
	return nil
}

func (t *mcpT) capture(c page.Viewport, beyond bool) ([]byte, error) {
	var b []byte
	err := t.run(20*time.Second, af(func(ctx context.Context) error {
		r, err := chromedp.Call(ctx, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format: page.CaptureScreenshotFormatJpeg, Quality: new(int64(85)),
			Clip: &c, CaptureBeyondViewport: new(beyond), FromSurface: new(true)})
		b = r.Data
		return err
	}))
	return b, err
}

// ---- mouse ----

// mcpPointJS: the middle of ref %d on the screen, scrolled into view, and
// what is on top there (the click goes to that). An input made invisible
// (a styled checkbox) is clicked on its label.
const mcpPointJS = `(function(n){var e=(window.__wrpRefs||[])[n];if(!e||!e.isConnected)return null;
e.scrollIntoView({block:'center',inline:'center',behavior:'instant'});
var r=e.getBoundingClientRect();
if((r.width<2||r.height<2)&&e.labels&&e.labels.length)r=e.labels[0].getBoundingClientRect();
if(r.width<1||r.height<1)return {x:-1,y:-1,hit:false,top:'nothing: it has no size'};
var x=Math.max(0,Math.min(innerWidth-1,r.left+r.width/2)),y=Math.max(0,Math.min(innerHeight-1,r.top+r.height/2));
var t=document.elementFromPoint(x,y),hit=!!t&&(t===e||e.contains(t)||t.contains(e)||!!(e.labels&&[].some.call(e.labels,function(l){return l.contains(t)})));
var d=t?t.localName+(t.id?'#'+t.id:'')+(typeof t.className==='string'&&t.className?'.'+t.className.trim().split(/\s+/).slice(0,2).join('.'):''):'';
return {x:x,y:y,hit:hit,top:d}})(%d)`

// mcpFindJS: the element that best matches the text %s: a link, button or
// other thing to use, its text the same, then starting with it, then with
// it inside; else the element around the first text that has it. Its ref.
const mcpFindJS = `(function(q){q=q.toLowerCase().replace(/\s+/g,' ').trim();if(!q)return 0;
var sel='a[href],button,input[type=submit],input[type=button],input[type=reset],input[type=checkbox],input[type=radio],summary,label,select,[role=button],[role=link],[role=tab],[role=menuitem],[role=option],[role=checkbox],[role=radio],[role=switch],[onclick],[tabindex]';
function all(root,s,o){root.querySelectorAll(s).forEach(function(e){o.push(e)});root.querySelectorAll('*').forEach(function(e){if(e.shadowRoot)all(e.shadowRoot,s,o)});return o}
function lab(e){return (e.innerText||e.value||e.getAttribute('aria-label')||e.title||'').replace(/\s+/g,' ').trim().toLowerCase()}
function shown(e){var r=e.getBoundingClientRect();return r.width>0&&r.height>0&&getComputedStyle(e).visibility==='visible'}
var best=null,score=1e18;
all(document,sel,[]).forEach(function(e){var t=lab(e);if(!t)return;
 var s=t===q?0:t.indexOf(q)===0?1:t.indexOf(q)>0?2:-1;if(s<0||!shown(e))return;
 s=s*1e9+t.length;if(s<score){score=s;best=e}});
if(!best){var w=document.createTreeWalker(document.body,NodeFilter.SHOW_TEXT),n;
 while(n=w.nextNode()){if(n.data.toLowerCase().replace(/\s+/g,' ').indexOf(q)>=0&&n.parentElement&&shown(n.parentElement)){best=n.parentElement;break}}}
if(!best)return 0;
var refs=window.__wrpRefs||(window.__wrpRefs=[null]);refs.push(best);return refs.length-1})(%s)`

// point: where ref, text or x,y (screenshot px) is on the screen, CSS px
func (t *mcpT) point(r *mcpRes, a map[string]any) (float64, float64, error) {
	ref := int(argNum(a, "ref", 0))
	if s := argStr(a, "text"); ref == 0 && s != "" {
		q, _ := json.Marshal(s)
		if err := t.wrp(5*time.Second, fmt.Sprintf(mcpFindJS, q), &ref); err != nil {
			return 0, 0, err
		}
		if ref == 0 {
			return 0, 0, fmt.Errorf("no element on the page shows %q", s)
		}
	}
	if ref > 0 {
		var p *struct {
			X, Y float64
			Hit  bool
			Top  string
		}
		if err := t.wrp(5*time.Second, fmt.Sprintf(mcpPointJS, ref), &p); err != nil {
			return 0, 0, err
		}
		if p == nil {
			return 0, 0, fmt.Errorf("ref %d is not on the page any more: read again", ref)
		}
		if p.X < 0 {
			return 0, 0, fmt.Errorf("ref %d cannot be clicked: %s", ref, p.Top)
		}
		if !p.Hit {
			r.add("Note: %s covers ref %d; the click went to it.", p.Top, ref)
		}
		return p.X, p.Y, nil
	}
	if argHas(a, "x") && argHas(a, "y") {
		return argNum(a, "x", 0) * mcpScale, argNum(a, "y", 0) * mcpScale, nil
	}
	return 0, 0, errors.New("give ref, text, or x and y")
}

func mcpButton(s string) input.MouseButton {
	switch s {
	case "right":
		return input.MouseButtonRight
	case "middle":
		return input.MouseButtonMiddle
	}
	return input.MouseButtonLeft
}

func (t *mcpT) click(a map[string]any) *mcpRes {
	r := &mcpRes{}
	x, y, err := t.point(r, a)
	if err != nil {
		return mcpFail("click: %v", err)
	}
	btn := mcpButton(argStr(a, "button"))
	n := 1
	if argBool(a, "double", false) {
		n = 2
	}
	step := af(func(ctx context.Context) error {
		if err := runIn(ctx, chromedp.MouseEvent(chromedp.MouseMoved, x, y)); err != nil {
			return err
		}
		for c := 1; c <= n; c++ {
			time.Sleep(40 * time.Millisecond)
			if err := runIn(ctx, chromedp.MouseClickXY(x, y, chromedp.ButtonType(btn), chromedp.ClickCount(c))); err != nil {
				return err
			}
		}
		return nil
	})
	if err := t.act(r, step); err != nil {
		return mcpFail("click: %v", err)
	}
	return t.look(r, a, "screenshot")
}

func (t *mcpT) hover(a map[string]any) *mcpRes {
	r := &mcpRes{}
	x, y, err := t.point(r, a)
	if err != nil {
		return mcpFail("hover: %v", err)
	}
	if err := t.run(vncActTO, chromedp.MouseEvent(chromedp.MouseMoved, x, y)); err != nil {
		return mcpFail("hover: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	return t.look(r, a, "screenshot")
}

// mcpScrollJS: %s top or bottom, then where the page is: [y, height, viewport]
const mcpScrollJS = `(function(d){var s=document.scrollingElement||document.documentElement;
if(d==='top')scrollTo({top:0,behavior:'instant'});if(d==='bottom')scrollTo({top:s.scrollHeight,behavior:'instant'});
return [Math.round(scrollY),s.scrollHeight,innerHeight]})(%q)`

func (t *mcpT) scroll(a map[string]any) *mcpRes {
	r := &mcpRes{}
	dir := argStr(a, "direction")
	if dir == "" {
		dir = "down"
	}
	if ref := int(argNum(a, "ref", 0)); ref > 0 {
		var b any
		if err := t.wrp(5*time.Second, fmt.Sprintf(mcpBoxJS, ref), &b); err != nil || b == nil {
			return mcpFail("scroll: ref %d is not on the page any more: read again", ref)
		}
		dir = "none"
	}
	switch dir {
	case "up", "down", "left", "right":
		x, y := float64(mcpW)/2, float64(mcpH)/2
		if argHas(a, "x") && argHas(a, "y") {
			x, y = argNum(a, "x", 0)*mcpScale, argNum(a, "y", 0)*mcpScale
		}
		var vp []float64
		t.wrp(5*time.Second, `[innerWidth, innerHeight]`, &vp)
		if len(vp) == 2 && !argHas(a, "x") {
			x, y = vp[0]/2, vp[1]/2
		}
		amt := argNum(a, "amount", 0)
		if amt <= 0 {
			amt = float64(mcpH) * 0.8
			if len(vp) == 2 {
				amt = vp[1] * 0.8
				if dir == "left" || dir == "right" {
					amt = vp[0] * 0.8
				}
			}
		}
		dx, dy := 0.0, 0.0
		switch dir {
		case "up":
			dy = -amt
		case "down":
			dy = amt
		case "left":
			dx = -amt
		case "right":
			dx = amt
		}
		err := t.run(vncActTO, af(func(ctx context.Context) error {
			if err := runIn(ctx, chromedp.MouseEvent(chromedp.MouseMoved, x, y)); err != nil {
				return err
			}
			return runIn(ctx, wheel(x, y, dx, dy, 0))
		}))
		if err != nil {
			return mcpFail("scroll: %v", err)
		}
		time.Sleep(250 * time.Millisecond) // a smooth scroll ends
	case "top", "bottom", "none":
	default:
		return mcpFail("scroll: direction is up, down, left, right, top or bottom")
	}
	var pos []int
	if err := t.wrp(5*time.Second, fmt.Sprintf(mcpScrollJS, dir), &pos); err == nil && len(pos) == 3 {
		where := ""
		switch {
		case pos[0] == 0:
			where = " (the top)"
		case pos[0]+pos[2] >= pos[1]-2:
			where = " (the bottom)"
		}
		r.add("Scrolled: y %d of %d, viewport %d%s.", pos[0], pos[1], pos[2], where)
	}
	t.run(10*time.Second, waitForRender())
	return t.look(r, a, "screenshot")
}

// ---- keyboard ----

var mcpKeyNames = map[string]string{
	"enter": kb.Enter, "return": kb.Enter, "tab": kb.Tab, "escape": kb.Escape, "esc": kb.Escape,
	"backspace": kb.Backspace, "delete": kb.Delete, "del": kb.Delete, "space": " ", "insert": kb.Insert,
	"arrowup": kb.ArrowUp, "up": kb.ArrowUp, "arrowdown": kb.ArrowDown, "down": kb.ArrowDown,
	"arrowleft": kb.ArrowLeft, "left": kb.ArrowLeft, "arrowright": kb.ArrowRight, "right": kb.ArrowRight,
	"home": kb.Home, "end": kb.End, "pageup": kb.PageUp, "pagedown": kb.PageDown,
	"f1": kb.F1, "f2": kb.F2, "f3": kb.F3, "f4": kb.F4, "f5": kb.F5, "f6": kb.F6,
	"f7": kb.F7, "f8": kb.F8, "f9": kb.F9, "f10": kb.F10, "f11": kb.F11, "f12": kb.F12,
}

var mcpMods = map[string]chromedp.Modifier{
	"ctrl": chromedp.ModifierCtrl, "control": chromedp.ModifierCtrl, "alt": chromedp.ModifierAlt, "option": chromedp.ModifierAlt,
	"shift": chromedp.ModifierShift, "meta": chromedp.ModifierMeta, "cmd": chromedp.ModifierMeta, "command": chromedp.ModifierMeta,
	"win": chromedp.ModifierMeta, "super": chromedp.ModifierMeta,
}

// mcpKey presses one key with modifiers. With Ctrl, Alt or Meta the key
// types nothing. On macOS the editing keys (Cmd+A, Cmd+C...) are menu
// commands, not keys: they go as commands.
func mcpKey(k string, mods chromedp.Modifier) act {
	return af(func(ctx context.Context) error {
		r, _ := utf8.DecodeRuneInString(k)
		var ed string
		if runtime.GOOS == "darwin" && mods&(chromedp.ModifierCtrl|chromedp.ModifierMeta) != 0 {
			ed = map[rune]string{'a': "selectAll", 'c': "copy", 'x': "cut", 'v': "paste", 'z': "undo"}[unicode.ToLower(r)]
			if ed == "undo" && mods&chromedp.ModifierShift != 0 {
				ed = "redo"
			}
		}
		for _, p := range kb.Encode(r) {
			p.Modifiers |= int64(mods)
			if mods&^chromedp.ModifierShift != 0 {
				if p.Type == kb.KeyChar {
					continue
				}
				if p.Type == kb.KeyDown {
					p.Type = kb.KeyRawDown
					p.Text, p.UnmodifiedText = "", ""
					if ed != "" {
						p.Commands = []string{ed}
					}
				}
			}
			if _, err := chromedp.Call(ctx, input.DispatchKeyEvent, *p); err != nil {
				return err
			}
		}
		return nil
	})
}

// mcpKeys: "ctrl+a Tab Enter" as key presses
func mcpKeys(spec string) ([]act, error) {
	var acts []act
	for _, tok := range strings.Fields(spec) {
		parts := strings.Split(tok, "+")
		if len(parts) > 1 && parts[len(parts)-1] == "" { // ctrl++
			parts = append(parts[:len(parts)-2], "+")
		}
		var mods chromedp.Modifier
		for _, m := range parts[:len(parts)-1] {
			v, ok := mcpMods[strings.ToLower(m)]
			if !ok {
				return nil, fmt.Errorf("no modifier %q: ctrl, alt, shift or meta", m)
			}
			mods |= v
		}
		k := parts[len(parts)-1]
		if v, ok := mcpKeyNames[strings.ToLower(k)]; ok {
			k = v
		} else if utf8.RuneCountInString(k) != 1 {
			return nil, fmt.Errorf("no key %q", k)
		}
		acts = append(acts, mcpKey(k, mods))
	}
	if len(acts) == 0 {
		return nil, errors.New("no keys")
	}
	return acts, nil
}

func (t *mcpT) key(a map[string]any) *mcpRes {
	acts, err := mcpKeys(argStr(a, "keys"))
	if err != nil {
		return mcpFail("key: %v", err)
	}
	n := max(1, min(100, int(argNum(a, "repeat", 1))))
	r := &mcpRes{}
	step := af(func(ctx context.Context) error {
		for range n {
			for _, k := range acts {
				if err := runIn(ctx, k); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err := t.act(r, step); err != nil {
		return mcpFail("key: %v", err)
	}
	return t.look(r, a, "screenshot")
}

// mcpClearJS: select all of what has the keyboard, for the next key to
// replace it
const mcpClearJS = `(function(){var e=document.activeElement;while(e&&e.shadowRoot&&e.shadowRoot.activeElement)e=e.shadowRoot.activeElement;
if(e&&/^(INPUT|TEXTAREA)$/.test(e.tagName)&&typeof e.select==='function')e.select();else document.execCommand('selectAll');return true})()`

func (t *mcpT) typeText(a map[string]any) *mcpRes {
	s := argStr(a, "text")
	r := &mcpRes{}
	if argHas(a, "ref") || argHas(a, "x") {
		x, y, err := t.point(r, a)
		if err != nil {
			return mcpFail("type: %v", err)
		}
		if err := t.run(vncActTO, chromedp.MouseEvent(chromedp.MouseMoved, x, y), chromedp.MouseClickXY(x, y)); err != nil {
			return mcpFail("type: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if argBool(a, "clear", false) {
		var ok bool
		if err := t.wrp(5*time.Second, mcpClearJS, &ok); err != nil {
			return mcpFail("type: clear: %v", err)
		}
		if err := t.run(vncActTO, chromedp.KeyEvent(kb.Backspace)); err != nil {
			return mcpFail("type: clear: %v", err)
		}
	}
	if s != "" {
		if err := t.run(10*time.Second+time.Duration(len(s))*20*time.Millisecond, chromedp.KeyEvent(s)); err != nil {
			return mcpFail("type: %v", err)
		}
	}
	if argBool(a, "submit", false) {
		if err := t.act(r, chromedp.KeyEvent(kb.Enter)); err != nil {
			return mcpFail("type: submit: %v", err)
		}
	}
	return t.look(r, a, "screenshot")
}

// ---- forms ----

// mcpSelectJS: choose option %s in the select ref %d: by value, by its
// text, by part of its text. The page hears input and change, as from a
// person.
const mcpSelectJS = `(function(v,n){var e=(window.__wrpRefs||[])[n];
if(!e||!e.isConnected)return 'ref '+n+' is not on the page any more: read again';
if(e.localName!=='select')return 'ref '+n+' is a '+e.localName+', not a select: click it, then click the option';
var os=[].slice.call(e.options),l=v.toLowerCase().trim();
var o=os.find(function(o){return o.value===v})||os.find(function(o){return o.text.trim().toLowerCase()===l})||os.find(function(o){return o.text.toLowerCase().indexOf(l)>=0});
if(!o)return 'no option '+JSON.stringify(v)+'; the options: '+os.map(function(o){return o.text.trim()}).join(' | ');
e.focus();e.value=o.value;o.selected=true;
e.dispatchEvent(new Event('input',{bubbles:true}));e.dispatchEvent(new Event('change',{bubbles:true}));
return 'selected: '+o.text.trim()})(%s,%d)`

func (t *mcpT) selectOpt(a map[string]any) *mcpRes {
	ref := int(argNum(a, "ref", 0))
	if ref <= 0 {
		return mcpFail("select: no ref")
	}
	q, _ := json.Marshal(argStr(a, "option"))
	r := &mcpRes{}
	var msg string
	step := af(func(ctx context.Context) error {
		return wrpEval(ctx, fmt.Sprintf(mcpSelectJS, q, ref), &msg)
	})
	if err := t.act(r, step); err != nil {
		return mcpFail("select: %v", err)
	}
	if !strings.HasPrefix(msg, "selected: ") {
		return mcpFail("select: %s", msg)
	}
	r.add("%s", strings.ToUpper(msg[:1])+msg[1:])
	return t.look(r, a, "screenshot")
}

// upload puts files in the file input ref
func (t *mcpT) upload(a map[string]any) *mcpRes {
	ref := int(argNum(a, "ref", 0))
	if ref <= 0 {
		return mcpFail("upload: no ref")
	}
	var files []string
	if l, ok := a["files"].([]any); ok {
		for _, f := range l {
			if s, ok := f.(string); ok {
				files = append(files, s)
			}
		}
	}
	if len(files) == 0 {
		return mcpFail("upload: no files")
	}
	for i, f := range files {
		p, err := filepath.Abs(f)
		if err == nil {
			_, err = os.Stat(p)
		}
		if err != nil {
			return mcpFail("upload: %v", err)
		}
		files[i] = p
	}
	err := t.run(20*time.Second, af(func(ctx context.Context) error {
		tree, err := frameTree(ctx)
		if err != nil {
			return err
		}
		w, err := chromedp.Call(ctx, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{FrameID: tree.Frame.ID, WorldName: selWorld})
		if err != nil {
			return err
		}
		e, err := chromedp.Call(ctx, cdpruntime.Evaluate, cdpruntime.EvaluateParams{
			Expression: fmt.Sprintf(`(window.__wrpRefs||[])[%d]`, ref), ContextID: w.ExecutionContextID})
		if err != nil {
			return err
		}
		if e.ExceptionDetails != nil {
			return &chromedp.ExceptionError{ExceptionDetails: e.ExceptionDetails}
		}
		v := e.Result
		if v == nil || v.ObjectID == "" || v.Subtype != "node" {
			return fmt.Errorf("ref %d is not on the page any more: read again", ref)
		}
		_, err = chromedp.Call(ctx, dom.SetFileInputFiles, dom.SetFileInputFilesParams{Files: files, ObjectID: v.ObjectID})
		return err
	}))
	if err != nil {
		return mcpFail("upload: %v", err)
	}
	r := &mcpRes{}
	r.add("Files in ref %d: %s", ref, strings.Join(files, ", "))
	return t.look(r, a, "screenshot")
}

// ---- waits ----

// mcpWaitJS: whether text %s, selector %s or address part %s is there
const mcpWaitJS = `(function(t,s,u){
if(t&&!(document.body&&document.body.innerText.toLowerCase().indexOf(t.toLowerCase())>=0))return false;
if(s&&!document.querySelector(s))return false;
if(u&&location.href.indexOf(u)<0)return false;
return true})(%s,%s,%s)`

func (t *mcpT) wait(a map[string]any) *mcpRes {
	txt, sel, u := argStr(a, "text"), argStr(a, "selector"), argStr(a, "url")
	to := time.Duration(argNum(a, "timeout-ms", 10000)) * time.Millisecond
	to = max(100*time.Millisecond, min(to, 5*time.Minute))
	r := &mcpRes{}
	if txt == "" && sel == "" && u == "" {
		select {
		case <-time.After(to):
		case <-t.cctx.Done():
		}
		t.run(10*time.Second, waitForRender())
		return t.look(r, a, "screenshot")
	}
	jt, _ := json.Marshal(txt)
	js, _ := json.Marshal(sel)
	ju, _ := json.Marshal(u)
	gone := argBool(a, "gone", false)
	q := fmt.Sprintf(mcpWaitJS, jt, js, ju)
	st := time.Now()
	met := false
	for time.Since(st) < to && t.cctx.Err() == nil {
		var ok bool
		err := t.wrp(5*time.Second, q, &ok)
		if err == nil && ok != gone {
			met = true
			break
		}
		time.Sleep(250 * time.Millisecond)
		t.tab = brCtx()
	}
	if met {
		r.add("Met after %vms.", time.Since(st).Milliseconds())
		t.run(10*time.Second, waitForRender())
	} else {
		r.add("Not met in %v.", to)
		r.isErr = true
	}
	return t.look(r, a, "screenshot")
}
