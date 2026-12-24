package main

// Live updates for Archaic: the parts of the page's picture that changed.
//
// A page changes after WRP made its picture: a clock, a typed letter, a
// menu that opens, a picture that comes late. A whole page kept for
// slices (sl=1, as a GIF page) stays in the browser, in the viewport the
// picture was made in. So WRP can look at it again, and tell the client
// which parts are not as the client has them. An old browser can't use
// this: it has no way to ask. Archaic draws the pixels itself, and asks.
//
// Versions. The kept page has a version, which counts up each time WRP
// finds a change. A tile of the page (liveTile x liveTile pixels) knows
// the version of its last change. The answer of a slice names the page's
// version when its rows were read (X-Wrp-Ver). So WRP keeps nothing for
// a client: the client says what it has.
//
// The question, a long poll:
//
//	GET /img/SEQ.gif?y=Y&h=H&since=V&d=D
//
// "What changed in rows Y up to Y+H since version V?" D says how the
// client keeps the slice: 1, a bit a pixel, or 8, a byte (a color number
// of the page's colors). With no D: 1 for a black and white page. WRP
// answers when it has a change, or after liveHold with "nothing". The
// client then asks again. A client that closes the connection (a click,
// a key, a scroll to other slices) ends the question.
//
// With &w=MS the client waits MS milliseconds at most: WRP then says
// "nothing" when it saw no sign of a change in that time. A client asks
// so in a drag (mouse.go): the pointer's next place waits for the answer.
//
// The answer (Content-Type application/x-wrp-live):
//
//	"ABU1"          4 bytes
//	what            1 byte:
//	                'u' rectangles follow
//	                'n' nothing changed
//	                's' too much changed: get the slices again
//	                'p' the page is not the one of the picture (a new
//	                    page, or a new height): get WRP's picture again
//	                'x' no live updates for this picture
//	version         4 bytes, the high byte first: the rows asked for are
//	                at this version, once the rectangles are in
//	rectangles      2 bytes: how many
//
// then each rectangle:
//
//	x               2 bytes
//	y               4 bytes: its first row on the page
//	width, height   2 bytes each
//	type            1 byte: '1' 1 bit a pixel, ABM's rows and tokens
//	                (abm.go); '8' a byte a pixel, AB8's (ab8.go), the
//	                colors are the slice's
//	length          3 bytes: the packed rows
//	the rows        packed
//
// x is a multiple of liveTile, so a rectangle of 1-bit pixels is whole
// bytes. A rectangle is at most liveRectMax bytes when unpacked: the
// client unpacks it in a buffer of that size. The rows are always in the
// type that is fast to decode: a small rectangle gives ABM3 nothing to
// learn from. When the rectangles are as many bytes as the rows are as a
// slice (in the type the client asks for), the answer is 's'.
//
// How WRP knows that something changed. Chrome's screencast sends a frame
// when the page draws something new. WRP asks for very small frames
// (liveCastPx), and does not look at them: a frame is the sign. Then it
// takes a screenshot of only the rows asked for (50 to 80 ms, also on a
// page of 20000 rows), makes their colors as the page's (the same bands
// and margins as pageconv.go, so the same pixels where nothing changed),
// and compares the tiles. A frame is acknowledged only when a client
// waits: with no client, Chrome sends no more of them. Rows below the
// browser's viewport (a page with 100vh parts, see fullHeight) give no
// sign: there, and in case a sign is lost, WRP looks again from time to
// time (liveFallback). Keys that a client types (/keys) are a sign too.
//
// WRP's own screenshot can make a frame: Chrome draws rows again for it.
// Such a frame comes about 0.1 s after the screenshot, and would start
// the next look, and that the next. So a frame that comes during a
// screenshot, or within liveEcho after it, is no sign. A change of the
// page in that short time would be lost: for it, WRP looks once more
// liveRecheck later.
//
// Blinkers. A text caret goes on and off twice a second, and so does a
// "live" dot. Each would be an update, for nothing. A tile that goes back
// to the pixels it had before its last change is a flip. The first flip
// goes out (a menu that opens and closes). From the second one in a row,
// the tile is a blinker: WRP then sends a flip of it only liveBlink after
// the last one. A change to other pixels (a typed letter) goes out at
// once, and the tile is no blinker again. What the client does itself is
// no blinker's work: for liveAct after its key or mouse event, a flip
// goes out as any change. A box dragged forth and back flips its tiles
// too: held back, their old pixels stayed on the client's screen until
// the next look, 10 s later.
//
// Slow clients. WRP measures a client by what it does: the time from the
// start of an answer to the client's next question is the time the
// client needs to get the answer, draw it, and connect again. The client
// needs no clock. WRP lets its answers use at most liveShare of the
// client's time: a client that needed 2 s for an update gets the next
// one 2 s after its question at the soonest, with the page as it then is.
// The first answers do not wait (liveBurst), so a typed letter shows at
// once. Nor do the answers in a drag or after a key (liveHand): the user
// asked for them. WRP cannot see all of the user's pauses (live updates
// off and on), and a pause looks like slow work: so no answer waits
// longer than liveWaitMax.
//
// Not with -vnc or -sixel: they have the viewport, and the screencast.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	liveTile      = 32                     // a tile's width and height: a divisor of bandRows, a multiple of 8
	liveRectMax   = 32768                  // the bytes of a rectangle, unpacked, at most
	liveHold      = 50 * time.Second       // a question with no change gets "nothing" after this
	liveFallback  = 10 * time.Second       // a look at the page with no sign of a change
	liveBlind     = 2 * time.Second        // the same, when rows of the page are below the viewport
	liveQuiet     = 80 * time.Millisecond  // after a sign: no look until the page is still this long,
	liveSettle    = 300 * time.Millisecond //  or this long has passed
	liveBlink     = 5 * time.Second        // a blinker's flips are this far apart
	liveAct       = 2 * time.Second        // this long after the client's key or mouse event, no tile is a blinker
	liveEcho      = 250 * time.Millisecond // a frame this soon after WRP's screenshot comes from it
	liveRecheck   = 1500 * time.Millisecond
	liveCastPx    = 64              // the screencast's frames: as small as this
	liveShare     = 0.5             // the part of a client's time that the answers may take
	liveBurst     = 2.0             // seconds of answers that do not wait
	liveWaitMax   = 5 * time.Second // an answer waits this long at most
	liveSliceMin  = 1024            // an answer of fewer bytes is not compared with the slice
	liveVerHeader = "X-Wrp-Ver"
	liveType      = "application/x-wrp-live"
	liveMagic     = "ABU1"
)

