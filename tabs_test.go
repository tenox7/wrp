package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

const tabsTestFirst = `<!DOCTYPE html><html><head><title>first</title>
<style>body{margin:0} a,button{position:absolute;left:20px;font-size:20px} #pad{height:1200px}</style></head>
<body><div id="pad"></div>
<a style="top:20px" href="/pop" target="_blank">a link to a new tab</a>
<button style="top:80px" onclick="alert('hello')">an alert</button>
<button style="top:140px" onclick="document.title='clicked '+(window.n=(window.n||0)+1)">count</button>
<button style="top:200px" onclick="window.open('/pop')">window.open</button>
<button style="top:260px" onclick="if(confirm('sure?'))document.title='yes';else document.title='no'">confirm</button>
<a style="top:320px" href="/file" target="_blank">a download in a new tab</a>
</body></html>`

const tabsTestPop = `<!DOCTYPE html><html><head><title>pop</title>
<style>body{margin:0} a,button{position:absolute;left:20px;font-size:20px} #pad{height:700px}</style></head>
<body><div id="pad"></div>
<button style="top:20px" onclick="window.close()">close</button>
<a style="top:80px" href="/second">a link in the tab</a>
</body></html>`

// The tabs that pages open, their dialogs, and a click on a hidden page,
// with a client that gets pictures (tabs.go, scrollToClick).
//
// WRP_BROWSER_TEST=1 go test -run TestTabs -v .
func TestTabs(t *testing.T) {
	if os.Getenv("WRP_BROWSER_TEST") == "" {
		t.Skip("set WRP_BROWSER_TEST=1 to run, needs a browser")
	}
	var mux http.ServeMux
	site := httptest.NewServer(&mux)
	defer site.Close()
	mux.HandleFunc("/first", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tabsTestFirst) })
	mux.HandleFunc("/pop", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tabsTestPop) })
	mux.HandleFunc("/file", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="file.bin"`)
		fmt.Fprint(w, "the file")
	})
	mux.HandleFunc("/second", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!DOCTYPE html><html><head><title>second</title></head><body>second</body></html>`)
	})

	oldTmpl := htmlTmpl
	defer func() { htmlTmpl = oldTmpl }()
	var err error
	if htmlTmpl, err = template.New("wrp.html").Parse(wrpTemplate("wrp.html")); err != nil {
		t.Fatal(err)
	}
	defGeom = geom{w: 640, h: 400, c: 2}
	*headless = winHeadless
	*vncAddr = ""
	if err := chromedpStart(); err != nil {
		t.Fatalf("start browser: %v", err)
	}
	defer brStop()
	defer func() { tabsBehind, tabsLeft = nil, map[target.ID]bool{} }()
	setupDownloads()
	tabDialogs(brCtx())

	vals := func() url.Values {
		return url.Values{"w": {"640"}, "h": {"400"}, "m": {"ismap"}, "t": {"gif"}, "c": {"2"}, "sl": {"1"}}
	}
	// each request has to end: a page that waits (a dialog, a hidden tab)
	// held WRP for ever
	within := func(what string, f func() string) string {
		c := make(chan string, 1)
		go func() { c <- f() }()
		select {
		case s := <-c:
			return s
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no answer in 30 s", what)
			return ""
		}
	}
	post := func(what string, v url.Values) string {
		return within(what, func() string {
			r := httptest.NewRequest("POST", "/", strings.NewReader(v.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rr := httptest.NewRecorder()
			pageServer(rr, r)
			return rr.Body.String()
		})
	}
	open := func(u string) string {
		v := vals()
		v.Set("url", u)
		return post("page "+u, v)
	}
	button := func(page, fn string) string {
		v := vals()
		v.Set("url", regexp.MustCompile(`NAME="url" VALUE="([^"]*)"`).FindStringSubmatch(page)[1])
		v.Set("Fn", fn)
		return post("button "+fn, v)
	}
	click := func(page string, x, y int) string {
		m := regexp.MustCompile(`/map/[A-Za-z0-9]+\.map`).FindString(page)
		if m == "" {
			t.Fatalf("no map in the page:\n%s", page)
		}
		return within(fmt.Sprintf("click %d,%d", x, y), func() string {
			rr := httptest.NewRecorder()
			mapServer(rr, httptest.NewRequest("GET", fmt.Sprintf("%s?%d,%d", m, x, y), nil))
			return rr.Body.String()
		})
	}
	eval := func(js string) string {
		browserMu.Lock()
		defer browserMu.Unlock()
		var s string
		if err := chromedp.Do(brCtx(), evalInto(js, &s)); err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return s
	}
	want := func(what, page, title string, behind int) {
		t.Helper()
		if got := eval(`document.title`); got != title {
			t.Errorf("%s: the page is %q, want %q", what, got, title)
		}
		if len(tabsBehind) != behind {
			t.Errorf("%s: %d tabs behind WRP's tab, want %d", what, len(tabsBehind), behind)
		}
		if strings.Contains(page, "Context error") {
			t.Errorf("%s: the page has an error:\n%.300s", what, page)
		}
		if got := eval(`document.visibilityState`); got != "visible" {
			t.Errorf("%s: WRP's tab is %s", what, got)
		}
	}

	p := open(site.URL + "/first")
	want("the first page", p, "first", 0)

	// a link to a new tab: WRP shows that tab. Bk goes back in it, then
	// closes it.
	p = click(p, 60, 32)
	want("a link to a new tab", p, "pop", 1)
	p = click(p, 60, 92)
	want("a link in the tab", p, "second", 1)
	p = button(p, "Bk")
	want("Bk in the tab", p, "pop", 1)
	p = button(p, "Bk")
	want("Bk with no page before", p, "first", 0)
	p = click(p, 60, 152)
	want("a click after the tab closed", p, "clicked 1", 0)

	// window.open, and the page closes its tab
	p = click(p, 60, 212)
	want("window.open", p, "pop", 1)
	p = click(p, 60, 32)
	want("the page closed its tab", p, "clicked 1", 0)

	// the tab closes with no action of the client: an action for its
	// picture is not done in the tab behind it
	pop := click(p, 60, 212)
	want("window.open again", pop, "pop", 1)
	eval(`setTimeout(function(){window.close()},0),''`)
	for i := 0; i < 50 && !func() bool {
		browserMu.Lock()
		defer browserMu.Unlock()
		return tabGone(brCtx())
	}(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	p = click(pop, 60, 152) // "count" is there in the first page
	want("a click for the picture of a tab that closed", p, "clicked 1", 0)

	// a download in a new tab comes, and WRP stays in its tab
	m := regexp.MustCompile(`/map/[A-Za-z0-9]+\.map`).FindString(p)
	loc := within("a download in a new tab", func() string {
		rr := httptest.NewRecorder()
		mapServer(rr, httptest.NewRequest("GET", m+"?60,332", nil))
		return rr.Header().Get("Location")
	})
	dlCache.Lock()
	f := dlCache.files[strings.TrimPrefix(loc, "/dl/")]
	dlCache.Unlock()
	if f.name != "file.bin" || string(f.data) != "the file" {
		t.Errorf("a download in a new tab: the answer goes to %q, the file is %q with %q", loc, f.name, f.data)
	}
	p = button(p, "St")
	want("after a download in a new tab", p, "clicked 1", 0)

	// dialogs: an alert is accepted, a question is refused
	p = click(p, 60, 92)
	want("an alert", p, "clicked 1", 0)
	p = click(p, 60, 272)
	want("a question", p, "no", 0)

	// a hidden page draws no frames: a click on it does not wait for one.
	// Another tab in front of WRP's tab, not from its page, hides it.
	browserMu.Lock()
	err = vncRun(brCtx(), vncTabTO, af(func(cx context.Context) error {
		_, err := chromedp.CallBrowser(cx, target.CreateTarget, target.CreateTargetParams{URL: "about:blank"})
		return err
	}))
	browserMu.Unlock()
	if err != nil {
		t.Fatalf("a tab in front: %v", err)
	}
	if got := eval(`document.visibilityState`); got != "hidden" {
		t.Logf("WRP's tab is %s behind another tab: the click is no test of a hidden page", got)
	}
	st := time.Now()
	click(p, 60, 152)
	if got := eval(`document.title`); got != "clicked 2" {
		t.Errorf("a click on a hidden page: the page is %q, want %q", got, "clicked 2")
	}
	if d := time.Since(st); d > 10*time.Second {
		t.Errorf("a click on a hidden page took %v", d.Round(time.Millisecond))
	}
	if len(tabsBehind) != 0 {
		t.Errorf("a tab that no page opened: %d tabs behind WRP's tab, want 0", len(tabsBehind))
	}
}
