package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// A terminal's screen, as far as the tests need it: the cursor, and the
// pixels of the sixel images
type sixScreen struct {
	t      *testing.T
	img    *image.RGBA
	cw, ch int
	row    int
	col    int
	regs   map[int]color.RGBA
	rects  []image.Rectangle // the images of the last feed, where they went
	status string            // the last text after a CUP to the last row
}

func newSixScreen(t *testing.T, w, h, cw, ch int) *sixScreen {
	s := &sixScreen{t: t, img: image.NewRGBA(image.Rect(0, 0, w, h)), cw: cw, ch: ch, row: 1, col: 1, regs: map[int]color.RGBA{}}
	draw.Draw(s.img, s.img.Bounds(), image.NewUniform(color.RGBA{77, 13, 180, 255}), image.Point{}, draw.Src)
	return s
}

func sixNum(b []byte, i int) (int, int) {
	j := i
	for j < len(b) && b[j] >= '0' && b[j] <= '9' {
		j++
	}
	n, _ := strconv.Atoi(string(b[i:j]))
	return n, j
}

// Draw what the server sent
func (s *sixScreen) feed(b []byte) {
	s.rects = nil
	for i := 0; i < len(b); i++ {
		switch {
		case b[i] == telIAC: // telnet: IAC cmd opt, or IAC SB ... IAC SE
			if i+1 < len(b) && b[i+1] == telSB {
				for i+1 < len(b) && !(b[i] == telIAC && b[i+1] == telSE) {
					i++
				}
				i++
			} else {
				i += 2
			}
		case b[i] == 0x1b && i+1 < len(b) && b[i+1] == '[':
			j := i + 2
			for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
				j++
			}
			if j < len(b) && b[j] == 'H' {
				p := sixParams(b[i+2 : j])
				s.row, s.col = sixParam(p, 0, 1), sixParam(p, 1, 1)
				if j+1 < len(b) {
					k := j + 1
					for k < len(b) && b[k] != 0x1b {
						k++
					}
					if k+3 < len(b) && string(b[k:k+4]) == "\x1b[7m" {
						e := bytes.Index(b[k:], []byte("\x1b[0m"))
						if e > 0 {
							s.status = string(b[k+4 : k+e])
						}
					}
				}
			}
			i = j
		case b[i] == 0x1b && i+1 < len(b) && b[i+1] == 'P':
			i = s.sixel(b, i+2)
		}
	}
}

func (s *sixScreen) sixel(b []byte, i int) int {
	for i < len(b) && b[i] != 'q' {
		i++
	}
	i++
	x0, y0 := (s.col-1)*s.cw, (s.row-1)*s.ch
	x, y, cur := 0, 0, 0
	rw, rh := 0, 0
	for i < len(b) {
		c := b[i]
		switch {
		case c == 0x1b:
			s.rects = append(s.rects, image.Rect(x0, y0, x0+rw, y0+rh))
			return i + 1
		case c == '"':
			var p [4]int
			k := i + 1
			for n := 0; n < 4; n++ {
				p[n], k = sixNum(b, k)
				if k < len(b) && b[k] == ';' {
					k++
				}
			}
			rw, rh = p[2], p[3]
			i = k
			continue
		case c == '#':
			n, k := sixNum(b, i+1)
			if k < len(b) && b[k] == ';' {
				var p [4]int
				k++
				for m := 0; m < 4; m++ {
					p[m], k = sixNum(b, k)
					if m < 3 && k < len(b) && b[k] == ';' {
						k++
					}
				}
				s.regs[n] = color.RGBA{uint8(p[1] * 255 / 100), uint8(p[2] * 255 / 100), uint8(p[3] * 255 / 100), 255}
			} else {
				cur = n
			}
			i = k
			continue
		case c == '$':
			x = 0
		case c == '-':
			x, y = 0, y+6
		case c == '!':
			n, k := sixNum(b, i+1)
			s.put(x0, y0, x, y, b[k], n, cur, rw, rh)
			x += n
			i = k
		case c >= '?' && c <= '~':
			s.put(x0, y0, x, y, c, 1, cur, rw, rh)
			x++
		}
		i++
	}
	s.t.Fatal("sixel image with no end")
	return i
}

