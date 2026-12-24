package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"text/template"

	"github.com/chromedp/chromedp"
)

func TestParseMouse(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []mouseEv
	}{
		{"d100,200", []mouseEv{{'d', 100, 200}}},
		{"d100,200m150,220u150,220", []mouseEv{{'d', 100, 200}, {'m', 150, 220}, {'u', 150, 220}}},
		{"m-5,70000", []mouseEv{{'m', -5, 70000}}},
		{"", nil},
		{"x1,2", nil},
		{"d1", nil},
		{"d1,2,3", nil},
		{"d1,2 u3,4", nil},
		{"d,", nil},
		{strings.Repeat("m1,2", mouseMax+1), nil},
	} {
		got, err := parseMouse(c.in)
		if (err != nil) != (c.want == nil) {
			t.Errorf("parseMouse(%q): error %v", c.in, err)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("parseMouse(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	if got, err := parseMouse(strings.Repeat("m1,2", mouseMax)); err != nil || len(got) != mouseMax {
		t.Errorf("parseMouse of %d events: %d events, error %v", mouseMax, len(got), err)
	}
}

// With no such picture the client hears that the page is new: it then
// asks for WRP's picture again. Events that WRP can't read are an error.
func TestMouseServerNoPicture(t *testing.T) {
	rr := httptest.NewRecorder()
	imgServerMap(rr, httptest.NewRequest("GET", "/img/nosuch.gif?m=d10,20", nil))
	if got, want := rr.Body.String(), "focus none\npage new\n"; rr.Code != 200 || got != want {
		t.Errorf("no such picture: %d %q, want 200 %q", rr.Code, got, want)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "text/plain" {
		t.Errorf("no such picture: Content-Type %q", ct)
	}
	rr = httptest.NewRecorder()
	imgServerMap(rr, httptest.NewRequest("GET", "/img/nosuch.gif?m=q1,2", nil))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("bad events: %d, want %d", rr.Code, http.StatusBadRequest)
	}
}

const mouseTestPage = `<html><body style="margin:0">
<div id=b style="position:absolute;left:100px;top:40px;width:80px;height:80px;background:#000"></div>
<script>
var ev = [], d = null, moves = 0, b = document.getElementById('b');
function note(s) { ev.push(s); document.title = ev.join(' '); }
onmousedown = e => {
	note('d' + e.clientX + ',' + e.clientY);
	if (e.target === b) d = {x: e.clientX - b.offsetLeft, y: e.clientY - b.offsetTop};
	e.preventDefault();
};
onmousemove = e => {
	if (!e.buttons) return;
	moves++;
	if (d) { b.style.left = (e.clientX - d.x) + 'px'; b.style.top = (e.clientY - d.y) + 'px'; }
};
onmouseup = e => { note('u' + e.clientX + ',' + e.clientY + ' box ' + b.offsetLeft + ',' + b.offsetTop + ' moves ' + (moves > 3)); d = null; };
</script></body></html>`

// A drag on the page's picture: the page gets the press, the moves in
// steps and the release, and a box that follows the pointer is where the
// drag ended. A button that stays down goes up when WRP makes a new
// picture.
//
// WRP_BROWSER_TEST=1 go test -run TestMouseDrag -v .
func TestMouseDrag(t *testing.T) {
	if os.Getenv("WRP_BROWSER_TEST") == "" {
		t.Skip("set WRP_BROWSER_TEST=1 to run, needs a browser")
	}
	var mux http.ServeMux
	site := httptest.NewServer(&mux)
	defer site.Close()
	mux.HandleFunc("/drag", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, mouseTestPage)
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

	form := func() string {
		v := url.Values{"url": {site.URL + "/drag"}, "w": {"640"}, "h": {"400"},
			"m": {"ismap"}, "t": {"gif"}, "c": {"2"}, "sl": {"1"}}
		r := httptest.NewRequest("POST", "/", strings.NewReader(v.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		pageServer(rr, r)
		return rr.Body.String()
	}
	pic := func(page string) string {
		if !strings.Contains(page, `NAME="lv" VALUE="2"`) {
			t.Fatalf("the form does not say that WRP takes mouse events (lv 2):\n%s", page)
		}
		p := regexp.MustCompile(`/img/[A-Za-z0-9]+\.gif`).FindString(page)
		if p == "" {
			t.Fatalf("no picture in the page:\n%s", page)
		}
		return p
	}
	mouse := func(p, ev string) string {
		rr := httptest.NewRecorder()
		imgServerMap(rr, httptest.NewRequest("GET", p+"?m="+ev, nil))
		return rr.Body.String()
	}
	title := func() string {
		browserMu.Lock()
		defer browserMu.Unlock()
		var s string
		if err := chromedp.Do(brCtx(), evalInto(`document.title`, &s)); err != nil {
			t.Fatalf("the page's title: %v", err)
		}
		return s
	}
	held := func() bool {
		browserMu.Lock()
		defer browserMu.Unlock()
		return mouseHeld.on
	}

	// the picture is as high as the page: 150 px. The box is at 100, 40.
	p := pic(form())
	if got, want := mouse(p, "d140,80"), "focus none\n"; got != want {
		t.Errorf("press: got %q, want %q", got, want)
	}
	if !held() {
		t.Error("after the press WRP holds no button")
	}
	mouse(p, "m200,100")
	mouse(p, "m300,130u340,140")
	if held() {
		t.Error("after the release WRP still holds the button")
	}
	if got, want := title(), "d140,80 u340,140 box 300,100 moves true"; got != want {
		t.Errorf("the page got %q, want %q", got, want)
	}

	// a whole drag in one request, as a display that tells no moves sends it
	if mouse(p, "d340,140u140,80"); held() {
		t.Error("after a drag in one request WRP still holds the button")
	}
	if got, want := title(), "d140,80 u340,140 box 300,100 moves true d340,140 u140,80 box 100,40 moves true"; got != want {
		t.Errorf("the page got %q, want %q", got, want)
	}

	// the pointer does not leave the picture: a release below it is at its last row
	mouse(p, "d140,80u140,500")
	if got := title(); !strings.HasSuffix(got, " d140,80 u140,149 box 100,109 moves true") {
		t.Errorf("a release below the picture: the page got %q", got)
	}
	mouse(p, "d140,149u140,80")

	// moves and a release with no button down do nothing
	mouse(p, "m10,10u20,20")
	if got := title(); strings.Count(got, " u") != 4 {
		t.Errorf("a release with no button down went to the page: %q", got)
	}

	// the button is down, and WRP makes a new picture: it goes up
	mouse(p, "d140,80")
	p2 := pic(form())
	if held() {
		t.Error("a new picture, and WRP still holds the button")
	}
	if got, want := mouse(p, "m150,90"), "focus none\npage new\n"; got != want {
		t.Errorf("events for the old picture: got %q, want %q", got, want)
	}
	if got, want := mouse(p2, "d140,80u140,80"), "focus none\n"; got != want {
		t.Errorf("events for the new picture: got %q, want %q", got, want)
	}
}
