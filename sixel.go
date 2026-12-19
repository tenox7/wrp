// WRP sixel server: the live browser of the VNC mode (vnc.go) on a terminal
// that shows sixel graphics, over telnet (-sixel :2323). A DEC VT340 through
// a terminal server, DECterm or dxterm through the telnet of VMS or Ultrix,
// xterm -ti vt340, MS-DOS Kermit, Windows Terminal ... The terminal needs no
// program of its own.
//
// A telnet connection is one more client of the VNC server: the same
// browser, tabs, nav bar, keys and mouse. Only the screen is new. The frame
// goes to the terminal as sixel images, and the keys and the mouse come
// back as the terminal's escape sequences.
//
// At the start WRP asks the terminal what it can do: DA1 (4 is sixel),
// xterm's window and cell sizes (CSI 14 t, 16 t, 18 t), its color registers
// and largest image (XTSMGRAPHICS), DSR, and the mouse in pixels (DECRQM
// 1016). A terminal that does not answer gets the VT340's: 80x24 cells of
// 10x20 pixels, 16 colors.
//
// The screen: the nav bar and the page as sixel images, and the last text
// row as a status line of text. The images never touch the last row, so
// the terminal does not scroll. Updates:
//
//   - A terminal emulator (it answers CSI 14 t) gets one image of all of
//     the screen for each change. xterm keeps only its last few images: on
//     an expose it draws only those, and the older ones would be gone.
//   - A terminal that does not answer (a real VT340: its screen is a
//     bitmap) gets only the text rows that changed: on a slow line that is
//     much less.
//
// After each update WRP asks for the terminal's status (DSR), and sends the
// next update only after the answer: the terminal has drawn this one. So a
// slow line gets the newest frame, never a queue of old ones.
//
// Colors (-sixelc, Ctrl-K changes them): 2 (black and white, the dither of
// -d), 16 (the 16 VGA colors) or 216 (the web colors). Register 0 is white
// and 7 is black: a VT340 shares its registers with its text, which has its
// background in 0 and its letters in 7. So the status line is black on white.
//
// The mouse: xterm's reports (SGR, in pixels where the terminal can), or a
// DEC locator (some emulators). A real VT340 has no DEC locator: there
// Ctrl-P shows ReGIS's cross, and a click where it is goes to the page (the
// terminal says 3 in DA1). With no mouse, the browser's own keys work: Tab
// and Shift-Tab go from link to link, Return opens one.
//
// XON/XOFF: a VT340 stops the host with XOFF (Ctrl-S) when its buffer is
// full. A terminal server keeps that to itself; a serial port passed on as
// it is sends it to WRP, which then waits for XON. So Ctrl-S and Ctrl-Q are
// not keys for the page: Ctrl-D quits.
package main

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"log"
	"math"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chromedp/chromedp"
)

const (
	sixProbeTO = 3 * time.Second        // the terminal's answers to the questions at the start
	sixFenceTO = 60 * time.Second       // longest wait for a terminal to draw an update
	sixWriteTO = 5 * time.Minute        // an update on a slow line takes long
	sixEscTO   = 80 * time.Millisecond  // an Esc with nothing after it in this time is the Esc key
	sixCellW   = 10                     // a VT340's cell
	sixCellH   = 20                     //
	sixStatTO  = 500 * time.Millisecond // the status line changes at most this often
	sixChunk   = 512                    // bytes between looks at XOFF
)

// telnet (RFC 854) and its options
const (
	telSE    = 240
	telSB    = 250
	telWILL  = 251
	telWONT  = 252
	telDO    = 253
	telDONT  = 254
	telIAC   = 255
	telEcho  = 1
	telSGA   = 3
	telTType = 24
	telNAWS  = 31
)

// Character mode, the window size and the terminal's name; then the
// questions. DA1 is last: every VT terminal answers it, so its answer
// says that the others have come.
var sixHello = string([]byte{
	telIAC, telWILL, telEcho, telIAC, telWILL, telSGA, telIAC, telDO, telSGA,
	telIAC, telDO, telNAWS, telIAC, telDO, telTType,
}) + "\x1b[14t\x1b[16t\x1b[18t\x1b[?1;1;0S\x1b[?2;1;0S\x1b[?1016$p\x1b[5n\x1b[c"

// Mouse reports off, the text cursor back, an empty screen
const sixBye = "\x1b[?1000l\x1b[?1002l\x1b[?1006l\x1b[?1016l\x1b[0'z\x1b[0m\x1b[2J\x1b[H\x1b[?25h"

// One terminal
type sixTerm struct {
	conn   net.Conn
	c      *vncClient // its place among the VNC clients: keys, mouse, pokes
	p      sixParser
	ready  atomic.Bool // the questions are answered: keys and the mouse go to the browser
	xoff   atomic.Bool // the terminal sent XOFF: no output until XON
	xon    chan struct{}
	pickOn atomic.Bool // ReGIS waits for a point (Ctrl-P): the bytes are its report
	restat atomic.Bool // the status line was changed: the writer draws it again

	quit      chan struct{} // closed when the terminal goes: Ctrl-D, or the connection ended
	quitOnce  sync.Once
	probe     chan struct{} // closed at the answer to DA1
	probeOnce sync.Once

	mu sync.Mutex // the rest: the reader and the writer
	// the answers
	ttype      string
	naws       [2]int // cols, rows (telnet)
	xtSize     [2]int // cols, rows (18 t)
	cell       [2]int // w, h (16 t)
	area       [2]int // w, h (14 t)
	regs       int    // color registers
	maxW, maxH int    // largest sixel image
	da         []int  // DA1
	xt         bool   // an emulator: it answered 14 t
	dsr        bool   // it answers DSR: the fence
	pixMouse   bool   // SGR mouse reports in pixels (1016)
	regis      bool   // DA1 has 3: Ctrl-P picks a point with ReGIS
	// the screen
	cols, rows  int
	cw, ch      int // a cell, in pixels
	pw, ph      int // the images: the nav bar and the page
	colors      int // 2, 16 or 216
	full        bool
	fencePend   bool
	fenceSent   time.Time
	lastBytes   int
	lastTime    time.Duration
	note        string // the status line's message
	statusShown string
	statusAt    time.Time
	// writer only
	prev, idx []byte // color numbers on the terminal's screen, and of the new frame
	comp      *image.RGBA
	page      *image.RGBA
	sentSeq   uint64
	sentBar   uint64
	sentMenu  string
	// reader only
	ts     int // telnet state
	tcmd   byte
	sb     []byte
	btns   byte // mouse buttons down
	pick   []byte
	pickAt [2]int // the last point, where the cross starts
}

