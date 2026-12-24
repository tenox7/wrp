package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"text/template"
	"time"

	"github.com/chromedp/cdproto/page"
)

func TestIdleTimer(t *testing.T) {
	var calls atomic.Int32
	i := &idleTimer{d: 100 * time.Millisecond, do: func() { calls.Add(1) }}
	want := func(what string, n int32) {
		t.Helper()
		if got := calls.Load(); got != n {
			t.Fatalf("%s: %d calls, want %d", what, got, n)
		}
	}
	i.begin()
	i.begin() // two requests at once
	i.end()
	time.Sleep(300 * time.Millisecond)
	want("a request still runs", 0)
	i.end()
	time.Sleep(300 * time.Millisecond)
	want("no request", 1)
	time.Sleep(300 * time.Millisecond)
	want("still no request", 1)

	// the timer fires while a request has the browser, and another request
	// comes before the browser is free: the timer is out of date
	i.begin()
	i.end()
	browserMu.Lock()
	time.Sleep(300 * time.Millisecond)
	i.begin()
	browserMu.Unlock()
	time.Sleep(100 * time.Millisecond)
	want("a request came in time", 1)
	i.end()
	time.Sleep(300 * time.Millisecond)
	want("after that request", 2)
}

func TestIdleSkip(t *testing.T) {
	old := *idleTime
	defer func() { *idleTime = old }()
	h := []*page.NavigationEntry{{URL: "about:blank"}, {URL: "http://a/"}, {URL: "about:blank"}, {URL: "http://b/"}}
	for _, c := range []struct {
		idle       time.Duration
		i, d, want int64
	}{
		{time.Minute, 2, -1, 1},   // back from b: a, not the blank page between
		{time.Minute, 0, -1, 0},   // the tab's first page is blank: as before
		{time.Minute, -1, -1, -1}, // nothing to go to
		{time.Minute, 2, 1, 2},    // forward: as before
		{0, 2, -1, 2},             // no -idle: as before
	} {
		*idleTime = c.idle
		if got := idleSkip(h, c.i, c.d); got != c.want {
			t.Errorf("idle %v, entry %d, d %d: got %d, want %d", c.idle, c.i, c.d, got, c.want)
		}
	}
}

// A page that never stops working is left after -idle, and the client can go
// on with the picture that it has.
//
// WRP_BROWSER_TEST=1 go test -run TestIdlePage -v .
func TestIdlePage(t *testing.T) {
	if os.Getenv("WRP_BROWSER_TEST") == "" {
		t.Skip("set WRP_BROWSER_TEST=1 to run, needs a browser")
	}
	var ticks atomic.Int32
	var mux http.ServeMux
	site := httptest.NewServer(&mux)
	defer site.Close()
	mux.HandleFunc("/tick", func(w http.ResponseWriter, r *http.Request) { ticks.Add(1) })
	mux.HandleFunc("/busy", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>busy</title></head><body style="margin:0">
<a style="position:absolute;top:20px;left:20px;font-size:20px" href="/next">a link to the next page</a>
<script>setInterval(function(){fetch('/tick')},100)</script></body></html>`)
	})
	mux.HandleFunc("/next", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>next</title></head><body>next</body></html>`)
	})

	oldTmpl, oldIdle := htmlTmpl, *idleTime
	defer func() { htmlTmpl, *idleTime = oldTmpl, oldIdle }()
	var err error
	if htmlTmpl, err = template.New("wrp.html").Parse(wrpTemplate("wrp.html")); err != nil {
		t.Fatal(err)
	}
	defGeom = geom{w: 640, h: 400, c: 2}
	*headless = winHeadless
	*vncAddr = ""
	*idleTime = 2 * time.Second
	if err := chromedpStart(); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	defer brStop()
	defer func() {
		time.Sleep(*idleTime + time.Second) // the last timer fires here, not in another test
		browserMu.Lock()
		idleTab = nil
		browserMu.Unlock()
	}()
	setupDownloads()

	h := idleHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/map/") {
			mapServer(w, r)
			return
		}
		pageServer(w, r)
	}))
	get := func(u string) string {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("GET", u, nil))
		return rr.Body.String()
	}
	ask := func(u, fn string) string {
		return get("/?" + url.Values{"url": {u}, "Fn": {fn}, "w": {"640"}, "h": {"400"}, "m": {"ismap"}, "t": {"gif"}, "c": {"2"}}.Encode())
	}
	where := func() string {
		t.Helper()
		browserMu.Lock()
		defer browserMu.Unlock()
		var s string
		if err := vncRun(brCtx(), vncActTO, evalInto(`location.href`, &s)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	busy, next := site.URL+"/busy", site.URL+"/next"

	body := ask(busy, "")
	if ticks.Load() == 0 {
		t.Fatal("the page does not work: no ticks")
	}
	time.Sleep(4 * time.Second)
	if got := where(); got != "about:blank" {
		t.Fatalf("after the idle time: at %s", got)
	}
	n := ticks.Load()
	time.Sleep(time.Second)
	if got := ticks.Load(); got != n {
		t.Fatalf("the page still works: %d ticks, then %d", n, got)
	}

	// a click on the picture of the page that was left
	m := regexp.MustCompile(`/map/[A-Za-z0-9]+\.map`).FindString(body)
	if m == "" {
		t.Fatalf("no map in the page:\n%s", body)
	}
	get(m + "?60,30")
	if got := where(); got != next {
		t.Fatalf("after the click: at %s, want %s", got, next)
	}

	// back, from a page that was opened after the idle time
	ask(busy, "")
	time.Sleep(4 * time.Second)
	ask(next, "")
	ask(next, "Bk")
	if got := where(); got != busy {
		t.Fatalf("after Bk: at %s, want %s", got, busy)
	}
}