var _ = [1]int{}[bandRows%liveTile+liveTile%8]

type livePage struct {
	conv   *pageConv
	ctx    context.Context // the tab the picture is of
	name   string          // for the log
	cssW   int64           // the picture's width and height in CSS px
	cssH   int64
	zoom   float64
	unit   int64        // this many CSS px are a whole number of pixels: a screenshot starts and ends at a multiple
	vw, vh int64        // the viewport when the picture was made, and
	ch     int64        //  the page's height (CSS px),
	loader cdp.LoaderID //  and its document
	blind  bool         // rows of the picture are below the viewport: no sign of a change there
	tw     int          // tiles in a row

	mu  sync.Mutex // one look at the page at a time
	chk []uint64   // for each band: seq when it was looked at last

	px    sync.RWMutex // the kept page's pixels (conv.out), ver and what is for each tile:
	ver   uint32       // counts the looks that found a change
	tver  []uint32     // ver at its last change
	prev  []uint64     // the hash of its pixels before its last change, 0: it did not change yet
	flips []uint8      // how many times in a row it changed back to them
	last  []time.Time  // when its last flip went out

	act    atomic.Int64  // when the client last did something on the page (a key, a mouse event), in ms
	seq    atomic.Uint64 // counts the signs of a change
	sig    chan struct{} // a sign came
	ack    atomic.Int64  // the screencast frame to acknowledge, or -1
	cast   atomic.Bool   // the screencast runs
	inShot atomic.Bool   // a screenshot is on its way
	shotAt atomic.Int64  // when the last one came, in ms
	reDue  atomic.Bool   // a look for liveRecheck is due
	byRe   atomic.Bool   // the next look is that one,
	noRe   atomic.Bool   //  and the last screenshot was for it: no other one after it
	off    atomic.Bool   // no live updates: a screenshot did not fit the picture
	dead   chan struct{} // closed: the page is gone, or WRP makes a new picture
	once   sync.Once
	unhear context.CancelFunc
}