func (s *sixScreen) put(x0, y0, x, y int, c byte, n, reg, rw, rh int) {
	bits := c - 63
	col, ok := s.regs[reg]
	if bits != 0 && !ok {
		s.t.Errorf("register %d used and not defined", reg)
	}
	for k := 0; k < 6; k++ {
		if bits&(1<<k) == 0 {
			continue
		}
		for m := 0; m < n; m++ {
			if x+m >= rw || y+k >= rh {
				s.t.Fatalf("pixel %d,%d out of the image's %dx%d", x+m, y+k, rw, rh)
			}
			s.img.SetRGBA(x0+x+m, y0+y+k, col)
		}
	}
}

// The screen as palette numbers; -1 where a pixel is none of them
func (s *sixScreen) indexes(pal [][3]uint8) []int {
	b := s.img.Bounds()
	out := make([]int, b.Dx()*b.Dy())
	for i := range out {
		p := s.img.Pix[i*4:]
		out[i] = -1
		for j, c := range pal {
			if sixNear(p[0], c[0]) && sixNear(p[1], c[1]) && sixNear(p[2], c[2]) {
				out[i] = j
				break
			}
		}
	}
	return out
}

func sixNear(a, b uint8) bool {
	return int(a)-int(b) <= 3 && int(b)-int(a) <= 3
}

func TestSixelImage(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for _, colors := range []int{2, 16, 216} {
		pal, regs := sixPalette(colors, 256)
		w, h := 97, 53
		idx := make([]byte, w*h)
		for i := range idx { // runs of one color, as a page has
			if i == 0 || rnd.Intn(8) == 0 {
				idx[i] = byte(rnd.Intn(len(pal)))
			} else {
				idx[i] = idx[i-1]
			}
		}
		for _, r := range []image.Rectangle{image.Rect(0, 0, w, h), image.Rect(10, 7, 61, 20), image.Rect(3, 40, 97, 53)} {
			var b bytes.Buffer
			sixImage(&b, idx, w, r, pal, regs)
			s := newSixScreen(t, w, h, 1, 1)
			s.row, s.col = r.Min.Y+1, r.Min.X+1
			s.feed(b.Bytes())
			got := s.indexes(pal)
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					want := -1
					if image.Pt(x, y).In(r) {
						want = int(idx[y*w+x])
					}
					if g := got[y*w+x]; g != want && !(want >= 0 && g >= 0 && pal[g] == pal[want]) {
						t.Fatalf("%d colors, rect %v: pixel %d,%d is %d, want %d", colors, r, x, y, g, want)
					}
				}
			}
		}
	}
}

func TestSixelDirty(t *testing.T) {
	w, h, cw, ch := 100, 50, 10, 20
	a := make([]byte, w*h)
	b := make([]byte, w*h)
	if d := sixDirty(a, b, w, h, cw, ch, false); len(d) != 0 {
		t.Fatalf("no change gave %v", d)
	}
	b[25*w+33] = 1 // cell row 1, cell column 3
	if d := sixDirty(a, b, w, h, cw, ch, false); len(d) != 1 || d[0] != image.Rect(30, 20, 40, 40) {
		t.Fatalf("one pixel gave %v", d)
	}
	b[45*w+99] = 1 // the last row is short: 40 to 50
	if d := sixDirty(a, b, w, h, cw, ch, false); len(d) != 1 || d[0] != image.Rect(30, 20, 100, 50) {
		t.Fatalf("two pixels in rows next to each other gave %v", d)
	}
	b[25*w+33] = 0
	b[5*w] = 1
	if d := sixDirty(a, b, w, h, cw, ch, false); len(d) != 2 || d[0] != image.Rect(0, 0, 10, 20) || d[1] != image.Rect(90, 40, 100, 50) {
		t.Fatalf("two pixels apart gave %v", d)
	}
	if d := sixDirty(a, b, w, h, cw, ch, true); len(d) != 1 || d[0] != image.Rect(0, 0, w, h) {
		t.Fatalf("all gave %v", d)
	}
	if d := sixDirty(a, nil, w, h, cw, ch, false); len(d) != 1 || d[0] != image.Rect(0, 0, w, h) {
		t.Fatalf("nothing on the screen gave %v", d)
	}
}