// Open the listener for -sixel; nil if there is none
func sixListen() net.Listener {
	if *sixAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", *sixAddr)
	if err != nil {
		log.Printf("Sixel: listen: %v, sixel server disabled", err)
		return nil
	}
	log.Printf("Started sixel telnet server on %v", *sixAddr)
	return ln
}

func sixServe(ln net.Listener) {
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				log.Printf("Sixel: accept: %v", err)
				return
			}
			if n := vncConns.Add(1); n > vncMaxClients {
				log.Printf("%s sixel terminal rejected, %d connections already open", c.RemoteAddr(), n-1)
				vncConns.Add(-1)
				c.Close()
				continue
			}
			go func() {
				defer vncConns.Add(-1)
				sixHandle(c)
			}()
		}
	}()
}

func sixHandle(conn net.Conn) {
	defer conn.Close()
	log.Printf("%s sixel terminal connected", conn.RemoteAddr())
	t := &sixTerm{
		conn:  conn,
		quit:  make(chan struct{}),
		probe: make(chan struct{}),
		xon:   make(chan struct{}, 1),
		c:     &vncClient{conn: conn, term: true, poke: make(chan struct{}, 1), done: make(chan struct{}), pf: vncDefaultPF},
	}
	t.p.key, t.p.csi, t.p.x10 = t.key, t.csi, t.x10Mouse
	go t.reader()
	if t.write(sixHello) != nil {
		return
	}
	select {
	case <-t.probe:
	case <-time.After(sixProbeTO):
	case <-t.quit:
		return
	}
	t.setup()
	t.write(t.screenOn())

	c := t.c
	vncSrv.Lock()
	vncSrv.clients[c] = true
	vncSrv.casting = true
	n := len(vncSrv.clients)
	vncSrv.Unlock()
	t.apply()
	t.ready.Store(true)
	log.Printf("%s sixel terminal ready, %d client(s)", conn.RemoteAddr(), n)
	go t.writer()
	vncPoke(c)

	<-t.quit
	vncSrv.Lock()
	delete(vncSrv.clients, c)
	stop := len(vncSrv.clients) == 0 && vncSrv.casting
	if stop {
		vncSrv.casting = false
	}
	vncSrv.Unlock()
	close(c.done)
	if stop {
		vncCastStop()
	}
	c.wmu.Lock()
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	conn.Write([]byte(sixBye))
	c.wmu.Unlock()
	log.Printf("%s sixel terminal disconnected", conn.RemoteAddr())
}

func (t *sixTerm) stop() {
	t.quitOnce.Do(func() { close(t.quit) })
}

// Write s now: the short answers of the reader, which must not wait for XON
// (the reader is the one that would see it)
func (t *sixTerm) write(s string) error {
	t.c.wmu.Lock()
	defer t.c.wmu.Unlock()
	t.conn.SetWriteDeadline(time.Now().Add(sixWriteTO))
	_, err := t.conn.Write([]byte(s))
	if err != nil {
		t.stop()
	}
	return err
}

// Write an update, in parts, and wait while the terminal said XOFF. Only
// a line that passes XOFF on to WRP (a serial port as raw TCP) needs this:
// a terminal server keeps XON/XOFF to itself.
func (t *sixTerm) send(s string) error {
	for len(s) > 0 {
		for t.xoff.Load() {
			select {
			case <-t.xon:
			case <-t.quit:
				return net.ErrClosed
			}
		}
		n := min(len(s), sixChunk)
		if err := t.write(s[:n]); err != nil {
			return err
		}
		s = s[n:]
	}
	return nil
}

// The answers make the screen: its size, colors and mouse
func (t *sixTerm) setup() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.regs == 0 {
		t.regs = 16 // a VT340
		if len(t.da) > 0 && t.da[0] == 62 {
			t.regs = 4 // a VT240
		}
	}
	t.colors = sixColorsFor(t.regs, *sixColors)
	t.geom()
	sixel := false
	for _, v := range t.da[min(1, len(t.da)):] {
		sixel = sixel || v == 4
		t.regis = t.regis || v == 3
	}
	if !sixel {
		t.note = "This terminal does not say that it shows sixel graphics (DA1)"
	}
	kind := "a bitmap terminal: only the rows that change"
	if t.xt {
		kind = "an emulator: the whole screen for each change"
	}
	mouse := "DEC locator, xterm"
	if t.xt {
		mouse = "xterm, in cells"
		if t.pixMouse {
			mouse = "xterm, in pixels"
		}
	}
	if t.regis {
		mouse += ", ReGIS point (Ctrl-P)"
	}
	log.Printf("%s sixel terminal %q, DA1 %v: %dx%d cells of %dx%d, picture %dx%d in %d colors (%d registers), %s, mouse %s, fence %v",
		t.conn.RemoteAddr(), t.ttype, t.da, t.cols, t.rows, t.cw, t.ch, t.pw, t.ph, t.colors, t.regs, kind, mouse, t.dsr)
}

// The size of the screen and of the pictures, from the answers. Callers hold t.mu.
func (t *sixTerm) geom() {
	cols, rows := t.xtSize[0], t.xtSize[1]
	if cols <= 0 || rows <= 0 {
		cols, rows = t.naws[0], t.naws[1]
	}
	if cols <= 0 || rows <= 0 {
		cols, rows = 80, 24
	}
	cw, ch := t.cell[0], t.cell[1]
	if (cw <= 0 || ch <= 0) && t.area[0] > 0 && t.area[1] > 0 {
		cw, ch = t.area[0]/cols, t.area[1]/rows
	}
	if cw <= 0 || ch <= 0 {
		cw, ch = sixCellW, sixCellH
		if len(t.da) > 0 && t.da[0] == 62 { // a VT240: 800x240
			ch = sixCellH / 2
		}
	}
	pw := cols * cw
	ph := (rows - 1) * ch / 6 * 6 // whole sixel bands, above the status line
	if t.maxW > 0 && pw > t.maxW {
		pw = t.maxW
	}
	if t.maxH > 0 && ph > t.maxH {
		ph = t.maxH / 6 * 6
	}
	pw = min(max(pw, vncMinDim), vncMaxDim)
	ph = min(max(ph, vncMinDim+vncChromeH), vncMaxDim)
	t.cols, t.rows, t.cw, t.ch, t.pw, t.ph = cols, rows, cw, ch, pw, ph
}