// newLivePage: live updates for the page kept in c, a picture of cssW x
// cssH CSS px at zoom, which the tab of ctx shows now. nil if this WRP
// has none (-vnc, -sixel), or the tab does not answer. The caller has
// browserMu.
func newLivePage(ctx context.Context, c *pageConv, cssW, cssH int64, zoom float64) *livePage {
	if vncOn() || ctx == nil || c == nil || c.w <= 0 || c.h <= 0 {
		return nil
	}
	nb := (c.h + bandRows - 1) / bandRows
	lp := &livePage{
		conv: c, ctx: ctx, name: c.name, cssW: cssW, cssH: cssH, zoom: zoom, unit: liveUnit(zoom),
		tw:  (c.w + liveTile - 1) / liveTile,
		chk: make([]uint64, nb), ver: 1,
		sig: make(chan struct{}, 1), dead: make(chan struct{}),
	}
	nt := lp.tw * ((c.h + liveTile - 1) / liveTile)
	lp.tver, lp.prev, lp.flips, lp.last = make([]uint32, nt), make([]uint64, nt), make([]uint8, nt), make([]time.Time, nt)
	lp.seq.Store(1)
	lp.ack.Store(-1)
	err := vncRun(ctx, vncActTO, af(func(ctx context.Context) error {
		m, err := layout(ctx)
		if err != nil {
			return err
		}
		lp.vw, lp.vh = int64(m.CSSVisualViewport.ClientWidth), int64(m.CSSVisualViewport.ClientHeight)
		lp.ch = int64(math.Ceil(m.CSSContentSize.Height))
		lp.loader = loaderID(ctx)
		return nil
	}))
	if err != nil || lp.loader == "" {
		log.Printf("%s No live updates: %v\n", c.name, err)
		return nil
	}
	lp.blind = cssH > lp.vh
	lctx, cancel := context.WithCancel(ctx)
	lp.unhear = cancel
	chromedp.Listen(lctx, func(ev any) {
		e, ok := ev.(*page.EventScreencastFrame)
		if !ok {
			return
		}
		lp.ack.Store(e.SessionID)
		if lp.inShot.Load() || time.Now().UnixMilli()-lp.shotAt.Load() < liveEcho.Milliseconds() {
			go lp.ackFrame() // WRP's own screenshot made it
			if !lp.noRe.Load() && lp.reDue.CompareAndSwap(false, true) {
				time.AfterFunc(liveRecheck, func() {
					lp.reDue.Store(false)
					lp.byRe.Store(true)
					lp.sign()
				})
			}
			return
		}
		lp.sign()
	})
	return lp
}

// sign: something changed on the page, or may have: the next look takes
// a new picture
func (lp *livePage) sign() {
	lp.seq.Add(1)
	select {
	case lp.sig <- struct{}{}:
	default:
	}
}

// liveUnit: the fewest CSS px that are a whole number of pixels at zoom
// (1.1: 10, they are 11 pixels). A screenshot that starts at a multiple
// starts at a whole pixel, as the parts of captureTall do.
func liveUnit(zoom float64) int64 {
	for u := int64(1); u < 100; u++ {
		if d := float64(u) * zoom; math.Abs(d-math.Round(d)) < 1e-6 {
			return u
		}
	}
	return 100
}

// kill: the page is gone. Its questions end with "page new". It reports
// whether the screencast runs for it.
func (lp *livePage) kill() bool {
	lp.once.Do(func() {
		close(lp.dead)
		lp.unhear()
	})
	return lp.cast.Swap(false)
}

func (lp *livePage) gone() bool {
	select {
	case <-lp.dead:
		return true
	default:
		return false
	}
}

// ackFrame acknowledges the screencast's last frame, so that Chrome sends
// the next one when the page changes again
func (lp *livePage) ackFrame() {
	if id := lp.ack.Swap(-1); id >= 0 && !lp.gone() {
		vncRun(lp.ctx, vncActTO, cmd(page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: id}))
	}
}

var errLiveGone = errors.New("the page is not the one of the picture")

