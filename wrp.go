//
// WRP - Web Rendering Proxy
//
// Copyright (c) 2013-2025 Antoni Sawicki
//

package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	_ "github.com/breml/rootcerts"
	"github.com/chromedp/chromedp"
)

const version = "4.16.0"

var (
	addr        = flag.String("l", ":8080", "Listen address:port, default :8080")
	headless    = winFlag("h", "Browser window: true (headless), false (shown) or minimized (in the Dock), give it as -h=minimized")
	defType     = flag.String("t", "gip", "Image type: gip|png|gif|jpg")
	wrpMode     = flag.String("m", "ismap", "WRP Mode: ismap|html")
	defImgSize  = flag.Int64("is", 200, "html mode default image size")
	defJpgQual  = flag.Int64("q", 75, "Jpeg image quality, default 75%") // TODO: this should be form dropdown when jpeg is selected as image type
	fgeom       = flag.String("g", "1152x600x216", "Geometry: width x height x colors, height can be 0 for unlimited")
	defDither   = flag.String("d", bwPics, "Dither of 2 color GIFs: all, pics (only photos: text stays sharp), none")
	htmFnam     = flag.String("ui", "wrp.html", "HTML template file for the UI")
	delay       = flag.Duration("s", 5*time.Second, "Timeout for waiting for the page to render before screenshot")
	userAgent   = flag.String("ua", "", "user agent (empty=browser's own without Headless, jnrbsn=fetch from API, or your own)")
	browserPath = flag.String("b", "", "browser executable path (e.g., /Applications/Brave Browser.app/Contents/MacOS/Brave Browser)")
	searchEng   = flag.String("se", "https://duckduckgo.com/search?q=", "Search engine string")
	userDataDir = flag.String("profile", "", "Chrome user data dir for persistent cookies/sessions")
	bgColor     = flag.String("bgcolor", "#F0F0F0", "Background color for WRP UI")
	vncAddr     = flag.String("vnc", "", "Enable interactive VNC server on address:port, eg :5900")
	vncFPS      = flag.Int("vncfps", 25, "VNC max frames per second, 0 for unlimited")
	vncPage     = flag.String("vncpage", "about:blank", "VNC start page, also used by home button and new tabs")
	sixAddr     = flag.String("sixel", "", "Enable the sixel telnet server on address:port, eg :2323: the live browser on a sixel terminal (VT340, xterm -ti vt340 ...)")
	sixColors   = flag.String("sixelc", "auto", "Colors of the sixel terminals: auto (as many as the terminal has), 2, 16 or 216")
	archaicRel  = flag.String("archaic", "https://api.github.com/repos/tenox7/archaic/releases/latest", "Archaic's GitHub release (API address), for Archaic's updates and downloads; empty turns them off")
	mcpMode     = flag.String("mcp", "", "MCP server for AI agents (Claude Code...): stdio (on stdin/stdout, no http server unless -l is given) or http (at /mcp on -l)")
	mcpGeom     = flag.String("mcpg", "1280x800", "MCP browser viewport: width x height (without -vnc)")
	verCheck    = flag.String("vercheck", "https://api.github.com/repos/tenox7/wrp/releases/latest", "WRP's GitHub release (API address): WRP says when a newer WRP is out, and does not update itself; empty turns the check off")
)

var (
	srv      http.Server
	actx     context.Context
	acncl    context.CancelFunc
	wrpCach  wrpCache
	defGeom  geom
	htmlTmpl *template.Template
)

// The browser context is swapped at runtime, by vnc tab switching and by
// ctxErr, while http handlers are running on it. Always go through these.
var (
	ctxMu   sync.RWMutex
	curCtx  context.Context // active tab
	curCncl context.CancelFunc
	curRoot context.Context // owns the browser process, parents all new tabs
)

func brCtx() context.Context {
	ctxMu.RLock()
	defer ctxMu.RUnlock()
	return curCtx
}

func brCncl() context.CancelFunc {
	ctxMu.RLock()
	defer ctxMu.RUnlock()
	return curCncl
}

