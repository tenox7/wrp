package main

// The live page (livejs.go) with WRP as the browser's HTTP proxy. The
// browser's own address box, bookmarks, Back and Forward work.
//
// The browser asks for http://site/page. WRP opens that page in its own
// browser, and answers with the frames: their title is the page's, their
// address is the page's. When the page is at another address in the end (a
// redirect), the browser is sent there first.
//
// The frames, the tiles and the questions are under http://site/.wrp/: the
// scripts of all frames must come from one server. WRP takes that part off
// (liveProxyStrip), and the rest is the same as without the proxy. All
// other addresses are the site's, also /img/ and /live.
//
// A click that opens another page: pg asks for its address (f=at), and
// loads that address in the whole window. WRP's browser is there already.
//
// Back and Forward. The browser takes the frames from its cache, and pg
// asks for a picture with their number (sq=). When that is not the number
// of the frames that WRP saw last, the user went back or forward: WRP's
// browser goes there too, through its own history when it can.
//
// Reload: the browser says Pragma: no-cache, and WRP loads the page again.
//
// https: old browsers can't do it with WRP. Every address is http here, and
// WRP's browser goes to https when the site wants it. For an https address
// that the user typed (CONNECT) WRP gets only the site's name: the answer is
// a page that goes to http://site/.

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
)

const liveBase = "/.wrp"

type liveBaseKey struct{}

// liveBaseOf: what the addresses of WRP's own things begin with, in the
// answer to r
func liveBaseOf(r *http.Request) string {
	s, _ := r.Context().Value(liveBaseKey{}).(string)
	return s
}

// liveProxied: WRP is the proxy of a browser that can show the live page
func liveProxied(r *http.Request) bool {
	return isProxyRequest(r) && !vncOn() && *wrpMode == "ismap" && liveUA(r.UserAgent())
}

// liveProxyServe answers a proxy request of such a browser. next: WRP
// without the proxy
func liveProxyServe(w http.ResponseWriter, r *http.Request, next http.Handler) {
	p, own := strings.CutPrefix(r.URL.Path, liveBase+"/")
	base := liveBase
	if a := r.Context().Value(http.LocalAddrContextKey); a != nil && r.Method != "CONNECT" && r.URL.Host == fmt.Sprint(a) {
		p, own, base = strings.TrimPrefix(r.URL.Path, "/"), true, "" // WRP's own page
	}
	switch {
	case r.Method == "CONNECT":
		log.Printf("%s Proxy Request for https://%s: sent to http\n", r.RemoteAddr, r.Host)
		h, _, _ := strings.Cut(r.Host, ":")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintf(w, "<HTML><HEAD><META HTTP-EQUIV=\"Refresh\" CONTENT=\"0; URL=http://%s/\"></HEAD>"+
			"<BODY>Use <A HREF=\"http://%s/\">http://%s/</A></BODY></HTML>\n", html.EscapeString(h), html.EscapeString(h), html.EscapeString(h))
	case own:
		r2 := r.Clone(context.WithValue(r.Context(), liveBaseKey{}, base))
		r2.URL.Scheme, r2.URL.Host, r2.URL.User = "", "", nil
		r2.URL.Path, r2.URL.RawPath = "/"+p, ""
		r2.RequestURI = r2.URL.RequestURI()
		next.ServeHTTP(w, r2)
	case r.URL.Path == liveBase || r.URL.Path == "/favicon.ico" || r.Method != "GET":
		http.NotFound(w, r)
	default:
		liveProxyPage(w, r)
	}
}

// httpURL: u as the old browser knows it
func httpURL(u string) string {
	if s, ok := strings.CutPrefix(u, "https://"); ok {
		return "http://" + s
	}
	return u
}

// samePage: a and b are one page's address: http or https, any #anchor,
// any way to write its characters
func samePage(a, b string) bool {
	k := func(s string) string {
		u, err := url.Parse(httpURL(s))
		if err != nil {
			return s
		}
		q, err := url.QueryUnescape(u.RawQuery)
		if err != nil {
			q = u.RawQuery
		}
		if u.Path == "" {
			u.Path = "/"
		}
		h := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(u.Host), ":80"), ":443")
		return u.Scheme + "://" + h + u.Path + "?" + q
	}
	return k(a) == k(b)
}

// livePx: the frames that WRP saw last, and where it sent the browser last
var livePx struct {
	sync.Mutex
	seq  int64
	last int64 // the last number given
	to   string
	at   time.Time
}