// shot takes a screenshot of pixel rows t0 up to t1 of the page as it is
// now. The picture it returns starts at pixel row d0 of the page, at or
// above t0. errLiveGone: the tab shows another page, or the page has
// another size. It starts the screencast, if it does not run.
func (lp *livePage) shot(t0, t1 int) (img image.Image, d0 int, err error) {
	u := float64(lp.unit)
	y0 := int64(math.Floor(float64(t0)/lp.zoom/u) * u)
	y1 := min(int64(math.Ceil(float64(t1)/lp.zoom/u)*u), lp.cssH)
	d0 = int(math.Round(float64(y0) * lp.zoom))
	var b []byte
	browserMu.Lock()
	defer browserMu.Unlock()
	if lp.gone() || lp.ctx != brCtx() || tabGone(lp.ctx) {
		return nil, 0, errLiveGone
	}
	err = vncRun(lp.ctx, vncTabTO, af(func(ctx context.Context) error {
		if loaderID(ctx) != lp.loader {
			return errLiveGone
		}
		m, err := layout(ctx)
		if err != nil {
			return err
		}
		if int64(m.CSSVisualViewport.ClientWidth) != lp.vw || int64(m.CSSVisualViewport.ClientHeight) != lp.vh ||
			int64(math.Ceil(m.CSSContentSize.Height)) != lp.ch {
			return errLiveGone
		}
		if !lp.cast.Load() {
			_, err := chromedp.Call(ctx, page.StartScreencast, page.StartScreencastParams{
				Format: page.StartScreencastFormatJpeg, Quality: new(int64(10)),
				MaxWidth: liveCastPx, MaxHeight: liveCastPx, EveryNthFrame: 1})
			if err != nil {
				return err
			}
			lp.cast.Store(true)
		}
		if id := lp.ack.Swap(-1); id >= 0 {
			if _, err := chromedp.Call(ctx, page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: id}); err != nil {
				return err
			}
		}
		lp.inShot.Store(true)
		r, err := chromedp.Call(ctx, page.CaptureScreenshot, page.CaptureScreenshotParams{
			FromSurface: new(true), CaptureBeyondViewport: new(lp.blind),
			Clip: &page.Viewport{Y: float64(y0), Width: float64(lp.cssW), Height: float64(y1 - y0), Scale: 1}})
		lp.shotAt.Store(time.Now().UnixMilli())
		lp.inShot.Store(false)
		if err != nil {
			return err
		}
		b = r.Data
		return nil
	}))
	if err != nil {
		return nil, 0, err
	}
	img, err = png.Decode(bytes.NewReader(b))
	return img, d0, err
}

// look takes a new picture of the bands that have rows y up to y+h, if a
// sign of a change came since it looked at them, and puts the tiles that
// changed into the kept page. It returns how many tiles changed.
func (lp *livePage) look(y, h int) (int, error) {
	c := lp.conv
	k0, k1 := y/bandRows, (y+h-1)/bandRows
	lp.mu.Lock()
	defer lp.mu.Unlock()
	seq := lp.seq.Load()
	fresh := lp.cast.Load()
	for k := k0; k <= k1 && fresh; k++ {
		fresh = lp.chk[k] == seq
	}
	if fresh {
		return 0, nil
	}
	lp.noRe.Store(lp.byRe.Swap(false))
	c.need(k0, k1) // the page's own bands, if no slice asked for them yet
	// the bands with their margins, as band() makes them: a band above,
	// so that the new picture's bands start where the page's do
	t0 := max(0, (k0-1)*bandRows)
	t1 := min(c.h, (k1+1)*bandRows+bandMargin)
	img, d0, err := lp.shot(t0, t1)
	if err != nil {
		return 0, err
	}
	if b := img.Bounds(); b.Dx() != c.w || d0 > t0 || d0+b.Dy() < t1 {
		lp.off.Store(true)
		return 0, fmt.Errorf("a screenshot of rows %d to %d is %dx%d from row %d: it does not fit the picture (%dx%d)",
			t0, t1, b.Dx(), b.Dy(), d0, c.w, c.h)
	}
	t := newPageConv(subRows(img, t0-d0, t1-d0), c.n, c.dither)
	t.once.Do(func() { t.out = image.NewPaletted(image.Rect(0, 0, t.w, t.h), c.out.Palette) })
	j0 := k0 - t0/bandRows
	t.need(j0, j0+k1-k0)
	end := min((k1+1)*bandRows, c.h)
	n := 0
	now := time.Now()
	acting := now.UnixMilli()-lp.act.Load() < liveAct.Milliseconds() // the client's own doing: no blinker
	lp.px.Lock()
	nv := lp.ver + 1
	for ya := k0 * bandRows; ya < end; ya += liveTile {
		yb := min(ya+liveTile, end)
		for tx := 0; tx < lp.tw; tx++ {
			xa, xb := tx*liveTile, min((tx+1)*liveTile, c.w)
			diff := false
			for r := ya; r < yb && !diff; r++ {
				diff = !bytes.Equal(c.out.Pix[r*c.out.Stride+xa:r*c.out.Stride+xb],
					t.out.Pix[(r-t0)*t.out.Stride+xa:(r-t0)*t.out.Stride+xb])
			}
			if !diff {
				continue
			}
			i := ya/liveTile*lp.tw + tx
			was := liveHash(c.out, xa, xb, ya, yb, 0)
			if !acting && liveHash(t.out, xa, xb, ya, yb, t0) == lp.prev[i] { // a flip
				if lp.flips[i] >= 1 && now.Sub(lp.last[i]) < liveBlink {
					continue // a blinker: later
				}
				lp.flips[i] = min(lp.flips[i]+1, 200)
				lp.last[i] = now
			} else {
				lp.flips[i] = 0
			}
			lp.prev[i] = was
			for r := ya; r < yb; r++ {
				copy(c.out.Pix[r*c.out.Stride+xa:r*c.out.Stride+xb],
					t.out.Pix[(r-t0)*t.out.Stride+xa:(r-t0)*t.out.Stride+xb])
			}
			lp.tver[i] = nv
			n++
		}
	}
	if n > 0 {
		lp.ver = nv
	}
	lp.px.Unlock()
	for k := k0; k <= k1; k++ {
		lp.chk[k] = seq
	}
	return n, nil
}