// The browser's viewport follows the terminal
func (t *sixTerm) apply() {
	t.mu.Lock()
	pw, ph := t.pw, t.ph
	t.full = true
	t.mu.Unlock()
	vncSrv.Lock()
	changed := vncSrv.vw != pw || vncSrv.vh != ph
	vncSrv.vw, vncSrv.vh = pw, ph
	vncSrv.Unlock()
	if changed {
		sessMark()
	}
	vncCastStart() // the new viewport, and a fresh frame
	vncPoke(t.c)
}

// No cursor, an empty screen, and the mouse reports on
func (t *sixTerm) screenOn() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := "\x1b[?25l\x1b[0m\x1b[2J"
	if t.xt {
		s += "\x1b[?1000h\x1b[?1002h\x1b[?1006h"
		if t.pixMouse {
			s += "\x1b[?1016h"
		}
	} else { // the DEC locator for emulators that have only it (a VT340 ignores it)
		s += "\x1b[?1000h\x1b[?1006h\x1b[1;1'z\x1b[1;3'{"
	}
	return s
}

// The colors for a terminal with regs registers: as many as it has, or
// fewer if -sixelc says so
func sixColorsFor(regs int, want string) int {
	most := 2
	switch {
	case regs >= 216:
		most = 216
	case regs >= 16:
		most = 16
	}
	n, err := strconv.Atoi(want)
	if err != nil || (n != 2 && n != 16 && n != 216) || n > most {
		return most
	}
	return n
}

// Ctrl-K: the next number of colors the terminal can show
func (t *sixTerm) nextColors() {
	t.mu.Lock()
	switch {
	case t.colors == 2 && t.regs >= 16:
		t.colors = 16
	case t.colors == 16 && t.regs >= 216:
		t.colors = 216
	default:
		t.colors = 2
	}
	t.full = true
	n := t.colors
	t.mu.Unlock()
	log.Printf("%s sixel terminal: %d colors", t.conn.RemoteAddr(), n)
	vncPoke(t.c)
}

// ---- input ----

