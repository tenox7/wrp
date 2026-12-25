package main

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLiveUA(t *testing.T) {
	for ua, want := range map[string]bool{
		"Mozilla/4.08 [en] (X11; U; IRIX 5.3 IP22; Nav)":                    true,
		"Mozilla/4.8 [en] (WinNT; U)":                                       true,
		"Mozilla/4.0 (compatible; MSIE 4.01; Windows NT)":                   true,
		"Mozilla/4.0 (compatible; MSIE 6.0; Windows NT 5.1)":                true,
		"Mozilla/2.0 (compatible; MSIE 3.02; Windows NT)":                   false,
		"Mozilla/3.04 (Win16; I)":                                           false,
		"Mozilla/4.0 (compatible; MSIE 5.0; Windows 98) Opera 5.12  [en]":   false,
		"Mozilla/5.0 (X11; U; IRIX IP32; en-US; rv:1.0) Gecko Netscape/7.0": false,
		"NCSA_Mosaic/2.7b4 (X11;HP-UX A.09.07 9000/715)":                    false,
		"Archaic/0.15": false,
		"":             false,
	} {
		if got := liveUA(ua); got != want {
			t.Errorf("%q: %v", ua, got)
		}
	}
}

// The tiles cover the picture, and there are not too many
func TestLiveTiles(t *testing.T) {
	for _, p := range [][2]int{{1085, 743}, {1085, 83287}, {600, 20}, {10, 10}, {1920, 300000}} {
		tw, th, nx, ny := liveTiles(p[0], p[1])
		if nx*tw < p[0] || (nx-1)*tw >= p[0] || ny*th < p[1] || (ny-1)*th >= p[1] {
			t.Errorf("%v: %dx%d tiles of %dx%d", p, nx, ny, tw, th)
		}
		if tw%liveTile != 0 || th%liveTile != 0 || nx*ny > liveImgMax {
			t.Errorf("%v: %dx%d tiles of %dx%d", p, nx, ny, tw, th)
		}
	}
}

func TestLiveScript(t *testing.T) {
	p := image.NewPaletted(image.Rect(0, 0, 288, 3000), color.Palette{color.Black, color.White})
	b := liveBody(p, []image.Rectangle{image.Rect(32, 64, 96, 96), image.Rect(0, 2048, 288, 2080)}, 70000, 0)
	s := liveScript(`7");alert("`, b, 3000, `http://x/a"b?q=1&r=<2>`)
	if want := `parent.pg.U(0,"u",70000,"32,64,64,32,0,2048,288,32",3000,"http:%2F%2Fx%2Fa%22b%3Fq=1&r=%3C2%3E")`; !strings.Contains(s, want) {
		t.Errorf("%s\nwant %s", s, want)
	}
	if s := liveScript("12", liveHead('n', 5, 0), 0, ""); !strings.Contains(s, `U(12,"n",5,"",0,"")`) {
		t.Error(s)
	}
}

func TestEventGIF(t *testing.T) {
	for _, c := range []struct {
		kind string
		page bool
		w, h int
	}{{"none", false, 1, 1}, {"text", false, 2, 1}, {"none", true, 1, 2}} {
		r := httptest.NewRecorder()
		eventGIF(r, focusInfo{Kind: c.kind}, c.page, nil)
		g, err := gif.DecodeConfig(r.Body)
		if err != nil || g.Width != c.w || g.Height != c.h {
			t.Errorf("%+v: %dx%d, %v", c, g.Width, g.Height, err)
		}
	}
}

// The first page: frames for Netscape 4, wrp.html with ?live=0
func TestLivePick(t *testing.T) {
	ns := "Mozilla/4.08 [en] (X11; U; IRIX 5.3 IP22; Nav)"
	for _, c := range []struct {
		method, url, ua string
		want            bool
	}{{"GET", "/", ns, true}, {"GET", "/?live=0", ns, false}, {"POST", "/", ns, false}, {"GET", "/", "Mozilla/3.0", false}} {
		r := httptest.NewRequest(c.method, c.url, nil)
		r.Header.Set("User-Agent", c.ua)
		if got := livePick(r); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
	for _, f := range []string{"", "tb", "pg", "po", "b"} {
		w := httptest.NewRecorder()
		liveFrames(w, httptest.NewRequest("GET", "/live?f="+f, nil))
		if w.Code != http.StatusOK || w.Body.Len() == 0 || strings.Contains(w.Body.String(), "ZgotmplZ") {
			t.Errorf("f=%s: %d, %s", f, w.Code, w.Body)
		}
	}
}

// resized: the old rows stay, the new ones are empty
func TestResized(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 50, 100))
	for i := range src.Pix {
		src.Pix[i] = 255
	}
	c := newPageConv(src, 2, bwNone)
	for _, h := range []int{230, 64, 70} {
		n := c.resized(h)
		p, ok := n.rows(0, h).(*image.Paletted)
		if !ok || p.Rect.Dy() != h || p.Rect.Dx() != 50 {
			t.Fatalf("%d rows: %v", h, p)
		}
		old := min(h, 100) * p.Stride
		if !bytes.Equal(p.Pix[:old], c.out.Pix[:old]) {
			t.Errorf("%d rows: the old ones are not the same", h)
		}
		if bytes.Contains(p.Pix[old:h*p.Stride], []byte{1}) {
			t.Errorf("%d rows: the new ones are not empty", h)
		}
	}
}