// liveHash: a hash of columns xa up to xb of rows ya up to yb of p, whose
// first row is row t0; never 0
func liveHash(p *image.Paletted, xa, xb, ya, yb, t0 int) uint64 {
	h := uint64(14695981039346656037)
	for r := ya; r < yb; r++ {
		for _, b := range p.Pix[(r-t0)*p.Stride+xa : (r-t0)*p.Stride+xb] {
			h = (h ^ uint64(b)) * 1099511628211
		}
	}
	return h | 1
}

// rows: rows y up to y+h of the kept page, as a picture of its own, and
// the page's version that they are of
func (lp *livePage) rows(y, h int) (image.Image, uint32) {
	i := lp.conv.rows(y, h)
	p, ok := i.(*image.Paletted)
	if !ok {
		return nil, 0
	}
	lp.px.RLock()
	defer lp.px.RUnlock()
	return liveCopy(p, p.Rect), lp.ver
}

// liveCopy: the part r of p, as a picture of its own that starts at 0,0
func liveCopy(p *image.Paletted, r image.Rectangle) *image.Paletted {
	o := image.NewPaletted(image.Rect(0, 0, r.Dx(), r.Dy()), p.Palette)
	for y := 0; y < r.Dy(); y++ {
		s := (r.Min.Y-p.Rect.Min.Y+y)*p.Stride + r.Min.X - p.Rect.Min.X
		copy(o.Pix[y*o.Stride:y*o.Stride+r.Dx()], p.Pix[s:s+r.Dx()])
	}
	return o
}

// liveRects: the tiles of rows y up to y+h that changed after version
// since, as rectangles. Tiles side by side are one rectangle, and so are
// rectangles one under the other that are as wide. A rectangle has only
// rows asked for, and at most liveRectMax bytes (depth 1: a bit a pixel,
// else a byte).
func liveRects(tver []uint32, tw, w, y, h int, since uint32, depth int) []image.Rectangle {
	type run struct{ x0, x1 int }
	var rs []image.Rectangle
	open := map[run]int{} // a run of the tile row above: its rectangle
	for ty := y / liveTile; ty*liveTile < y+h; ty++ {
		ya, yb := max(ty*liveTile, y), min((ty+1)*liveTile, y+h)
		next := map[run]int{}
		add := func(r run) {
			if i, ok := open[r]; ok {
				rs[i].Max.Y = yb
				next[r] = i
				return
			}
			rs = append(rs, image.Rect(r.x0, ya, r.x1, yb))
			next[r] = len(rs) - 1
		}
		cur := run{-1, -1}
		for tx := 0; tx < tw; tx++ {
			if ty*tw+tx < len(tver) && tver[ty*tw+tx] > since {
				if cur.x0 < 0 {
					cur.x0 = tx * liveTile
				}
				cur.x1 = min((tx+1)*liveTile, w)
			} else if cur.x0 >= 0 {
				add(cur)
				cur = run{-1, -1}
			}
		}
		if cur.x0 >= 0 {
			add(cur)
		}
		open = next
	}
	// a rectangle of too many bytes is cut in rows
	var o []image.Rectangle
	for _, r := range rs {
		bpl := r.Dx()
		if depth == 1 {
			bpl = (r.Dx() + 7) / 8
		}
		step := max(1, liveRectMax/bpl)
		for a := r.Min.Y; a < r.Max.Y; a += step {
			o = append(o, image.Rect(r.Min.X, a, r.Max.X, min(a+step, r.Max.Y)))
		}
	}
	return o
}