func (t *sixTerm) reader() {
	defer t.stop()
	in := make(chan []byte)
	go func() {
		defer close(in)
		for {
			b := make([]byte, 4096)
			n, err := t.conn.Read(b)
			if n > 0 {
				select {
				case in <- b[:n]:
				case <-t.quit:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		var esc <-chan time.Time
		if t.p.st == psEsc {
			esc = time.After(sixEscTO)
		}
		select {
		case b, ok := <-in:
			if !ok {
				return
			}
			t.telnet(b)
		case <-esc:
			t.p.flushEsc()
		case <-t.quit:
			return
		}
	}
}

// Take telnet's commands out of the bytes, the rest goes to the parser
func (t *sixTerm) telnet(b []byte) {
	for _, x := range b {
		switch t.ts {
		case 0:
			switch {
			case x == telIAC:
				t.ts = 1
			case x == 0x13: // XOFF
				t.xoff.Store(true)
			case x == 0x11: // XON
				t.xoff.Store(false)
				select {
				case t.xon <- struct{}{}:
				default:
				}
			case t.pickOn.Load():
				t.pickByte(x)
			default:
				t.p.feed(x)
			}
		case 1:
			switch x {
			case telIAC:
				t.p.feed(x)
				t.ts = 0
			case telWILL, telWONT, telDO, telDONT:
				t.tcmd, t.ts = x, 2
			case telSB:
				t.sb, t.ts = t.sb[:0], 3
			default:
				t.ts = 0
			}
		case 2:
			t.option(t.tcmd, x)
			t.ts = 0
		case 3:
			if x == telIAC {
				t.ts = 4
			} else if len(t.sb) < 64 {
				t.sb = append(t.sb, x)
			}
		case 4:
			switch x {
			case telSE:
				t.subneg(t.sb)
				t.ts = 0
			case telIAC:
				if len(t.sb) < 64 {
					t.sb = append(t.sb, x)
				}
				t.ts = 3
			default:
				t.ts = 3
			}
		}
	}
}

// Say no to the options WRP does not take. Never answer a WONT or a DONT,
// and never an answer to WRP's own question: so there is no loop.
func (t *sixTerm) option(cmd, opt byte) {
	switch cmd {
	case telWILL:
		switch opt {
		case telTType:
			t.write(string([]byte{telIAC, telSB, telTType, 1, telIAC, telSE}))
		case telNAWS, telSGA:
		default:
			t.write(string([]byte{telIAC, telDONT, opt}))
		}
	case telDO:
		if opt != telEcho && opt != telSGA {
			t.write(string([]byte{telIAC, telWONT, opt}))
		}
	}
}

func (t *sixTerm) subneg(b []byte) {
	if len(b) == 0 {
		return
	}
	switch b[0] {
	case telNAWS:
		if len(b) >= 5 {
			t.resize(0, 0, int(b[1])<<8|int(b[2]), int(b[3])<<8|int(b[4]))
		}
	case telTType:
		if len(b) > 1 && b[1] == 0 {
			t.mu.Lock()
			t.ttype = string(b[2:])
			t.mu.Unlock()
		}
	}
}

// A new text size: from telnet (naws) or from 18 t (xt). After the start
// the screen follows it.
func (t *sixTerm) resize(xc, xr, nc, nr int) {
	t.mu.Lock()
	if xc > 0 && xr > 0 {
		t.xtSize = [2]int{xc, xr}
	}
	if nc > 0 && nr > 0 {
		t.naws = [2]int{nc, nr}
	}
	if !t.ready.Load() {
		t.mu.Unlock()
		return
	}
	ask := ""
	if nc > 0 && t.xtSize[0] > 0 { // xterm's own size is older now
		t.xtSize = [2]int{nc, nr}
	}
	if t.maxW > 0 { // xterm's largest image is its window: ask again
		t.maxW, t.maxH = 0, 0
		ask = "\x1b[?2;1;0S"
	}
	t.mu.Unlock()
	t.relayout()
	if ask != "" {
		t.write(ask)
	}
}

// After the start: the screen follows a new size, or a late answer
func (t *sixTerm) relayout() {
	if !t.ready.Load() {
		return
	}
	t.mu.Lock()
	ow, oh, orows := t.pw, t.ph, t.rows
	t.geom()
	changed := t.pw != ow || t.ph != oh || t.rows != orows
	cols, rows, pw, ph := t.cols, t.rows, t.pw, t.ph
	t.mu.Unlock()
	if !changed {
		return
	}
	log.Printf("%s sixel terminal: %dx%d cells, picture %dx%d", t.conn.RemoteAddr(), cols, rows, pw, ph)
	t.write("\x1b[2J")
	t.apply()
}

const modCtrl = int64(chromedp.ModifierCtrl)

// A key from the terminal
func (t *sixTerm) key(ks uint32, mods int64) {
	if !t.ready.Load() {
		return
	}
	c := t.c
	if mods&modCtrl != 0 {
		switch ks {
		case 'd': // quit. Not Ctrl-Q: on a serial line it is XON
			t.stop()
			return
		case 'k':
			t.nextColors()
			return
		case 'p':
			if t.startPick() {
				return
			}
		}
		vncSrv.Lock()
		focused := vncSrv.focused
		vncSrv.Unlock()
		if focused { // a terminal has no Delete key for a line: Ctrl-U
			if ks == 'u' {
				vncSrv.Lock()
				vncSrv.edit = ""
				w := vncSrv.barW
				vncSrv.Unlock()
				vncDrawBar(w)
				return
			}
			c.mods = mods
			vncShortcut(c, ks) // and not a letter into the address
			c.mods = 0
			return
		}
	}
	c.mods = mods
	vncKeyEvent(c, true, ks)
	c.mods = 0
}

// xterm's modifier parameter: 1 + shift 1, alt 2, ctrl 4, meta 8
func sixMods(p int) int64 {
	if p < 2 {
		return 0
	}
	p--
	var m int64
	if p&1 != 0 {
		m |= int64(chromedp.ModifierShift)
	}
	if p&2 != 0 {
		m |= int64(chromedp.ModifierAlt)
	}
	if p&4 != 0 {
		m |= modCtrl
	}
	if p&8 != 0 {
		m |= int64(chromedp.ModifierMeta)
	}
	return m
}

// The keys of CSI n ~
var sixTilde = map[int]uint32{
	1: 0xFF50, 2: 0xFF63, 3: 0xFFFF, 4: 0xFF57, 5: 0xFF55, 6: 0xFF56, 7: 0xFF50, 8: 0xFF57,
	11: 0xFFBE, 12: 0xFFBF, 13: 0xFFC0, 14: 0xFFC1, 15: 0xFFC2,
	17: 0xFFC3, 18: 0xFFC4, 19: 0xFFC5, 20: 0xFFC6, 21: 0xFFC7, 23: 0xFFC8, 24: 0xFFC9,
}

// The keys of CSI x and SS3 x: arrows, Home, End, F1 to F4
var sixFinal = map[byte]uint32{
	'A': 0xFF52, 'B': 0xFF54, 'C': 0xFF53, 'D': 0xFF51, 'H': 0xFF50, 'F': 0xFF57,
	'P': 0xFFBE, 'Q': 0xFFBF, 'R': 0xFFC0, 'S': 0xFFC1,
}

func sixParam(p []int, i, def int) int {
	if i < len(p) && p[i] > 0 {
		return p[i]
	}
	return def
}

// A control sequence from the terminal that is not a key: a mouse report,
// an answer
func (t *sixTerm) csi(priv byte, p []int, inter string, final byte) {
	switch {
	case priv == 0 && inter == "":
		switch final {
		case 'n': // DSR: the terminal has drawn all before it
			t.fence()
		case 't':
			t.window(p)
		}
	case priv == 0 && inter == "&" && final == 'w':
		t.locator(p)
	case priv == '?' && inter == "" && final == 'c':
		t.mu.Lock()
		t.da = p
		t.mu.Unlock()
		t.probeOnce.Do(func() { close(t.probe) })
	case priv == '?' && inter == "" && final == 'S': // XTSMGRAPHICS
		t.mu.Lock()
		t.xt = true // a VT340 does not know it
		if sixParam(p, 1, 0) == 0 && len(p) >= 3 {
			switch p[0] {
			case 1:
				t.regs = p[2]
			case 2:
				if len(p) >= 4 {
					t.maxW, t.maxH = p[2], p[3]
				}
			}
		}
		t.mu.Unlock()
		t.relayout()
	case priv == '?' && inter == "$" && final == 'y': // DECRQM
		if sixParam(p, 0, 0) == 1016 {
			v := sixParam(p, 1, 0)
			t.mu.Lock()
			t.pixMouse = v == 1 || v == 2
			t.xt = t.xt || t.pixMouse
			t.mu.Unlock()
		}
	case priv == '<' && (final == 'M' || final == 'm'):
		t.sgrMouse(p, final == 'M')
	}
}

// Answers to xterm's window questions
func (t *sixTerm) window(p []int) {
	if len(p) < 3 {
		return
	}
	switch p[0] {
	case 4:
		t.mu.Lock()
		t.area, t.xt = [2]int{p[2], p[1]}, true
		t.mu.Unlock()
	case 6:
		t.mu.Lock()
		t.cell, t.xt = [2]int{p[2], p[1]}, true
		t.mu.Unlock()
	case 8:
		t.resize(p[2], p[1], 0, 0)
	}
}

// The answer to DSR
func (t *sixTerm) fence() {
	t.mu.Lock()
	if !t.ready.Load() {
		t.dsr = true
		t.mu.Unlock()
		return
	}
	if t.fencePend {
		t.fencePend = false
		t.lastTime = time.Since(t.fenceSent)
	}
	t.mu.Unlock()
	vncPoke(t.c)
}

// A place on the terminal in pixels: col and row are 1-based cells, or
// pixels if pix. in: it is on the picture, not on the status line.
func (t *sixTerm) point(col, row int, pix bool) (x, y int, in bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	x, y = col-1, row-1
	if !pix {
		x, y = x*t.cw+t.cw/2, y*t.ch+t.ch/2
	}
	in = x >= 0 && y >= 0 && x < t.pw && y < t.ph
	return min(max(x, 0), t.pw-1), min(max(y, 0), t.ph-1), in
}

func (t *sixTerm) pointer(mask byte, x, y int) {
	if t.ready.Load() {
		vncPointerEvent(t.c, mask, uint16(x), uint16(y))
	}
}

var sixBtn = [3]byte{0x01, 0x02, 0x04}
var sixWheel = [4]byte{0x08, 0x10, 0x20, 0x40}

// An xterm mouse report: b as xterm sends it (with no 32 for X10). Off
// the picture only a release counts.
func (t *sixTerm) mouse(b, x, y int, press, in bool) {
	if !in && (press || b&(64|32) != 0) {
		return
	}
	switch {
	case b&64 != 0: // the wheel: a press and a release
		if press {
			t.pointer(t.btns|sixWheel[b&3], x, y)
			t.pointer(t.btns, x, y)
		}
	case b&32 != 0: // moved, with the buttons as they are
		t.pointer(t.btns, x, y)
	case b&3 == 3: // X10: all let go
		t.btns = 0
		t.pointer(0, x, y)
	default:
		if press {
			t.btns |= sixBtn[b&3]
		} else {
			t.btns &^= sixBtn[b&3]
		}
		t.pointer(t.btns, x, y)
	}
}

func (t *sixTerm) sgrMouse(p []int, press bool) {
	if len(p) < 3 {
		return
	}
	t.mu.Lock()
	pix := t.pixMouse
	t.mu.Unlock()
	x, y, in := t.point(p[1], p[2], pix)
	t.mouse(p[0], x, y, press, in)
}

func (t *sixTerm) x10Mouse(b, col, row int) {
	x, y, in := t.point(col, row, false)
	t.mouse(b, x, y, b&3 != 3, in)
}

// A DEC locator report: CSI event ; buttons ; row ; column ; page & w, in
// pixels as DECELR asked
func (t *sixTerm) locator(p []int) {
	ev := sixParam(p, 0, 0)
	if ev < 2 || ev > 7 || len(p) < 4 {
		return
	}
	x, y, in := t.point(p[3], p[2], true)
	bit := sixBtn[(ev-2)/2]
	if ev%2 == 0 {
		if !in {
			return
		}
		t.btns |= bit
	} else {
		t.btns &^= bit
	}
	t.pointer(t.btns, x, y)
}

// Ctrl-P on a terminal with ReGIS (a VT240, a VT340): a click where the
// user points. ReGIS shows a cross; the mouse or the arrow keys move it, and
// a mouse button or a key sends its place: the code of the button or the
// key, [x,y], CR. The terminal does nothing else meanwhile, so WRP sends
// no updates. Esc: no click.
func (t *sixTerm) startPick() bool {
	t.mu.Lock()
	ok, rows, cols := t.regis, t.rows, t.cols
	t.mu.Unlock()
	if !ok {
		return false
	}
	t.pick = t.pick[:0]
	t.pickOn.Store(true)
	t.restat.Store(true)
	// what to do, on the status line: in ReGIS text would be commands
	st := " Point: move the cross (mouse or arrows), click or press a key. Esc: no click"
	st = st[:min(len(st), cols-1)]
	t.write(fmt.Sprintf("\x1b[%d;1H\x1b[7m%-*s\x1b[0m\x1bP1pP[%d,%d]R(P(I))", rows, cols-1, st, t.pickAt[0], t.pickAt[1]))
	return true
}

var sixPickRE = regexp.MustCompile(`\[([0-9.]+),([0-9.]+)\]`)

// The buttons of a ReGIS report
var sixPickBtn = map[string]byte{"\x1b[241~": 0x01, "\x1b[243~": 0x02, "\x1b[245~": 0x04}

func (t *sixTerm) pickByte(x byte) {
	t.pick = append(t.pick, x)
	if x != '\r' && len(t.pick) < 64 {
		return
	}
	t.pickOn.Store(false)
	t.write("\x1b\\") // out of ReGIS
	vncPoke(t.c)
	s := string(t.pick)
	m := sixPickRE.FindStringSubmatchIndex(s)
	if m == nil || s[:m[0]] == "\x1b" { // no place, or Esc
		return
	}
	fx, _ := strconv.ParseFloat(s[m[2]:m[3]], 64)
	fy, _ := strconv.ParseFloat(s[m[4]:m[5]], 64)
	t.mu.Lock()
	vt240 := len(t.da) > 0 && t.da[0] == 62
	t.mu.Unlock()
	t.pickAt = [2]int{int(fx), int(fy)}
	if vt240 { // ReGIS has 480 rows, the VT240's screen 240
		fy /= 2
	}
	bit := sixPickBtn[s[:m[0]]]
	if bit == 0 {
		bit = 0x01 // a key, or the left button
	}
	x0, y0, in := t.point(int(fx)+1, int(fy)+1, true)
	if in {
		t.pointer(bit, x0, y0)
		t.pointer(0, x0, y0)
	}
}

// ---- the escape sequences of a terminal ----

const (
	psGround = iota
	psEsc
	psCSI
	psSS3
	psStr    // DCS, OSC ...: skipped until ST
	psStrEsc // an Esc in it
	psX10    // the 3 bytes of an X10 mouse report
)

type sixParser struct {
	st    int
	priv  byte
	par   []byte
	inter []byte
	x10b  []byte
	u8    []byte // the start of a UTF-8 letter
	u8n   int    // its length
	cr    bool
	key   func(ks uint32, mods int64)
	csi   func(priv byte, p []int, inter string, final byte)
	x10   func(b, col, row int)
}

func (p *sixParser) feed(x byte) {
	switch p.st {
	case psGround:
		p.ground(x)
	case psEsc:
		p.st = psGround
		switch x {
		case '[':
			p.csiStart()
		case 'O':
			p.st = psSS3
		case 'P', ']', 'X', '^', '_':
			p.st = psStr
		case 0x1b: // Esc Esc: the first one is the key
			p.key(0xFF1B, 0)
			p.st = psEsc
		default:
			if x >= 0x20 && x < 0x7f { // Esc and a letter: Alt (Meta) and the letter
				p.key(uint32(x), int64(chromedp.ModifierAlt))
			} else {
				p.key(0xFF1B, 0)
				p.ground(x)
			}
		}
	case psCSI:
		switch {
		case x >= '<' && x <= '?' && p.priv == 0 && len(p.par) == 0 && len(p.inter) == 0:
			p.priv = x
		case (x >= '0' && x <= '9') || x == ';' || x == ':':
			p.par = append(p.par, x)
		case x >= 0x20 && x <= 0x2f:
			p.inter = append(p.inter, x)
		case x >= 0x40 && x <= 0x7e:
			p.st = psGround
			if x == 'M' && p.priv == 0 && len(p.par) == 0 && len(p.inter) == 0 {
				p.st, p.x10b = psX10, p.x10b[:0]
				return
			}
			p.csiEnd(x)
		case x == 0x1b:
			p.st = psEsc
		case x == 0x18 || x == 0x1a: // CAN, SUB
			p.st = psGround
		}
	case psSS3:
		p.st = psGround
		p.ss3(x)
	case psStr:
		switch x {
		case 0x1b:
			p.st = psStrEsc
		case 0x07, 0x9c:
			p.st = psGround
		}
	case psStrEsc:
		p.st = psStr
		if x == '\\' {
			p.st = psGround
		}
	case psX10:
		p.x10b = append(p.x10b, x)
		if len(p.x10b) == 3 {
			p.st = psGround
			p.x10(int(p.x10b[0])-32, int(p.x10b[1])-32, int(p.x10b[2])-32)
		}
	}
}

// A lone Esc: the Esc key
func (p *sixParser) flushEsc() {
	if p.st == psEsc {
		p.st = psGround
		p.key(0xFF1B, 0)
	}
}

func (p *sixParser) csiStart() {
	p.st, p.priv, p.par, p.inter = psCSI, 0, p.par[:0], p.inter[:0]
}

// The end of a control sequence: a key, or a sequence for the terminal's code
func (p *sixParser) csiEnd(final byte) {
	par := sixParams(p.par)
	if p.priv == 0 && len(p.inter) == 0 {
		mods := sixMods(sixParam(par, 1, 0))
		switch {
		case final == '~' && sixTilde[sixParam(par, 0, 0)] != 0:
			p.key(sixTilde[sixParam(par, 0, 0)], mods)
			return
		case final == 'Z':
			p.key(0xFF09, int64(chromedp.ModifierShift))
			return
		case sixFinal[final] != 0:
			p.key(sixFinal[final], mods)
			return
		}
	}
	p.csi(p.priv, par, string(p.inter), final)
}

func sixParams(b []byte) []int {
	if len(b) == 0 {
		return nil
	}
	f := strings.FieldsFunc(string(b), func(r rune) bool { return r == ';' || r == ':' })
	p := make([]int, 0, len(f))
	for _, s := range f {
		n, _ := strconv.Atoi(s)
		p = append(p, n)
	}
	return p
}

func (p *sixParser) letter(r rune) {
	if r < 0x100 {
		p.key(uint32(r), 0)
	} else {
		p.key(0x01000000+uint32(r), 0)
	}
}

func (p *sixParser) ground(x byte) {
	if p.u8n > 0 {
		if x >= 0x80 && x <= 0xbf {
			p.u8 = append(p.u8, x)
			if len(p.u8) == p.u8n {
				p.u8n = 0
				if r, _ := utf8.DecodeRune(p.u8); r != utf8.RuneError {
					p.letter(r)
				} else {
					for _, c := range p.u8 {
						p.letter(rune(c))
					}
				}
			}
			return
		}
		p.u8n = 0
		for _, c := range p.u8 { // not UTF-8: the bytes were Latin-1
			p.letter(rune(c))
		}
	}
	cr := p.cr
	p.cr = false
	switch {
	case x == 0x1b:
		p.st = psEsc
	case x == '\r':
		p.cr = true
		p.key(0xFF0D, 0)
	case x == '\n':
		if !cr { // telnet sends Return as CR LF, or CR NUL
			p.key(0xFF0D, 0)
		}
	case x == '\t':
		p.key(0xFF09, 0)
	case x == 0x08 || x == 0x7f:
		p.key(0xFF08, 0)
	case x == 0x11 || x == 0x13: // XON, XOFF: flow control, not keys
	case x >= 1 && x <= 26:
		p.key(uint32('a'+x-1), modCtrl)
	case x < 0x20:
	case x < 0x7f:
		p.key(uint32(x), 0)
	case x == 0x9b: // 8-bit controls, as a VT340 may send them
		p.csiStart()
	case x == 0x8f:
		p.st = psSS3
	case x == 0x90 || x == 0x98 || x == 0x9d || x == 0x9e || x == 0x9f:
		p.st = psStr
	case x < 0xa0:
	case x >= 0xc2 && x <= 0xf4:
		p.u8, p.u8n = append(p.u8[:0], x), 2
		if x >= 0xe0 {
			p.u8n = 3
		}
		if x >= 0xf0 {
			p.u8n = 4
		}
	default:
		p.letter(rune(x))
	}
}

// SS3: the arrows and PF1 to PF4 in application mode, and the keypad
func (p *sixParser) ss3(x byte) {
	switch {
	case sixFinal[x] != 0:
		p.key(sixFinal[x], 0)
	case x == 'M':
		p.key(0xFF0D, 0)
	case x >= 'p' && x <= 'y':
		p.key(uint32('0'+x-'p'), 0)
	case x >= 'j' && x <= 'o':
		p.key(uint32("*+,-./"[x-'j']), 0)
	}
}

// ---- the screen ----

// The 16 VGA colors, with white in register 0 and black in 7
var sixPal16 = [][3]uint8{
	{255, 255, 255}, {128, 0, 0}, {0, 128, 0}, {128, 128, 0},
	{0, 0, 128}, {128, 0, 128}, {0, 128, 128}, {0, 0, 0},
	{128, 128, 128}, {255, 0, 0}, {0, 255, 0}, {255, 255, 0},
	{0, 0, 255}, {255, 0, 255}, {0, 255, 255}, {192, 192, 192},
}

var (
	sixPal2   = [][3]uint8{{255, 255, 255}, {0, 0, 0}}
	sixRegs2  = []int{0, 7}
	sixPal216 [][3]uint8
	sixRegsN  []int
	sixLUT16  []byte // 15-bit color to the nearest of sixPal16
)

func init() {
	for i := 0; i < 216; i++ {
		sixPal216 = append(sixPal216, [3]uint8{uint8(i / 36 * 51), uint8(i / 6 % 6 * 51), uint8(i % 6 * 51)})
	}
	for i := 0; i < 256; i++ {
		sixRegsN = append(sixRegsN, i)
	}
	// the nearest in CIELAB: in RGB orange is as near to olive as to red
	var lab [16][3]float64
	for j, c := range sixPal16 {
		lab[j] = sixLab(int(c[0]), int(c[1]), int(c[2]))
	}
	sixLUT16 = make([]byte, 1<<15)
	for i := range sixLUT16 {
		l := sixLab(i>>10<<3|4, i>>5&31<<3|4, i&31<<3|4)
		best, bd := 0, math.MaxFloat64
		for j, c := range lab {
			dl, da, db := l[0]-c[0], l[1]-c[1], l[2]-c[2]
			if d := dl*dl + da*da + db*db; d < bd {
				best, bd = j, d
			}
		}
		sixLUT16[i] = byte(best)
	}
}

// sRGB to CIELAB (D65)
func sixLab(r, g, b int) [3]float64 {
	lin := func(v int) float64 {
		c := float64(v) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	rl, gl, bl := lin(r), lin(g), lin(b)
	x := (0.4124*rl + 0.3576*gl + 0.1805*bl) / 0.95047
	y := 0.2126*rl + 0.7152*gl + 0.0722*bl
	z := (0.0193*rl + 0.1192*gl + 0.9505*bl) / 1.08883
	f := func(t float64) float64 {
		if t > 0.008856 {
			return math.Cbrt(t)
		}
		return 7.787*t + 16.0/116
	}
	fx, fy, fz := f(x), f(y), f(z)
	return [3]float64{116*fy - 16, 500 * (fx - fy), 200 * (fy - fz)}
}

// The palette of colors, and the register of each. In 2 colors black is
// in register 7 (a VT340's letters), if the terminal has 8.
func sixPalette(colors, regs int) ([][3]uint8, []int) {
	switch colors {
	case 16:
		return sixPal16, sixRegsN
	case 216:
		return sixPal216, sixRegsN
	}
	if regs < 8 {
		return sixPal2, sixRegsN
	}
	return sixPal2, sixRegs2
}

// The picture as color numbers of the palette
func sixQuant(img *image.RGBA, colors int, idx []byte) {
	switch colors {
	case 2:
		g := toBW(img, bwMode(*defDither, bwPics))
		for i, v := range g.Pix {
			idx[i] = 0
			if v < 128 {
				idx[i] = 1
			}
		}
	default:
		sixQuantEdge(img, idx, colors)
	}
}

// The nearest color: of the 16 (CIELAB, from the table), or of the 216 web
// colors. But at an edge (text, a line), a pixel gets the most common color
// of its side (dark or light) around it. The soft pixels of text are blends,
// and the nearest color to a blend is often a third color. And the
// screencast is JPEG, with its colors at half the resolution: next to black
// text, orange is grayer. With no third colors the sixels are smaller too.
func sixQuantEdge(img *image.RGBA, idx []byte, colors int) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	lum := make([]int16, w*h)
	q := make([]byte, w*h)
	for i := range q {
		p := img.Pix[i*4:]
		if colors == 16 {
			q[i] = sixLUT16[int(p[0]>>3)<<10|int(p[1]>>3)<<5|int(p[2]>>3)]
		} else {
			q[i] = byte((int(p[0])+25)/51*36 + (int(p[1])+25)/51*6 + (int(p[2])+25)/51)
		}
		lum[i] = int16((int(p[0])*299 + int(p[1])*587 + int(p[2])*114) / 1000)
	}
	var votes [256]int
	var seen []byte
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := y*w + x
			lo, hi := lum[i], lum[i]
			for yy := max(y-1, 0); yy <= min(y+1, h-1); yy++ {
				for xx := max(x-1, 0); xx <= min(x+1, w-1); xx++ {
					lo, hi = min(lo, lum[yy*w+xx]), max(hi, lum[yy*w+xx])
				}
			}
			idx[i] = q[i]
			if hi-lo < bwEdge {
				continue
			}
			mid := (lo + hi) / 2
			dark := lum[i] < mid
			seen = seen[:0]
			for yy := max(y-2, 0); yy <= min(y+2, h-1); yy++ {
				for xx := max(x-2, 0); xx <= min(x+2, w-1); xx++ {
					if j := yy*w + xx; (lum[j] < mid) == dark {
						if votes[q[j]] == 0 {
							seen = append(seen, q[j])
						}
						votes[q[j]]++
					}
				}
			}
			for _, c := range seen {
				if votes[c] > votes[idx[i]] {
					idx[i] = c
				}
			}
			for _, c := range seen {
				votes[c] = 0
			}
		}
	}
}

// The parts of the screen to draw again: rects on whole cells. all: one
// rect of all of it, if anything changed.
func sixDirty(idx, prev []byte, w, h, cw, ch int, all bool) []image.Rectangle {
	if prev == nil {
		return []image.Rectangle{image.Rect(0, 0, w, h)}
	}
	var out []image.Rectangle
	var cur image.Rectangle // the strip that grows
	for y0 := 0; y0 < h; y0 += ch {
		y1 := min(y0+ch, h)
		x0, x1 := w, 0
		for y := y0; y < y1; y++ {
			a, b := idx[y*w:(y+1)*w], prev[y*w:(y+1)*w]
			if bytes.Equal(a, b) {
				continue
			}
			l := 0
			for a[l] == b[l] {
				l++
			}
			r := w
			for a[r-1] == b[r-1] {
				r--
			}
			x0, x1 = min(x0, l), max(x1, r)
		}
		if x0 >= x1 { // this row is the same
			if !cur.Empty() {
				out = append(out, cur)
				cur = image.Rectangle{}
			}
			continue
		}
		x0 = x0 / cw * cw
		x1 = min((x1+cw-1)/cw*cw, w)
		r := image.Rect(x0, y0, x1, y1)
		if cur.Empty() {
			cur = r
		} else {
			cur = cur.Union(r)
		}
	}
	if !cur.Empty() {
		out = append(out, cur)
	}
	if all && len(out) > 0 {
		return []image.Rectangle{image.Rect(0, 0, w, h)}
	}
	return out
}

// One sixel image: the part r of idx (w pixels a row). P1 9 and the
// raster attributes 1;1: square pixels (a VT340 honors both). P2 1: a pixel
// that no color sets stays as it is. Each band of 6 rows starts with its most
// common color in one run, and the other colors draw on it.
func sixImage(b *bytes.Buffer, idx []byte, w int, r image.Rectangle, pal [][3]uint8, regs []int) {
	rw := r.Dx()
	fmt.Fprintf(b, "\x1bP9;1;0q\"1;1;%d;%d", rw, r.Dy())
	var used [256]bool
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for _, c := range idx[y*w+r.Min.X : y*w+r.Max.X] {
			used[c] = true
		}
	}
	for c, u := range used {
		if u {
			p := pal[c]
			fmt.Fprintf(b, "#%d;2;%d;%d;%d", regs[c], (int(p[0])*100+127)/255, (int(p[1])*100+127)/255, (int(p[2])*100+127)/255)
		}
	}
	var cnt [256]int
	var slot [256]int
	var bits [][]byte
	var present []byte
	for y0 := r.Min.Y; y0 < r.Max.Y; y0 += 6 {
		n := min(6, r.Max.Y-y0)
		present = present[:0]
		for k := 0; k < n; k++ {
			for x, c := range idx[(y0+k)*w+r.Min.X : (y0+k)*w+r.Max.X] {
				if cnt[c] == 0 {
					slot[c] = len(present)
					present = append(present, c)
					if len(bits) < len(present) {
						bits = append(bits, make([]byte, rw))
					}
					clear(bits[slot[c]][:rw])
				}
				cnt[c]++
				bits[slot[c]][x] |= 1 << k
			}
		}
		fill := present[0]
		for _, c := range present {
			if cnt[c] > cnt[fill] {
				fill = c
			}
		}
		if y0 > r.Min.Y {
			b.WriteByte('-')
		}
		fmt.Fprintf(b, "#%d", regs[fill])
		sixRun(b, rw, 63+byte(1<<n-1))
		for _, c := range present {
			if c != fill {
				fmt.Fprintf(b, "$#%d", regs[c])
				row := bits[slot[c]][:rw]
				end := rw
				for end > 0 && row[end-1] == 0 {
					end--
				}
				for i := 0; i < end; {
					j := i + 1
					for j < end && row[j] == row[i] {
						j++
					}
					sixRun(b, j-i, 63+row[i])
					i = j
				}
			}
			cnt[c] = 0
		}
	}
	b.WriteString("\x1b\\")
}

