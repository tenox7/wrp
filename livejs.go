package main

// The live page: what Archaic does (live updates, a drag, typing straight
// to the page), in an old browser with JavaScript 1.2 and frames: Netscape
// 4, IE 4 and newer. It needs no XMLHttpRequest, which they do not have.
//
//	GET /		in such a browser (liveUA) the frames, in others wrp.html
//	GET /live	the frames, in any browser
//	GET /?live=0	wrp.html, in any browser
//
// With WRP as the browser's HTTP proxy: see liveproxy.go.
//
// The frames (livetop.html):
//
//	tb	the toolbar (livebar.html): a form that loads pg
//	pg	the page (livepg.html): WRP's picture of the whole page (as with
//		sl=1), in tiles: a table of IMGs. The script loads the tiles
//		that show, and the others when they are scrolled to
//	po	1 pixel: the questions to WRP
//
// Changes. pg loads po with a question of live.go, with js=N. WRP answers
// when something changed, with a script that calls pg's U(): what, the
// version, and the rectangles that changed, with no pixels. pg loads the
// tiles under them again (their address has the version), and asks again
// when they are in: so a slow client gets fewer answers (live.go). The
// answer has the page's height too. When that is new, pg goes on as it is.
// Only when the user comes near the page's end, pg gets its table again
// (pg=, liveAgain), as Netscape 4 can't make a table longer.
//
// The user's hand. A mouse event (mouse.go) or keys (keys.go) go out as
// the address of an Image, with js=1: one at a time, so they stay in
// order. The answer is a GIF, and its size says what Archaic reads as
// text, as a script can't read the body: eventGIF.
//
// Netscape 4 on X11 gives key events only while a text box has the focus.
// So there the toolbar has a box for the keys (Keys), and a click on the
// page puts the focus in it. Letters come as keypress, the other keys only
// as keyup, with their X or Motif keysym. Return and Tab move the focus to
// the next box (k2), which gives it back.
//
// The scripts are JavaScript 1.1 but for the events: no ===, no try, no
// \u in a string (Netscape 4.0 has none of them).

import (
	"bytes"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/gif"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/template"
)

const (
	liveCols   = 4   // the page's tiles: about this many side by side
	liveTileH  = 128 //  and this high, a multiple of liveTile
	liveImgMax = 600 //  and no more than this in all: on a tall page they are higher
)

var liveTmpl = template.Must(template.New("").Funcs(template.FuncMap{"html": html.EscapeString, "esc": url.PathEscape}).
	ParseFS(fs, "livetop.html", "livebar.html", "livepg.html"))

var (
	reMSIE = regexp.MustCompile(`MSIE (\d+)`)
	reMoz4 = regexp.MustCompile(`^Mozilla/4\.`)
)

// liveUA: the browser is an old one that can show the live page. The
// others get wrp.html: older ones can't, newer ones can, with /live.
func liveUA(ua string) bool {
	if strings.Contains(ua, "Opera") {
		return false
	}
	if m := reMSIE.FindStringSubmatch(ua); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n >= 4 && n <= 8
	}
	return reMoz4.MatchString(ua) && !strings.Contains(ua, "compatible")
}

// livePick: the request asks for WRP's first page, and gets the frames
func livePick(r *http.Request) bool {
	return !vncOn() && *wrpMode == "ismap" && r.Method == "GET" && r.URL.Path == "/" && r.URL.RawQuery == "" && liveUA(r.UserAgent())
}

type liveUI struct {
	uiData
	TileW, TileH, NX, NY int
	Ver                  uint32 // the page's version (live.go)
	Base                 string // what the addresses begin with, Proxy, Seq, Title: liveproxy.go
	Proxy                bool
	Seq                  int64
	Title                string
}

func liveHTML(w http.ResponseWriter, name string, d any) {
	w.Header().Set("Content-Type", "text/html")
	if name == "livepg.html" {
		w.Header().Set("Cache-Control", "max-age=0")
		w.Header().Set("Expires", "-1")
		w.Header().Set("Pragma", "no-cache")
	}
	if err := liveTmpl.ExecuteTemplate(w, name, d); err != nil {
		log.Printf("%s: %v", name, err)
	}
}

// liveTiles: the tiles' size for a picture of w x h pixels, and how many
// there are side by side and one under the other
func liveTiles(w, h int) (tw, th, nx, ny int) {
	up := func(a, b int) int { return (a + b - 1) / b }
	tw = max(1, up(up(w, liveCols), liveTile)) * liveTile
	nx = up(w, tw)
	for th = liveTileH; nx*up(h, th) > liveImgMax; th += liveTile {
	}
	return tw, th, nx, up(h, th)
}

func livePrintPage(w http.ResponseWriter, d uiData, base string) {
	u := liveUI{uiData: d, Ver: 1, Base: base, Proxy: base != ""}
	if f, ok := wrpCach.getFull(d.ImgURL); ok && f.live != nil {
		f.live.px.RLock()
		u.Ver = f.live.ver
		f.live.px.RUnlock()
	}
	u.TileW, u.TileH, u.NX, u.NY = liveTiles(d.ImgWidth, d.ImgHeight)
	liveHTML(w, "livepg.html", u)
}

