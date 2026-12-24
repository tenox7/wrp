package main

// -idle: a page that no one looks at. WRP's tab stays on the last page, and
// Chrome keeps running it (scripts, animations, ads), for as long as WRP
// runs. With -idle 5m, the tab goes to about:blank when no request came for
// 5 minutes. The browser stays up, so the next page opens as fast as before.
//
// The client may still have the page's picture. When it then clicks on it,
// or sends keys or a button, WRP goes back to the page first (idleWake).
//
// Not with -vnc and -mcp: there the tab has other users than HTTP requests.

import (
	"context"
	"flag"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/chromedp/cdproto/page"
)

var idleTime = flag.Duration("idle", 0, "Leave the page for about:blank after this long without a request, so that it uses no CPU, eg 5m, 0 never")

func idleOn() bool {
	return *idleTime > 0 && !vncOn() && !mcpOn()
}

// idleTimer calls do when no request has run for d
type idleTimer struct {
	mu  sync.Mutex
	d   time.Duration
	do  func()
	n   int // requests that run now
	seq int // counts requests: a timer that fired late is out of date
	t   *time.Timer
}

func (i *idleTimer) begin() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.n++
	i.seq++
	if i.t != nil {
		i.t.Stop()
	}
}

func (i *idleTimer) end() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.n--
	if i.n > 0 {
		return
	}
	seq := i.seq
	i.t = time.AfterFunc(i.d, func() {
		// a request that has the browser ends first. One that came since
		// has made this timer out of date.
		browserMu.Lock()
		defer browserMu.Unlock()
		i.mu.Lock()
		old := i.n > 0 || i.seq != seq
		i.mu.Unlock()
		if !old {
			i.do()
		}
	})
}

// idleHandler counts the requests of h
func idleHandler(h http.Handler) http.Handler {
	if !idleOn() {
		return h
	}
	i := &idleTimer{d: *idleTime, do: idleLeave}
	i.begin() // the page of the last session (sessRestoreURL) has no request
	i.end()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.begin()
		defer i.end()
		h.ServeHTTP(w, r)
	})
}

// idleTab: the tab that idleLeave sent to about:blank, nil if none.
// browserMu guards it.
var idleTab context.Context

// idleLeave sends WRP's tab to about:blank. The caller has browserMu.
func idleLeave() {
	ctx := brCtx()
	if ctx == nil || tabGone(ctx) {
		return
	}
	left := false
	wrpCach.stopLive() // the page of the kept picture goes
	err := vncRun(ctx, vncTabTO, af(func(ctx context.Context) error {
		cur, entries, err := navHistory(ctx)
		if err != nil {
			return err
		}
		if cur < 0 || cur >= int64(len(entries)) || !sessURL(entries[cur].URL) {
			return nil // no page to leave
		}
		left = true
		return runIn(ctx, vncNav("about:blank"))
	}))
	if err != nil {
		log.Printf("Idle: the page was not left: %v", err)
		return
	}
	if left {
		idleTab = ctx
		log.Printf("Idle: no request for %v, the page was left", *idleTime)
	}
}

// idleWake goes back to the page that idleLeave left, for an action on it.
// The caller has browserMu.
func idleWake() {
	if idleTab == nil {
		return
	}
	ctx := idleTab
	idleTab = nil
	if ctx != brCtx() || tabGone(ctx) {
		return
	}
	log.Printf("Idle: back to the page")
	if err := vncRun(ctx, 20*time.Second, navigateBack(), waitForRender()); err != nil {
		log.Printf("Idle: back to the page: %v", err)
	}
}

// idleSkip: the history entry to go to instead of entry i, on the way back
// (d < 0). about:blank from idleLeave is no page that the user was on.
func idleSkip(entries []*page.NavigationEntry, i, d int64) int64 {
	if !idleOn() || d >= 0 {
		return i
	}
	for i > 0 && i < int64(len(entries)) && entries[i].URL == "about:blank" {
		i += d
	}
	return i
}