func brRoot() context.Context {
	ctxMu.RLock()
	defer ctxMu.RUnlock()
	return curRoot
}

func setBrCtx(c context.Context, n context.CancelFunc) {
	ctxMu.Lock()
	curCtx, curCncl = c, n
	ctxMu.Unlock()
}

// A fresh browser process: this context owns it and parents every new tab
func setBrRoot(c context.Context, n context.CancelFunc) {
	ctxMu.Lock()
	curCtx, curCncl, curRoot = c, n, c
	ctxMu.Unlock()
}

// Every http request drives the one shared browser tab, so navigate plus
// capture has to be atomic. Without this, an overlapping request can commit a
// navigation between one request's DOM prep and its OuterHTML read.
var browserMu sync.Mutex

// Cancel the active tab and tear down the browser process. The allocator's
// cancel waits for the process to actually be gone, which matters: a headless
// browser left running keeps the profile directory locked, and the next start
// fails on that lock rather than on whatever went wrong the first time.
func brStop() {
	if c := brCncl(); c != nil {
		c()
	}
	if acncl != nil {
		acncl()
	}
	if brTmpDir != "" {
		os.RemoveAll(brTmpDir)
		brTmpDir = ""
	}
}

// log.Fatal skips deferred calls, so every exit after the browser is up has to
// take it down by hand or leave it orphaned on the profile
func brFatalf(format string, v ...interface{}) {
	brStop()
	log.Fatalf(format, v...)
}

//go:embed *.html
var fs embed.FS

type geom struct {
	w int64
	h int64
	c int64
}

// TODO: there is a major overlap/duplication/triplication
// between the 3 data structs, perhps we could reduce to just one?

// Data for html template
type uiData struct {
	Version    string
	NewVersion string // a newer WRP's version, or ""
	NewPage    string // its release page
	WrpMode    string
	URL        string
	BgColor    string
	NColors    int64
	Colors     string // the C menu's choice: NColors and a letter for Dither
	Dither     string
	JQual      int64
	Width      int64
	Height     int64
	Zoom       float64
	ImgType    string
	ImgURL     string
	ImgSize    string
	ImgWidth   int
	ImgHeight  int
	MaxSize    int64
	MapURL     string
	PageHeight string
	TeXT       string
	Slices     bool
	Focus      string    // what has the keyboard on the page: text, password, none (keys.go)
	Archaic    bool      // the client is Archaic: no ad for it
	Live       bool      // WRP tells what changes on this page (live.go): the form says so, with lv
	Zooms      []float64 // the menus of the live page (livejs.go)
	ColorVals  []string
}

// Parameters for HTML print function
type uiParams struct {
	bgColor    string
	pageHeight string
	imgSize    string
	imgURL     string
	mapURL     string
	imgWidth   int
	imgHeight  int
	text       string
	focus      string // focusInfo.Kind, or "" for none
}

// WRP Request
type wrpReq struct {
	url     string
	width   int64
	height  int64
	zoom    float64
	nColors int64
	dither  string // what is dithered: the letter in c= (colorChoice)
	jQual   int64
	mouseX  int64
	mouseY  int64
	keys    string
	buttons string
	imgType string
	wrpMode string
	maxSize int64
	proxy   bool
	slices  bool // sl=1: the whole page in one picture, sent in slices (imgServerMap)
	js      bool // js=1: from the live page (livejs.go)
	w       http.ResponseWriter
	r       *http.Request
}

func (rq *wrpReq) baseTag() string {
	if rq.r.Method != "CONNECT" {
		return ""
	}
	if addr := rq.r.Context().Value(http.LocalAddrContextKey); addr != nil {
		return fmt.Sprintf(`<BASE HREF="http://%v/">`, addr)
	}
	return ""
}

// navURL is what the url box asks for: a URL starting with http:// or
// https://, in any case and with spaces around it from a paste, or else a
// search for the words. One letter is left as it is, as before.
func navURL(u string) string {
	u = strings.TrimSpace(u)
	if lower := strings.ToLower(u); strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return u
	}
	if len(u) > 1 {
		return *searchEng + url.QueryEscape(u)
	}
	return u
}