// n sixels of ch: a run of more than 3 as !n
func sixRun(b *bytes.Buffer, n int, ch byte) {
	if n > 3 {
		fmt.Fprintf(b, "!%d%c", n, ch)
		return
	}
	for ; n > 0; n-- {
		b.WriteByte(ch)
	}
}

func (t *sixTerm) writer() {
	for {
		select {
		case <-t.quit:
			return
		case <-t.c.done:
			return
		case <-t.c.poke:
		}
		t.update()
	}
}

// Send the terminal what changed: the picture, the status line
func (t *sixTerm) update() {
	t.mu.Lock()
	if t.pickOn.Load() || t.fencePend && time.Since(t.fenceSent) < sixFenceTO {
		t.mu.Unlock()
		return // the terminal draws the last update; its answer pokes again
	}
	t.fencePend = false
	pw, ph, cw, ch, rows, cols := t.pw, t.ph, t.cw, t.ch, t.rows, t.cols
	colors, full, xt, dsr, nregs := t.colors, t.full, t.xt, t.dsr, t.regs
	t.mu.Unlock()

	vncSrv.Lock()
	img, seq, fw, fh := vncSrv.frameImg, vncSrv.seq, vncSrv.fw, vncSrv.fh
	bar, barSeq, barW := vncSrv.barImg, vncSrv.barSeq, vncSrv.barW
	menu := vncSrv.menu
	vw, vh := vncSrv.vw, vncSrv.vh
	vncSrv.Unlock()

	var b bytes.Buffer
	menuKey := fmt.Sprint(menu.open, menu.x, menu.y, menu.items)
	if img != nil && fw == pw && fh == ph-vncChromeH && vw == pw && vh == ph && barW == pw && bar != nil &&
		(full || seq != t.sentSeq || barSeq != t.sentBar || menuKey != t.sentMenu) {
		if t.comp == nil || t.comp.Bounds().Dx() != pw || t.comp.Bounds().Dy() != ph {
			t.comp = image.NewRGBA(image.Rect(0, 0, pw, ph))
			t.prev, t.idx = nil, make([]byte, pw*ph)
		}
		draw.Draw(t.comp, image.Rect(0, 0, pw, vncChromeH), bar, image.Point{}, draw.Src)
		page := img
		if menu.open { // the menu goes on a copy: the frame is shared
			t.page = vncLetterbox(t.page, img, fw, fh)
			vncDrawMenu(t.page, menu)
			page = t.page
		}
		draw.Draw(t.comp, image.Rect(0, vncChromeH, pw, ph), page, image.Point{}, draw.Src)
		if full {
			t.prev = nil
		}
		sixQuant(t.comp, colors, t.idx)
		pal, regs := sixPalette(colors, nregs)
		for _, r := range sixDirty(t.idx, t.prev, pw, ph, cw, ch, xt) {
			fmt.Fprintf(&b, "\x1b[%d;%dH", r.Min.Y/ch+1, r.Min.X/cw+1)
			sixImage(&b, t.idx, pw, r, pal, regs)
		}
		if t.prev == nil {
			t.prev = make([]byte, pw*ph)
		}
		t.prev, t.idx = t.idx, t.prev
		t.sentSeq, t.sentBar, t.sentMenu = seq, barSeq, menuKey
		if full { // after a clear (a new size), the status line again
			t.statusShown = ""
		}
		t.mu.Lock()
		t.full = false
		t.mu.Unlock()
	}
	pic := b.Len()
	if t.restat.Swap(false) {
		t.statusShown = ""
	}
	t.mu.Lock()
	if pic > 0 {
		t.lastBytes = pic
	}
	st := t.statusText(colors, cols, t.regis)
	t.mu.Unlock()
	if st != t.statusShown && (pic > 0 || time.Since(t.statusAt) >= sixStatTO || t.statusShown == "") {
		fmt.Fprintf(&b, "\x1b[%d;1H\x1b[7m%s\x1b[0m", rows, st)
		t.statusShown, t.statusAt = st, time.Now()
	}
	if b.Len() == 0 {
		return
	}
	if pic > 0 && dsr {
		b.WriteString("\x1b[5n")
		t.mu.Lock()
		t.fencePend, t.fenceSent = true, time.Now()
		t.mu.Unlock()
		time.AfterFunc(sixFenceTO, func() { vncPoke(t.c) })
	}
	t.send(b.String())
}

// The status line: the keys, the colors and the last update. Callers hold t.mu.
func (t *sixTerm) statusText(colors, cols int, regis bool) string {
	s := fmt.Sprintf(" ^L address  ^K colors (%d)  ^D quit", colors)
	if regis {
		s = fmt.Sprintf(" ^L address  ^P point  ^K colors (%d)  ^D quit", colors)
	}
	if t.lastBytes > 0 {
		s += fmt.Sprintf("   last picture %.1f KB", float64(t.lastBytes)/1024)
		if t.lastTime > 0 {
			s += fmt.Sprintf(" in %.1f s", t.lastTime.Seconds())
		}
	}
	if t.note != "" {
		s += "   " + t.note
	}
	n := cols - 1 // not the last column: the terminal could scroll
	if len(s) > n {
		s = s[:max(n, 0)]
	}
	return s + strings.Repeat(" ", max(n-len(s), 0))
}