type sixKey struct {
	ks   uint32
	mods int64
}

func sixParse(in string, esc bool) (keys []sixKey, seqs []string) {
	var p sixParser
	p.key = func(ks uint32, mods int64) { keys = append(keys, sixKey{ks, mods}) }
	p.csi = func(priv byte, par []int, inter string, final byte) {
		pre := ""
		if priv != 0 {
			pre = string(priv) + " "
		}
		seqs = append(seqs, pre+intsString(par)+" "+inter+string(final))
	}
	p.x10 = func(b, col, row int) { seqs = append(seqs, "x10 "+intsString([]int{b, col, row})) }
	for i := 0; i < len(in); i++ {
		p.feed(in[i])
	}
	if esc {
		p.flushEsc()
	}
	return
}

func intsString(p []int) string {
	s := make([]string, len(p))
	for i, v := range p {
		s[i] = strconv.Itoa(v)
	}
	return strings.Join(s, ";")
}

func TestSixelParser(t *testing.T) {
	ctrl, alt, shift := modCtrl, int64(chromedp.ModifierAlt), int64(chromedp.ModifierShift)
	for _, c := range []struct {
		in   string
		esc  bool
		keys []sixKey
		seqs []string
	}{
		{in: "a\r\nb\r\x00c\r", keys: []sixKey{{'a', 0}, {0xFF0D, 0}, {'b', 0}, {0xFF0D, 0}, {'c', 0}, {0xFF0D, 0}}},
		{in: "\x1b[A\x1bOB\x1b[1;5C\x1b[Z\x1b[5~\x1b[3;2~\x1bOP\x1b[24~", keys: []sixKey{
			{0xFF52, 0}, {0xFF54, 0}, {0xFF53, ctrl}, {0xFF09, shift}, {0xFF55, 0}, {0xFFFF, shift}, {0xFFBE, 0}, {0xFFC9, 0}}},
		{in: "\x03\x11\x13\x7f\x08\t", keys: []sixKey{{'c', ctrl}, {0xFF08, 0}, {0xFF08, 0}, {0xFF09, 0}}},
		{in: "\xc3\xa9\xe9a\xe2\x82\xac", keys: []sixKey{{0xE9, 0}, {0xE9, 0}, {'a', 0}, {0x010020AC, 0}}},
		{in: "\x1bb\x1b", esc: true, keys: []sixKey{{'b', alt}, {0xFF1B, 0}}},
		{in: "\x1b\x1b[D", keys: []sixKey{{0xFF1B, 0}, {0xFF51, 0}}},
		{in: "\x9bA\x8fq", keys: []sixKey{{0xFF52, 0}, {'1', 0}}},
		{in: "\x1bP1$r0m\x1b\\x\x1b]0;title\x07y", keys: []sixKey{{'x', 0}, {'y', 0}}},
		{in: "\x1b[<0;10;20M\x1b[?63;1;4c\x1b[4;480;640t\x1b[2;1;120;14;1&w", seqs: []string{
			"< 0;10;20 M", "? 63;1;4 c", "4;480;640 t", "2;1;120;14;1 &w"}},
		{in: "\x1b[M !!z", keys: []sixKey{{'z', 0}}, seqs: []string{"x10 0;1;1"}},
	} {
		keys, seqs := sixParse(c.in, c.esc)
		if len(keys) != len(c.keys) || len(seqs) != len(c.seqs) {
			t.Fatalf("%q: keys %v, sequences %q; want %v, %q", c.in, keys, seqs, c.keys, c.seqs)
		}
		for i := range keys {
			if keys[i] != c.keys[i] {
				t.Errorf("%q: key %d is %v, want %v", c.in, i, keys[i], c.keys[i])
			}
		}
		for i := range seqs {
			if seqs[i] != c.seqs[i] {
				t.Errorf("%q: sequence %d is %q, want %q", c.in, i, seqs[i], c.seqs[i])
			}
		}
	}
}

// ---- the server, with a terminal of the test's own ----