// liveAgain: pg's page for a picture that it has, as high as the kept page
// is now. The browser takes no new picture.
func liveAgain(w http.ResponseWriter, r *http.Request) {
	f, ok := wrpCach.getFull(r.URL.Path)
	m := strings.TrimSuffix(strings.Replace(r.URL.Path, "/img/", "/map/", 1), ".gif") + ".map"
	rq, ok2 := wrpCach.getMap(m)
	if !ok || !ok2 || f.live == nil {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<HTML><BODY onLoad=\"parent.tb.go('St')\"></BODY></HTML>\n")
		return
	}
	lp := f.live
	lp.px.RLock()
	c, addr := lp.conv, lp.addr
	lp.px.RUnlock()
	log.Printf("%s The live page again: %s, %dx%d\n", r.RemoteAddr, r.URL.Path, c.w, c.h)
	rq.r, rq.w = r, w
	if addr != "" {
		rq.url = addr
	}
	rq.printUI(uiParams{imgURL: r.URL.Path, mapURL: m, imgWidth: c.w, imgHeight: c.h, focus: r.URL.Query().Get("pg")})
}

// liveFrames serves /live and the frames in it (f=)
func liveFrames(w http.ResponseWriter, r *http.Request) {
	if vncOn() {
		http.Error(w, "No live page with -vnc or -sixel", http.StatusNotFound)
		return
	}
	switch r.FormValue("f") {
	case "tb":
		base := liveBaseOf(r)
		liveHTML(w, "livebar.html", liveUI{Base: base, Proxy: base != "", uiData: uiData{Version: version, URL: sessLastURL(), BgColor: *bgColor, Zoom: defZoom,
			Zooms:     []float64{0.7, 0.8, 0.9, 1, 1.1, 1.2, 1.3},
			ColorVals: []string{"216n", "216d", "256d", "256n", "128d", "128n", "16d", "16n", "2p", "2d", "2n"},
			Colors:    colorVal(colorChoice(strconv.FormatInt(defGeom.c, 10), ""))}})
	case "pg", "po":
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, "<HTML><BODY BGCOLOR=\"%s\"></BODY></HTML>\n", *bgColor)
	case "dl": // the file that a click on the page started
		liveDl.Lock()
		p := liveDl.path
		liveDl.Unlock()
		if p == "" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, liveBaseOf(r)+p, http.StatusFound)
	case "at": // where the page is now (liveproxy.go)
		liveWhere(w, r)
	case "b": // a tile that is not loaded yet
		w.Header().Set("Content-Type", "image/gif")
		w.Write(dotGIF(1, 1))
	default:
		log.Printf("%s Live page for %q\n", r.RemoteAddr, r.UserAgent())
		liveHTML(w, "livetop.html", liveUI{uiData: uiData{Version: version}, Title: "WRP " + version + " live"})
	}
}

var liveDl struct {
	sync.Mutex
	path string
}

func dotGIF(w, h int) []byte {
	var b bytes.Buffer
	gif.Encode(&b, image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.White, color.Black}), nil)
	return b.Bytes()
}

// eventGIF answers keys and mouse events of the live page. The GIF's width
// is 1, or 2 when a text box has the keyboard on the page. Its height is 1,
// 2 when the page is a new one (keysAnswer's "page new"), or 3 when the
// event started a download: it is at /live?f=dl.
func eventGIF(w http.ResponseWriter, f focusInfo, newPage bool, dl *dlFile) {
	x, y := 1, 1
	if f.Kind != "none" {
		x = 2
	}
	if newPage {
		y = 2
	}
	if dl != nil {
		p := cacheDownload(dl)
		liveDl.Lock()
		liveDl.path = p
		liveDl.Unlock()
		y = 3
	}
	w.Header().Set("Content-Type", "image/gif")
	w.Write(dotGIF(x, y))
}

func liveScriptWrite(w http.ResponseWriter, n string, body []byte, lp *livePage) {
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Expires", "-1")
	w.Header().Set("Pragma", "no-cache")
	h, addr := 0, ""
	if lp != nil {
		lp.px.RLock()
		h, addr = lp.conv.h, lp.addr
		lp.px.RUnlock()
	}
	s := liveScript(n, body, h, addr)
	w.Header().Set("Content-Length", strconv.Itoa(len(s)))
	w.Write([]byte(s))
}

// liveScript: the answer body (live.go) to the question js=n, as a script
// for the frame po. h and addr: the kept page's height and address now
func liveScript(n string, body []byte, h int, addr string) string {
	k, _ := strconv.Atoi(n)
	be := func(b []byte) (v int) {
		for _, c := range b {
			v = v<<8 | int(c)
		}
		return v
	}
	b := body[len(liveMagic):]
	var rs []string
	for p := b[7:]; len(p) >= 14; p = p[14+be(p[11:14]):] {
		rs = append(rs, fmt.Sprintf("%d,%d,%d,%d", be(p[:2]), be(p[2:6]), be(p[6:8]), be(p[8:10])))
	}
	return fmt.Sprintf("<HTML><BODY><SCRIPT LANGUAGE=\"JavaScript\">parent.pg.U(%d,\"%c\",%d,\"%s\",%d,\"%s\")</SCRIPT></BODY></HTML>\n",
		k, b[0], be(b[1:5]), strings.Join(rs, ","), h, url.PathEscape(addr))
}

// cutCols: columns x up to x+w of a paletted picture, or nil
func cutCols(i image.Image, x, w string) image.Image {
	p, ok := i.(*image.Paletted)
	xa, _ := strconv.Atoi(x)
	n, _ := strconv.Atoi(w)
	if !ok || xa < 0 || n <= 0 || xa >= p.Rect.Dx() {
		return nil
	}
	return liveCopy(p, image.Rect(xa, p.Rect.Min.Y, min(xa+n, p.Rect.Dx()), p.Rect.Max.Y))
}