// liveHead: the start of an answer
func liveHead(what byte, ver uint32, n int) []byte {
	return append([]byte(liveMagic), what, byte(ver>>24), byte(ver>>16), byte(ver>>8), byte(ver), byte(n>>8), byte(n))
}

// liveBody: the rectangles rs of the page p as an answer of version ver,
// with depth bits a pixel (1 or 8)
func liveBody(p *image.Paletted, rs []image.Rectangle, ver uint32, depth int) []byte {
	o := liveHead('u', ver, len(rs))
	for _, r := range rs {
		s := liveCopy(p, r)
		var d []byte
		typ := byte('8')
		if depth == 1 {
			bits, bpl := abmBits(s)
			d, typ = abmPack(bits, bpl), '1'
		} else {
			d = ab8Pack(s.Pix, s.Stride)
		}
		o = append(o, byte(r.Min.X>>8), byte(r.Min.X),
			byte(r.Min.Y>>24), byte(r.Min.Y>>16), byte(r.Min.Y>>8), byte(r.Min.Y),
			byte(r.Dx()>>8), byte(r.Dx()), byte(r.Dy()>>8), byte(r.Dy()),
			typ, byte(len(d)>>16), byte(len(d)>>8), byte(len(d)))
		o = append(o, d...)
	}
	return o
}

// answer: what the client is to know about rows y up to y+h, which it
// has at version since, with depth bits a pixel (0: as the page's colors
// say). nil: nothing changed. The request names the picture types the
// client takes, for the size of the rows as a slice.
func (lp *livePage) answer(r *http.Request, y, h int, since uint32, depth, jq int) (body []byte, what byte, n int) {
	c := lp.conv
	bw := len(c.out.Palette) <= 2
	switch {
	case depth == 0 && bw:
		depth = 1
	case depth == 0:
		depth = 8
	case depth != 8 && !(depth == 1 && bw): // colors can't be a bit a pixel
		return liveHead('x', 0, 0), 'x', 0
	}
	lp.px.RLock()
	defer lp.px.RUnlock()
	if since == 0 || since > lp.ver {
		return liveHead('s', lp.ver, 0), 's', 0
	}
	rs := liveRects(lp.tver, lp.tw, c.w, y, h, since, depth)
	if len(rs) == 0 {
		return nil, 'n', 0
	}
	area := 0
	for _, q := range rs {
		area += q.Dx() * q.Dy()
	}
	if 2*area >= c.w*h {
		return liveHead('s', lp.ver, 0), 's', 0
	}
	body = liveBody(c.out, rs, lp.ver, depth)
	if len(body) >= liveSliceMin {
		s, _, _, err := encodeSlice(r, liveCopy(c.out, image.Rect(0, y, c.w, y+h)), "gif", jq)
		if err == nil && len(body) >= len(s) {
			return liveHead('s', lp.ver, 0), 's', 0
		}
	}
	return body, 'u', len(rs)
}

// A client, for the pace of its answers: see the top of this file
type liveClient struct {
	at     time.Time // credit is as of then
	credit float64   // seconds of answers that the client may get at once; below 0: the next one waits
	sent   time.Time // when its last answer with rectangles, or "get the slices again", started
	path   string    // that answer's picture, rows and
	y, h   int
	ver    uint32 //  version: the client's next question has them
	any    bool   //  ("get the slices again": the version is the new slices')
}

var liveClients = struct {
	sync.Mutex
	m map[string]*liveClient
}{m: map[string]*liveClient{}}