// liveSeq: a number for new frames. It is not the same after WRP's restart
func liveSeq() int64 {
	livePx.Lock()
	defer livePx.Unlock()
	livePx.last = max(livePx.last+1, time.Now().Unix())
	livePx.seq = livePx.last
	return livePx.seq
}

// noteWriter takes what navigate says about an error
type noteWriter struct {
	bytes.Buffer
	h http.Header
}

func (n *noteWriter) Header() http.Header { return n.h }
func (n *noteWriter) WriteHeader(int)     {}

func tabURL() string {
	u, _ := chromedp.Run(brCtx(), chromedp.Location())
	return u
}

// liveProxyPage opens the page and answers with the frames
func liveProxyPage(w http.ResponseWriter, r *http.Request) {
	purl := r.URL.String()
	reload := strings.Contains(strings.ToLower(r.Header.Get("Pragma")), "no-cache")
	log.Printf("%s Live Proxy Request for %s, reload %v\n", r.RemoteAddr, purl, reload)
	browserMu.Lock()
	defer browserMu.Unlock()
	same := samePage(tabURL(), purl)
	if !same || reload {
		rq := wrpReq{r: r, w: &noteWriter{h: http.Header{}}, url: purl, width: defGeom.w, height: defGeom.h, zoom: 1, wrpMode: *wrpMode, proxy: true}
		if same {
			rq.buttons = "Re"
		}
		// the user went away: the next page must not wait for this one
		stop := context.AfterFunc(r.Context(), func() {
			log.Printf("%s Live Proxy: the browser left, stop\n", r.RemoteAddr)
			chromedp.Do(brCtx(), chromedp.Stop())
		})
		dl := rq.navigate()
		stop()
		if r.Context().Err() != nil {
			return
		}
		if dl != nil {
			writeDownload(w, dl)
			return
		}
	}
	loc := tabURL()
	if !strings.HasPrefix(loc, "http") { // Chrome's page for an error
		loc = purl
	}
	if !samePage(loc, purl) {
		to := httpURL(loc)
		livePx.Lock()
		again := livePx.to == to && time.Since(livePx.at) < 10*time.Second
		livePx.to, livePx.at = to, time.Now()
		livePx.Unlock()
		if !again {
			log.Printf("%s Live Proxy: the page is at %s\n", r.RemoteAddr, to)
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
	}
	title, _ := chromedp.Run(brCtx(), chromedp.Title())
	if title = strings.TrimSpace(latin1(title)); title == "" {
		title = httpURL(loc)
	}
	liveHTML(w, "livetop.html", liveUI{uiData: uiData{Version: version, URL: httpURL(loc)}, Base: liveBase, Proxy: true, Seq: liveSeq(), Title: title})
}

// liveTurn: pg asks for a picture. The frames are not those that WRP saw
// last: the user went back or forward
func (rq *wrpReq) liveTurn() {
	seq, _ := strconv.ParseInt(rq.r.FormValue("sq"), 10, 64)
	livePx.Lock()
	same := livePx.seq == seq
	livePx.seq = seq
	livePx.Unlock()
	if same || samePage(tabURL(), rq.url) {
		return
	}
	rq.buttons = ""
	chromedp.Do(brCtx(), af(func(ctx context.Context) error {
		cur, es, err := navHistory(ctx)
		for d, b := range map[int64]string{-1: "Bk", 1: "Fw"} {
			if i := cur + d; err == nil && i >= 0 && i < int64(len(es)) && samePage(es[i].URL, rq.url) {
				rq.buttons = b
			}
		}
		return err
	}))
	log.Printf("%s Live Proxy: back or forward (%q) to %s\n", rq.r.RemoteAddr, rq.buttons, rq.url)
}

// liveWhere (f=at): the address of the page that a click opened, as a script
// for the frame po
func liveWhere(w http.ResponseWriter, r *http.Request) {
	browserMu.Lock()
	chromedp.Do(brCtx(), waitForRender())
	u := httpURL(tabURL())
	browserMu.Unlock()
	log.Printf("%s Live Proxy: the page is at %s now\n", r.RemoteAddr, u)
	liveNoCache(w)
	fmt.Fprintf(w, "<HTML><BODY><SCRIPT LANGUAGE=\"JavaScript\">parent.pg.moved(\"%s\")</SCRIPT></BODY></HTML>\n", url.PathEscape(u))
}

func liveNoCache(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Expires", "-1")
	w.Header().Set("Pragma", "no-cache")
}