func (rq *wrpReq) parseForm() {
	rq.r.ParseForm()
	rq.wrpMode = rq.r.FormValue("m")
	if rq.wrpMode == "" {
		rq.wrpMode = *wrpMode
	}
	rq.url = navURL(rq.r.FormValue("url"))
	// TODO: implement atoiOrZero
	rq.width, _ = strconv.ParseInt(rq.r.FormValue("w"), 10, 64)
	rq.height, _ = strconv.ParseInt(rq.r.FormValue("h"), 10, 64)
	if rq.width < 10 && rq.height < 10 {
		rq.width = defGeom.w
		rq.height = defGeom.h
	}
	rq.zoom, _ = strconv.ParseFloat(rq.r.FormValue("z"), 64)
	if rq.zoom < 0.1 {
		rq.zoom = defZoom
	}
	rq.imgType = rq.r.FormValue("t")
	switch rq.imgType {
	case "gip", "png", "gif", "jpg":
	default:
		rq.imgType = *defType
	}
	rq.nColors, rq.dither = colorChoice(rq.r.FormValue("c"), rq.r.FormValue("d"))
	rq.jQual, _ = strconv.ParseInt(rq.r.FormValue("q"), 10, 64)
	if rq.jQual < 1 || rq.jQual > 100 {
		rq.jQual = *defJpgQual
	}
	rq.keys = rq.r.FormValue("k")
	rq.buttons = rq.r.FormValue("Fn")
	rq.slices = rq.r.FormValue("sl") == "1"
	rq.js = rq.slices && rq.r.FormValue("js") == "1" && !vncOn()
	rq.maxSize, _ = strconv.ParseInt(rq.r.FormValue("s"), 10, 64)
	if rq.maxSize == 0 {
		rq.maxSize = *defImgSize
	}
	log.Printf("%s WrpReq from UI Form: %+v\n", rq.r.RemoteAddr, rq.logged())
	sessSaveUI(rq)
}

func (rq *wrpReq) printUI(p uiParams) {
	rq.w.Header().Set("Cache-Control", "max-age=0")
	rq.w.Header().Set("Expires", "-1")
	rq.w.Header().Set("Pragma", "no-cache")
	rq.w.Header().Set("Content-Type", "text/html")
	if p.bgColor == "" {
		p.bgColor = *bgColor
	}
	newVer, newPage := verNewer()
	data := uiData{
		Version:    version,
		NewVersion: newVer,
		NewPage:    newPage,
		WrpMode:    rq.wrpMode,
		URL:        rq.url,
		BgColor:    p.bgColor,
		Width:      rq.width,
		Height:     rq.height,
		NColors:    rq.nColors,
		Colors:     colorVal(rq.nColors, rq.dither),
		Dither:     rq.dither,
		JQual:      rq.jQual,
		Zoom:       rq.zoom,
		MaxSize:    rq.maxSize,
		ImgType:    rq.imgType,
		ImgSize:    p.imgSize,
		ImgWidth:   p.imgWidth,
		ImgHeight:  p.imgHeight,
		ImgURL:     p.imgURL,
		MapURL:     p.mapURL,
		PageHeight: p.pageHeight,
		TeXT:       p.text,
		Slices:     rq.slices,
		Focus:      p.focus,
		Archaic:    strings.HasPrefix(rq.r.UserAgent(), "Archaic/"),
		Live:       rq.slices && !vncOn(),
	}
	if data.Focus == "" {
		data.Focus = "none"
	}
	if rq.js {
		livePrintPage(rq.w, data, liveBaseOf(rq.r))
		return
	}
	err := htmlTmpl.Execute(rq.w, data)
	if err != nil {
		fmt.Fprintf(rq.w, "Error: %v", err)
	}
}