func liveClientOf(r *http.Request) *liveClient {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	now := time.Now()
	for k, c := range liveClients.m {
		if now.Sub(c.at) > 10*time.Minute {
			delete(liveClients.m, k)
		}
	}
	c := liveClients.m[host]
	if c == nil {
		c = &liveClient{at: now, credit: liveBurst}
		liveClients.m[host] = c
	}
	return c
}

// liveArrive: a question of the client came, which has rows y up to y+h
// of the picture at path at version since. It returns how long an answer
// with a change is to wait, and the time the client needed for the last
// one (0: not known).
func liveArrive(r *http.Request, path string, y, h int, since uint32) (wait, turn time.Duration) {
	liveClients.Lock()
	defer liveClients.Unlock()
	c := liveClientOf(r)
	now := time.Now()
	c.credit = min(liveBurst, c.credit+now.Sub(c.at).Seconds()*liveShare)
	c.at = now
	if !c.sent.IsZero() && c.path == path && c.y == y && c.h == h && (c.any || c.ver == since) {
		turn = min(now.Sub(c.sent), 30*time.Second)
		c.credit = max(c.credit-turn.Seconds(), -liveWaitMax.Seconds()*liveShare)
	}
	c.sent = time.Time{}
	if c.credit < 0 {
		wait = time.Duration(-c.credit / liveShare * float64(time.Second))
	}
	return wait, turn
}

// liveSent: an answer that the client has work with starts: rectangles
// for version ver, or (any) "get the slices again"
func liveSent(r *http.Request, path string, y, h int, ver uint32, any bool) {
	liveClients.Lock()
	defer liveClients.Unlock()
	c := liveClientOf(r)
	c.sent, c.path, c.y, c.h, c.ver, c.any = time.Now(), path, y, h, ver, any
}

// liveHand: the client's hand is on the page (mouse events, mouse.go;
// keys, keys.go). The answers to its next questions do not wait, and the
// time that the events took is not the client's.
func liveHand(r *http.Request) {
	liveClients.Lock()
	defer liveClients.Unlock()
	c := liveClientOf(r)
	c.credit, c.at, c.sent = liveBurst, time.Now(), time.Time{}
}

func liveWrite(w http.ResponseWriter, body []byte) {
	w.Header()["Date"] = nil // fewer bytes on a slow line
	w.Header().Set("Content-Type", liveType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Write(body)
}

// liveSleep waits d. false: the client is gone, or the page is.
func liveSleep(ctx context.Context, lp *livePage, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
	case <-lp.dead:
	}
	return false
}