func startSixServer(t *testing.T) net.Addr {
	t.Helper()
	startTestServer(t) // the shared VNC state, fresh
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	sixServe(ln)
	return ln.Addr()
}

type sixConn struct {
	t   *testing.T
	c   net.Conn
	buf []byte
}

func dialSix(t *testing.T, addr net.Addr, answers string) *sixConn {
	t.Helper()
	c, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	s := &sixConn{t: t, c: c}
	s.until("\x1b[c") // the questions
	s.buf = nil
	c.Write([]byte(answers))
	return s
}

// Read until the bytes have s; give all that came
func (s *sixConn) until(want string) []byte {
	s.t.Helper()
	s.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, 65536)
	for !bytes.Contains(s.buf, []byte(want)) {
		n, err := s.c.Read(b)
		if err != nil {
			s.t.Fatalf("waiting for %q: %v (got %q)", want, err, trimQ(s.buf))
		}
		s.buf = append(s.buf, b[:n]...)
	}
	i := bytes.Index(s.buf, []byte(want)) + len(want)
	out := s.buf[:i]
	s.buf = append([]byte(nil), s.buf[i:]...)
	return out
}

func trimQ(b []byte) string {
	if len(b) > 300 {
		b = b[len(b)-300:]
	}
	return string(b)
}

// An update: all up to the DSR after it. Answer the DSR.
func (s *sixConn) update() []byte {
	s.t.Helper()
	b := s.until("\x1b[5n")
	s.c.Write([]byte("\x1b[0n"))
	return b
}

func (s *sixConn) send(str string) {
	s.c.Write([]byte(str))
}