func proxyServer(w http.ResponseWriter, r *http.Request) {
	var purl string
	switch {
	case r.Method == "CONNECT":
		purl = "https://" + r.Host
	case r.URL.Scheme == "":
		purl = "http://" + r.Host + r.URL.RequestURI()
	default:
		purl = r.URL.String()
	}
	log.Printf("%s Proxy Request for %s\n", r.RemoteAddr, purl)
	rq := wrpReq{
		r:       r,
		w:       w,
		url:     purl,
		width:   defGeom.w,
		height:  defGeom.h,
		nColors: defGeom.c,
		dither:  *defDither,
		zoom:    1.0,
		imgType: *defType,
		wrpMode: *wrpMode,
		maxSize: *defImgSize,
		jQual:   *defJpgQual,
		proxy:   true,
	}
	browserMu.Lock()
	defer browserMu.Unlock()
	currentURL, _ := chromedp.Run(brCtx(), chromedp.Location())
	currentURL = strings.Replace(currentURL, "https://", "http://", 1)
	if currentURL != strings.Replace(rq.url, "https://", "http://", 1) {
		if dl := rq.navigate(); dl != nil {
			writeDownload(w, dl)
			return
		}
	}
	rq.url = strings.Replace(rq.url, "https://", "http://", 1)
	if r.Method == "CONNECT" {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
	}
	if rq.wrpMode == "html" {
		rq.captureMarkdown()
		return
	}
	rq.captureScreenshot()
}

func isProxyRequest(r *http.Request) bool {
	return r.URL.IsAbs() || r.Method == "CONNECT"
}

func pageServer(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %s %s [%+v]\n", r.RemoteAddr, r.Method, r.URL, r.Host)
	if isProxyRequest(r) {
		proxyServer(w, r)
		return
	}
	log.Printf("%s Page Request for %s [%+v]\n", r.RemoteAddr, r.URL.Path, r.URL.RawQuery)
	if livePick(r) {
		liveFrames(w, r)
		return
	}
	rq := wrpReq{
		r: r,
		w: w,
	}
	rq.parseForm()
	if len(rq.url) < 4 {
		rq.url = sessLastURL() // prefill the form, do not navigate
		rq.printUI(uiParams{})
		return
	}
	browserMu.Lock()
	defer browserMu.Unlock()
	if rq.js && liveBaseOf(r) != "" {
		rq.liveTurn()
	}
	if dl := rq.navigate(); dl != nil {
		http.Redirect(w, r, liveBaseOf(r)+cacheDownload(dl), http.StatusFound)
		return
	}
	if rq.wrpMode == "html" {
		rq.captureMarkdown()
		return
	}
	rq.captureScreenshot()
}

func pacServer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
	fmt.Fprintf(w, `function FindProxyForURL(url, host) {
	if (isPlainHostName(host) ||
		host == "localhost" ||
		isInNet(host, "127.0.0.0", "255.0.0.0") ||
		isInNet(host, "10.0.0.0", "255.0.0.0") ||
		isInNet(host, "172.16.0.0", "255.240.0.0") ||
		isInNet(host, "192.168.0.0", "255.255.0.0") ||
		isInNet(host, "169.254.0.0", "255.255.0.0"))
		return "DIRECT";
	return "PROXY %s";
}
`, r.Host)
}

func haltServer(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s Shutdown Request for %s\n", r.RemoteAddr, r.URL.Path)
	w.Header().Set("Content-Type", "text/plain")
	fmt.Fprintf(w, "Shutting down WRP...\n")
	w.(http.Flusher).Flush()
	time.Sleep(time.Second * 2)
	sessFlush()
	brStop()
	srv.Shutdown(context.Background())
	os.Exit(1)
}

func wrpTemplate(t string) string {
	var tmpl []byte
	fh, err := os.Open(t)
	if err != nil {
		goto builtin
	}
	defer fh.Close()

	tmpl, err = io.ReadAll(fh)
	if err != nil {
		goto builtin
	}
	log.Printf("Got HTML UI template from %v file, size %v \n", t, len(tmpl))
	return string(tmpl)

builtin:
	fhs, err := fs.Open("wrp.html")
	if err != nil {
		brFatalf("%v", err)
	}
	defer fhs.Close()

	tmpl, err = io.ReadAll(fhs)
	if err != nil {
		brFatalf("%v", err)
	}
	log.Printf("Got HTML UI template from embed\n")
	return string(tmpl)
}