// liveServer answers a client's question about changes (a request for a
// picture with since=)
func liveServer(w http.ResponseWriter, r *http.Request) {
	st := time.Now()
	q := r.URL.Query()
	y, _ := strconv.Atoi(q.Get("y"))
	h, _ := strconv.Atoi(q.Get("h"))
	s64, _ := strconv.ParseUint(q.Get("since"), 10, 32)
	since := uint32(s64)
	depth, _ := strconv.Atoi(q.Get("d"))
	say := func(what byte, ver uint32, more string) {
		log.Printf("%s Live %s y=%d h=%d since=%d: %s, version %d, after %vms%s\n", r.RemoteAddr, r.URL.Path, y, h, since,
			map[byte]string{'u': "changes", 'n': "nothing", 's': "get the slices again", 'p': "page new", 'x': "no live updates"}[what],
			ver, time.Since(st).Milliseconds(), more)
	}
	f, ok := wrpCach.getFull(r.URL.Path)
	if !ok { // WRP made a new picture since
		liveWrite(w, liveHead('p', 0, 0))
		say('p', 0, " (no such picture)")
		return
	}
	lp := f.live
	if lp == nil || lp.off.Load() || y < 0 || h <= 0 || y+h > lp.conv.h {
		liveWrite(w, liveHead('x', 0, 0))
		say('x', 0, "")
		return
	}
	ctx := r.Context()
	wait, turn := liveArrive(r, r.URL.Path, y, h, since)
	hold := st.Add(wait)
	pace := ""
	if turn > 0 {
		pace = fmt.Sprintf(", the client needed %vms for the last one", turn.Milliseconds())
	}
	if wait > 0 {
		pace += fmt.Sprintf(", held %vms", wait.Milliseconds())
	}
	end := st.Add(liveHold)
	short := false // w=: the client waits this long at most
	if ms, err := strconv.Atoi(q.Get("w")); err == nil && ms > 0 {
		end, short = st.Add(min(time.Duration(ms)*time.Millisecond, liveHold)), true
	}
	looks, signs, tiles := 0, 0, 0 // signs: the looks that a sign of a change started
	left := func() {               // the client closed the connection: it has other work
		log.Printf("%s Live %s y=%d h=%d since=%d: the client left after %vms, %d looks (%d for a sign)\n", r.RemoteAddr, r.URL.Path, y, h, since,
			time.Since(st).Milliseconds(), looks, signs)
	}
	for {
		n, err := lp.look(y, h)
		looks++
		tiles += n
		switch {
		case ctx.Err() != nil:
			left()
			return
		case err == errLiveGone || lp.gone():
			liveWrite(w, liveHead('p', 0, 0))
			say('p', 0, "")
			return
		case err != nil:
			log.Printf("%s Live %s: %v\n", r.RemoteAddr, r.URL.Path, err)
			liveWrite(w, liveHead('x', 0, 0))
			say('x', 0, "")
			return
		}
		body, what, nr := lp.answer(r, y, h, since, depth, f.jq)
		if what == 'x' {
			liveWrite(w, body)
			say('x', 0, "")
			return
		}
		if body != nil {
			if d := time.Until(hold); d > 0 { // a slow client: later, with the page as it then is
				if !liveSleep(ctx, lp, d) && ctx.Err() != nil {
					left()
					return
				}
				continue
			}
			ver := uint32(body[5])<<24 | uint32(body[6])<<16 | uint32(body[7])<<8 | uint32(body[8])
			liveSent(r, r.URL.Path, y, h, ver, what == 's')
			liveWrite(w, body)
			say(what, ver, fmt.Sprintf(", %d rectangles, %d bytes, %d looks (%d for a sign), %d tiles%s", nr, len(body), looks, signs, tiles, pace))
			return
		}
		nothing := func() {
			lp.px.RLock()
			ver := lp.ver
			lp.px.RUnlock()
			liveWrite(w, liveHead('n', ver, 0))
			say('n', ver, fmt.Sprintf(", %d looks (%d for a sign)", looks, signs))
		}
		if !time.Now().Before(end) {
			nothing()
			return
		}
		// a sign of a change, or the time for a look with no sign
		fb := liveFallback
		if lp.blind {
			fb = liveBlind
		}
		t := time.NewTimer(min(fb, time.Until(end)))
		select {
		case <-ctx.Done():
			t.Stop()
			left()
			return
		case <-lp.dead:
		case <-t.C:
			if short { // no sign in the client's time: it asks again, and WRP looks then
				nothing()
				return
			}
			lp.seq.Add(1) // look at the rows again
			lp.byRe.Store(false)
		case <-lp.sig:
			signs++
			// more may change at once (a menu that fades in): wait
			// until the page is still, a short time
			for lim := time.Now().Add(liveSettle); time.Now().Before(lim); {
				lp.ackFrame()
				q := time.NewTimer(liveQuiet)
				still := false
				select {
				case <-ctx.Done():
					q.Stop()
					t.Stop()
					left()
					return
				case <-lp.dead:
					still = true
				case <-q.C:
					still = true
				case <-lp.sig:
				}
				q.Stop()
				if still {
					break
				}
			}
		}
		t.Stop()
	}
}

// signLive: the client did something on the page (keys, a mouse event):
// the live updates look at it again, and for liveAct no tile is a
// blinker. The caller has browserMu.
func (c *wrpCache) signLive() {
	c.Lock()
	defer c.Unlock()
	for _, e := range c.imgs {
		if e.live != nil && !e.live.gone() {
			e.live.act.Store(time.Now().UnixMilli())
			e.live.sign()
		}
	}
}

// stopLive ends the live updates of the kept pages: the browser goes to
// a new page, or WRP makes a new picture. The caller has browserMu.
func (c *wrpCache) stopLive() {
	mouseLetGo() // a button that a client left down on the page (mouse.go)
	cast := false
	c.Lock()
	for _, e := range c.imgs {
		if e.live != nil && e.live.kill() {
			cast = true
		}
	}
	c.Unlock()
	if cast {
		vncRun(brCtx(), vncActTO, cmd(page.StopScreencast, cdp.Empty{}))
	}
}