func sixWait(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The screen as the terminal must show it: the nav bar and the frame, in
// the terminal's colors
func sixWant(colors, regs int) ([]byte, [][3]uint8) {
	vncSrv.Lock()
	bar, img := vncSrv.barImg, vncSrv.frameImg
	vncSrv.Unlock()
	w, h := img.Bounds().Dx(), img.Bounds().Dy()+vncChromeH
	comp := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(comp, image.Rect(0, 0, w, vncChromeH), bar, image.Point{}, draw.Src)
	draw.Draw(comp, image.Rect(0, vncChromeH, w, h), img, image.Point{}, draw.Src)
	idx := make([]byte, w*h)
	sixQuant(comp, colors, idx)
	pal, _ := sixPalette(colors, regs)
	return idx, pal
}

func sixCheck(t *testing.T, s *sixScreen, idx []byte, pal [][3]uint8) {
	t.Helper()
	got := s.indexes(pal)
	for i, v := range idx {
		if got[i] < 0 || pal[got[i]] != pal[v] {
			w := s.img.Bounds().Dx()
			t.Fatalf("pixel %d,%d is %v, want color %d %v", i%w, i/w, s.img.RGBAAt(i%w, i/w), v, pal[v])
		}
	}
}

func sixFrame(w, h int) *image.RGBA {
	img := solidFrame(w, h, 255, 255, 255)
	draw.Draw(img, image.Rect(10, 10, w/2, h/3), image.NewUniform(color.RGBA{0, 0, 255, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(w/3, h/2, w-20, h-30), image.NewUniform(color.RGBA{255, 0, 0, 255}), image.Point{}, draw.Src)
	return img
}

// xterm: one image of all of the screen for each change, in its 256 colors
func TestSixelXterm(t *testing.T) {
	addr := startSixServer(t)
	s := dialSix(t, addr, string([]byte{telIAC, telWILL, telNAWS, telIAC, telSB, telNAWS, 0, 80, 0, 24, telIAC, telSE})+
		"\x1b[4;312;480t\x1b[6;13;6t\x1b[8;24;80t\x1b[?1;0;256S\x1b[?2;0;480;312S\x1b[?1016;2$y\x1b[0n\x1b[>19;407;0c\x1b[?63;1;2;4;6;9;15;17;22;28c")
	pw, ph := 480, 23*13/6*6
	sixWait(t, "the terminal's viewport", func() bool {
		vncSrv.Lock()
		defer vncSrv.Unlock()
		return vncSrv.vw == pw && vncSrv.vh == ph
	})
	publishTestFrame(t, sixFrame(pw, ph-vncChromeH))
	scr := newSixScreen(t, pw, ph, 6, 13)
	scr.feed(s.update())
	if len(scr.rects) != 1 || scr.rects[0] != image.Rect(0, 0, pw, ph) {
		t.Fatalf("first update: images %v, want all of %dx%d", scr.rects, pw, ph)
	}
	idx, pal := sixWant(216, 256)
	sixCheck(t, scr, idx, pal)
	if !strings.Contains(scr.status, "(216)") {
		t.Errorf("status line %q has no 216 colors", scr.status)
	}

	// a small change: all of the screen again, in one image
	img := sixFrame(pw, ph-vncChromeH)
	draw.Draw(img, image.Rect(200, 200, 230, 220), image.NewUniform(color.RGBA{0, 0, 0, 255}), image.Point{}, draw.Src)
	publishTestFrame(t, img)
	scr.feed(s.update())
	if len(scr.rects) != 1 || scr.rects[0] != image.Rect(0, 0, pw, ph) {
		t.Fatalf("second update: images %v, want all of %dx%d", scr.rects, pw, ph)
	}
	idx, pal = sixWant(216, 256)
	sixCheck(t, scr, idx, pal)

	// Ctrl-K: 2 colors
	s.send("\x0b")
	scr.feed(s.update())
	idx, pal = sixWant(2, 256)
	sixCheck(t, scr, idx, pal)

	// a new window size from telnet
	s.send(string([]byte{telIAC, telSB, telNAWS, 0, 100, 0, 30, telIAC, telSE}))
	sixWait(t, "the new viewport", func() bool {
		vncSrv.Lock()
		defer vncSrv.Unlock()
		return vncSrv.vw == 600 && vncSrv.vh == 29*13/6*6
	})

	// Ctrl-D: the screen is cleared, and the connection ends
	s.send("\x04")
	s.until(sixBye)
}

// A VT340: no answers but DA1 and DSR. 80x24 cells of 10x20, 16 colors,
// and only the rows that change.
func TestSixelVT340(t *testing.T) {
	addr := startSixServer(t)
	s := dialSix(t, addr, "\x1b[0n\x1b[?63;1;2;3;4;6;7;8;9;15;16;17;18;19;21;22;23;24;25;26;27;28;29;32c")
	pw, ph := 800, 23*20/6*6
	sixWait(t, "the terminal's viewport", func() bool {
		vncSrv.Lock()
		defer vncSrv.Unlock()
		return vncSrv.vw == pw && vncSrv.vh == ph
	})
	publishTestFrame(t, sixFrame(pw, ph-vncChromeH))
	scr := newSixScreen(t, pw, ph, 10, 20)
	first := s.update()
	scr.feed(first)
	if len(scr.rects) != 1 || scr.rects[0] != image.Rect(0, 0, pw, ph) {
		t.Fatalf("first update: images %v, want all of %dx%d", scr.rects, pw, ph)
	}
	idx, pal := sixWant(16, 16)
	sixCheck(t, scr, idx, pal)
	if !bytes.Contains(first, []byte("#0;2;100;100;100")) || !bytes.Contains(first, []byte("#7;2;0;0;0")) {
		t.Errorf("white is not in register 0 and black in 7")
	}

	// a small black box in the page: only its rows go
	img := sixFrame(pw, ph-vncChromeH)
	draw.Draw(img, image.Rect(400, 100, 432, 116), image.NewUniform(color.RGBA{0, 0, 0, 255}), image.Point{}, draw.Src)
	publishTestFrame(t, img)
	second := s.update()
	scr.feed(second)
	if len(scr.rects) == 0 {
		t.Fatal("no image for the change")
	}
	for _, r := range scr.rects {
		if r.Min.Y < 100 || r.Max.Y > 200 || r.Min.Y%20 != 0 || r.Min.X%10 != 0 {
			t.Errorf("image at %v: the change is at 400,140 to 432,156, on whole cells", r)
		}
	}
	if len(second)*5 > len(first) {
		t.Errorf("the change took %d bytes, all of the screen %d", len(second), len(first))
	}
	idx, pal = sixWant(16, 16)
	sixCheck(t, scr, idx, pal)

	// Ctrl-K: 2 colors, then 16 again (the terminal has 16 registers)
	s.send("\x0b")
	scr.feed(s.update())
	idx, pal = sixWant(2, 16)
	sixCheck(t, scr, idx, pal)
	s.send("\x0b")
	scr.feed(s.update())
	idx, pal = sixWant(16, 16)
	sixCheck(t, scr, idx, pal)

	// Ctrl-P: ReGIS's cross, and a click where the left button was
	drain := func() {
		for len(vncSrv.inputCh) > 0 {
			<-vncSrv.inputCh
		}
	}
	drain()
	s.send("\x10")
	s.until("\x1bP1pP[0,0]R(P(I))")
	s.send("\x1b[241~[400,100.5]\r")
	s.until("\x1b\\")
	sixWait(t, "the click at the point", func() bool { return len(vncSrv.inputCh) >= 2 })
	// again, from there, and Esc: no click
	drain()
	s.send("\x10")
	s.until("\x1bP1pP[400,100]R(P(I))")
	s.send("\x1b[10,10]\r")
	s.until("\x1b\\")
	time.Sleep(100 * time.Millisecond)
	if n := len(vncSrv.inputCh); n != 0 {
		t.Errorf("Esc at the point gave %d events", n)
	}
	if st := s.until("\x1b[0m"); !bytes.Contains(st, []byte("^P point")) { // the status line again
		t.Errorf("after the point the status line is %q", st)
	}

	// XOFF: no update until XON
	s.send("\x13")
	time.Sleep(50 * time.Millisecond)
	img = sixFrame(pw, ph-vncChromeH)
	publishTestFrame(t, img)
	s.c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _ := s.c.Read(make([]byte, 100)); n > 0 {
		t.Errorf("%d bytes came after XOFF", n)
	}
	s.send("\x11")
	scr.feed(s.update())
	idx, pal = sixWant(16, 16)
	sixCheck(t, scr, idx, pal)
}

// Keys and the mouse go to the browser through the VNC code
func TestSixelInput(t *testing.T) {
	addr := startSixServer(t)
	s := dialSix(t, addr, "\x1b[4;312;480t\x1b[6;13;6t\x1b[8;24;80t\x1b[?1;0;256S\x1b[?1016;2$y\x1b[0n\x1b[?63;1;2;4c")
	sixWait(t, "the terminal's viewport", func() bool {
		vncSrv.Lock()
		defer vncSrv.Unlock()
		return vncSrv.vw == 480
	})
	publishTestFrame(t, sixFrame(480, 23*13/6*6-vncChromeH))
	s.update()
	state := func(f func() bool) func() bool {
		return func() bool {
			vncSrv.Lock()
			defer vncSrv.Unlock()
			return f()
		}
	}
	s.send("\x0c") // Ctrl-L: the address
	sixWait(t, "the address to take the keys", state(func() bool { return vncSrv.focused }))
	s.send("ab\xc3\xa9")
	sixWait(t, "the letters in the address", state(func() bool { return vncSrv.edit == "abé" }))
	s.send("\x15") // Ctrl-U
	sixWait(t, "an empty address", state(func() bool { return vncSrv.edit == "" }))
	s.send("x\x1b") // and Esc, with nothing after it
	sixWait(t, "the address to let go", state(func() bool { return !vncSrv.focused }))

	for len(vncSrv.inputCh) > 0 {
		<-vncSrv.inputCh
	}
	s.send("\x1b[<0;100;150M\x1b[<0;100;150m") // a click on the page, in pixels
	sixWait(t, "the click in the browser", func() bool { return len(vncSrv.inputCh) >= 2 })
	n := len(vncSrv.inputCh)
	s.send("\x1b[<0;100;310M\x1b[<0;100;310m") // on the status line: nothing
	s.send("\x1b[B")                           // and a key, to see that the clicks are done
	sixWait(t, "the arrow key", func() bool { return len(vncSrv.inputCh) > n })
	if len(vncSrv.inputCh) != n+1 {
		t.Errorf("a click on the status line went to the browser: %d events, want %d", len(vncSrv.inputCh), n+1)
	}
}