func main() {
	var err error
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	flag.Parse()
	sessCmdLine()
	log.Printf("Web Rendering Proxy Version %s (%v)\n", version, runtime.GOARCH)
	log.Printf("Using embedded ca-certs from github.com/breml/rootcerts")
	log.Printf("Args: %q", os.Args)
	if *verCheck != "" {
		go verChecker()
	}
	if len(os.Getenv("PORT")) > 0 {
		*addr = ":" + os.Getenv(("PORT"))
	}
	log.Printf("Default mode: %v", *wrpMode)
	n, err := fmt.Sscanf(*fgeom, "%dx%dx%d", &defGeom.w, &defGeom.h, &defGeom.c)
	if err != nil || n != 3 {
		log.Fatalf("Unable to parse -g geometry flag / %s", err)
	}
	if err := mcpInit(); err != nil {
		log.Fatal(err)
	}
	if *mcpMode != "stdio" || sessSet["l"] {
		printMyIPs(*addr)
	}
	sessLoad()
	if bwMode(*defDither, "") == "" {
		log.Fatalf("Unable to parse -d dither flag %q: all, pics or none", *defDither)
	}

	if err := chromedpStart(); err != nil {
		brFatalf("Unable to start the browser: %v", err)
	}
	defer brStop()
	setupDownloads()
	selPopupInstall(brCtx())
	tabDialogs(brCtx())
	if vncOn() {
		vncStart()
	} else {
		sessRestoreURL()
	}
	go sessSaver()

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		log.Printf("Interrupt - shutting down.")
		os.RemoveAll(dlDir)
		sessFlush()
		brStop()
		srv.Shutdown(context.Background())
		os.Exit(1)
	}()

	wrpCach.imgs = make(map[string]cachedImg)
	wrpCach.maps = make(map[string]cachedMap)

	http.HandleFunc("/", pageServer)
	http.HandleFunc("/live", liveFrames)
	http.HandleFunc("/map/", mapServer)
	http.HandleFunc("/keys", keysServer)
	http.HandleFunc("/img/", imgServerMap)
	http.HandleFunc(imgZpfx, imgServerTxt)
	http.HandleFunc("/proxy.pac", pacServer)
	http.HandleFunc("/shutdown/", haltServer)
	http.HandleFunc("/dl/", dlServer)
	http.HandleFunc("/archaic-update", archaicServer)
	http.HandleFunc("/archaic-test", picTestServer)
	http.HandleFunc("/archaic-download", archaicDownload)
	http.HandleFunc("/archaic-download/", archaicDownload)
	http.HandleFunc("/favicon.ico", http.NotFound)
	if *mcpMode == "http" {
		http.HandleFunc("/mcp", mcpServer)
		log.Printf("MCP server at /mcp")
	}

	log.Printf("Default Img Type: %v, Geometry: %+v", *defType, defGeom)

	htmlTmpl, err = template.New("wrp.html").Parse(wrpTemplate(*htmFnam))
	if err != nil {
		brFatalf("%v", err)
	}

	srv.Addr = *addr
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if liveProxied(r) { // liveproxy.go
			liveProxyServe(w, r, http.DefaultServeMux)
			return
		}
		if r.Method == "CONNECT" {
			pageServer(w, r)
			return
		}
		http.DefaultServeMux.ServeHTTP(w, r)
	})
	if *mcpMode == "stdio" {
		if sessSet["l"] {
			go func() {
				log.Print("Starting WRP http server")
				if err := srv.ListenAndServe(); err != http.ErrServerClosed {
					log.Printf("http server: %v", err)
				}
			}()
		}
		log.Print("MCP server on stdin and stdout")
		mcpStdio()
		log.Print("MCP: stdin closed, shutting down")
		os.RemoveAll(dlDir)
		sessFlush()
		brStop()
		return
	}
	log.Print("Starting WRP http server")
	err = srv.ListenAndServe()
	if err != nil {
		brFatalf("%v", err)
	}
}
