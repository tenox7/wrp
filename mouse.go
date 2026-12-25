package main

// Mouse events from the client's window: a drag. Archaic sends what the
// left button and the pointer do on the page's picture, and WRP does the
// same on the page: a map moves, a slider slides, text is selected. A
// click stays the image map's (ISMAP): it gets a new picture.
//
//	GET /img/SEQ.gif?m=EVENTS
//
// EVENTS, one after the other with nothing between them:
//
//	dX,Y	the left button goes down at X, Y of the picture (pixels)
//	mX,Y	the pointer moved there, with the button down
//	uX,Y	the button is up
//
// A fast client sends the moves as they come. A slow one sends a whole
// drag in one request: m=d100,200m150,220u150,220.
//
// The answer is the answer of /keys (keys.go): what has the keyboard on
// the page now, and "page new" when the picture is not the page's (the
// client then asks for WRP's picture again). No picture comes with it:
// the client asks what changed, as after keys (live.go), and with w= it
// does not wait long: the pointer's next place goes when the answer is
// there. So the form's lv is 2 with a WRP that takes mouse events: they
// need the live updates.
//
// A page expects a hand, so:
//   - A long move is made in steps (mouseStep), and the first move of a
//     drag starts with small ones (mouseStart). Many pages start a drag
//     at the first move they get, and count from there: Google Maps did
//     not move its map for the first step, 19 px of 122.
//   - Before the button goes up, the pointer rests (mouseRest). A map
//     glides on when the pointer was fast at the release, and the moves
//     of a request all come at once.
//   - A button that stays down (the client is gone) goes up after
//     mouseIdle, and when WRP goes to a new page or makes a new picture.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/chromedp"
)

var mouseStart = []float64{2, 4, 8} // CSS px from the press: the first steps of a drag

const (
	mouseStep  = 24.0                   // CSS px: a longer move is made in steps of this,
	mouseSteps = 8                      //  but in no more steps than this
	mouseRest  = 120 * time.Millisecond // the pointer is still this long before the button goes up
	mouseIdle  = 20 * time.Second       // a button down with no event for this long goes up
	mouseMax   = 32                     // the events of a request, at most
)

type mouseEv struct {
	what byte // 'd', 'm' or 'u'
	x, y int  // pixels of the page's picture
}

// parseMouse: the events of m=
func parseMouse(s string) ([]mouseEv, error) {
	var evs []mouseEv
	num := func() (int, bool) { // the number that s starts with
		n := 0
		if s != "" && s[0] == '-' {
			n = 1
		}
		d := n
		for n < len(s) && s[n] >= '0' && s[n] <= '9' {
			n++
		}
		if n == d || n-d > 7 {
			return 0, false
		}
		v, _ := strconv.Atoi(s[:n])
		s = s[n:]
		return v, true
	}
	for s != "" {
		e, at, ok := mouseEv{what: s[0]}, s, false
		if e.what != 'd' && e.what != 'm' && e.what != 'u' {
			return nil, fmt.Errorf("no event: %q", s[:1])
		}
		s = s[1:]
		if e.x, ok = num(); ok && s != "" && s[0] == ',' {
			s = s[1:]
			e.y, ok = num()
		} else {
			ok = false
		}
		if !ok {
			return nil, fmt.Errorf("no place: %q", at)
		}
		if evs = append(evs, e); len(evs) > mouseMax {
			return nil, errors.New("too many events")
		}
	}
	if len(evs) == 0 {
		return nil, errors.New("no events")
	}
	return evs, nil
}

// mouseHeld: the button that a client holds down on the page. browserMu
// guards it.
var mouseHeld struct {
	on    bool
	fresh bool            // the pointer did not move since the press
	ctx   context.Context // the tab
	x, y  float64         // the pointer: CSS px of the viewport
	top   float64         // how far the page was scrolled for the press
	moved time.Time       // the last move
	seq   int             // counts the events, for mouseIdle
}

func mouseSend(ctx context.Context, typ input.DispatchMouseEventType, x, y float64, btn input.MouseButton, btns, clicks int64) error {
	_, err := chromedp.Call(ctx, input.DispatchMouseEvent, input.DispatchMouseEventParams{
		Type: typ, X: x, Y: y, Button: btn, Buttons: btns, ClickCount: clicks})
	return err
}

// mouseMove moves the pointer to x, y with the button down, in steps
func mouseMove(ctx context.Context, x, y float64) error {
	h := &mouseHeld
	x0, y0 := h.x, h.y
	d := math.Hypot(x-x0, y-y0)
	var at []float64 // the steps: how much of the way each one is, up to 1
	from := 0.0
	if h.fresh {
		for _, s := range mouseStart {
			if s < d {
				from = s / d
				at = append(at, from)
			}
		}
	}
	n := min(mouseSteps, max(1, int(math.Ceil(d*(1-from)/mouseStep))))
	for i := 1; i <= n; i++ {
		at = append(at, from+(1-from)*float64(i)/float64(n))
	}
	for _, f := range at {
		if err := mouseSend(ctx, chromedp.MouseMoved, x0+(x-x0)*f, y0+(y-y0)*f, input.MouseButtonLeft, 1, 0); err != nil {
			return err
		}
	}
	h.x, h.y, h.moved, h.fresh = x, y, time.Now(), false
	return nil
}

// mouseUp lets the button go, where the pointer is. The pointer rests
// first (rest), if it moved a moment ago.
func mouseUp(ctx context.Context, rest bool) error {
	h := &mouseHeld
	if !h.on {
		return nil
	}
	h.on = false
	h.seq++
	if d := mouseRest - time.Since(h.moved); rest && d > 0 {
		time.Sleep(d)
		// one more event with no move: the page sees that the pointer stands
		mouseSend(ctx, chromedp.MouseMoved, h.x, h.y, input.MouseButtonLeft, 1, 0)
	}
	return mouseSend(ctx, chromedp.MouseReleased, h.x, h.y, input.MouseButtonLeft, 0, 1)
}

// mouseLetGo: the button goes up, if a client left it down: WRP does
// something else with the page. The caller has browserMu.
func mouseLetGo() {
	if h := &mouseHeld; h.on {
		ctx := h.ctx
		if err := vncRun(ctx, vncActTO, af(func(ctx context.Context) error { return mouseUp(ctx, false) })); err != nil {
			h.on = false
		}
	}
}

// mouseDo does the event e on the page of lp, on its tab (inside an
// action)
func mouseDo(ctx context.Context, lp *livePage, e mouseEv) error {
	h := &mouseHeld
	// the picture's pixels to CSS px of the page, inside the picture
	x := math.Min(math.Max(float64(e.x)/lp.zoom, 0), float64(lp.cssW)-1)
	y := math.Min(math.Max(float64(e.y)/lp.zoom, 0), float64(lp.cssH)-1)
	switch e.what {
	case 'd':
		if err := mouseUp(ctx, false); err != nil { // its "up" did not come
			return err
		}
		h.top = 0
		if lp.blind { // rows below the viewport: scrolled to, as for a click
			m, err := layout(ctx)
			if err != nil {
				return err
			}
			h.top = m.CSSVisualViewport.PageY
			if !lp.follows() || y < h.top || y >= h.top+float64(lp.vh) { // the live page: the rows show
				if h.top, err = scrollToClick(ctx, y); err != nil {
					return err
				}
			}
		}
		h.ctx, h.x, h.y = lp.ctx, x, math.Min(math.Max(y-h.top, 0), float64(lp.vh)-1)
		if err := mouseSend(ctx, chromedp.MouseMoved, h.x, h.y, input.MouseButtonNone, 0, 0); err != nil {
			return err
		}
		if err := mouseSend(ctx, chromedp.MousePressed, h.x, h.y, input.MouseButtonLeft, 1, 1); err != nil {
			return err
		}
		h.on, h.fresh, h.moved = true, true, time.Now()
		h.seq++
		seq := h.seq
		time.AfterFunc(mouseIdle, func() { mouseIdleUp(seq) })
	case 'm', 'u':
		if !h.on || h.ctx != lp.ctx {
			return nil // no button is down: WRP let it go
		}
		// the pointer stays in the viewport
		y = math.Min(math.Max(y-h.top, 0), float64(lp.vh)-1)
		if x != h.x || y != h.y {
			if err := mouseMove(ctx, x, y); err != nil {
				return err
			}
		}
		if e.what == 'u' {
			return mouseUp(ctx, true)
		}
		h.seq++
		seq := h.seq
		time.AfterFunc(mouseIdle, func() { mouseIdleUp(seq) })
	}
	return nil
}

// mouseIdleUp: the button has been down since event seq, with no other
// event: the client is gone. The button goes up.
func mouseIdleUp(seq int) {
	browserMu.Lock()
	defer browserMu.Unlock()
	if mouseHeld.on && mouseHeld.seq == seq {
		log.Printf("Mouse: the button was down for %v with no event: it goes up\n", mouseIdle)
		mouseLetGo()
		wrpCach.signLive()
	}
}

// mouseServer does a client's mouse events on the page (a request for a
// picture with m=)
func mouseServer(w http.ResponseWriter, r *http.Request) {
	st := time.Now()
	m := r.URL.Query().Get("m")
	js := r.URL.Query().Has("js") // the live page (livejs.go)
	var dl *dlFile
	answer := func(f focusInfo, newPage bool, note string) {
		if !js {
			w.Header().Set("Content-Type", "text/plain")
		}
		w.Header().Set("Cache-Control", "max-age=0")
		w.Header().Set("Expires", "-1")
		w.Header().Set("Pragma", "no-cache")
		if js {
			eventGIF(w, f, newPage, dl)
		} else {
			fmt.Fprint(w, keysAnswer(f, newPage))
		}
		log.Printf("%s Mouse %s %s: %s, after %vms\n", r.RemoteAddr, r.URL.Path, m, note, time.Since(st).Milliseconds())
	}
	evs, err := parseMouse(m)
	if err != nil {
		http.Error(w, "mouse events: "+err.Error(), http.StatusBadRequest)
		log.Printf("%s Mouse %s %q: %v\n", r.RemoteAddr, r.URL.Path, m, err)
		return
	}
	browserMu.Lock()
	defer browserMu.Unlock()
	f, ok := wrpCach.getFull(r.URL.Path)
	lp := f.live
	if !ok || lp == nil || lp.gone() || lp.off.Load() || lp.ctx != brCtx() || tabGone(lp.ctx) {
		answer(focusInfo{Kind: "none"}, true, "the picture is not the page's") // WRP made a new one since
		return
	}
	var foc focusInfo
	newPage := false
	up := slices.ContainsFunc(evs, func(e mouseEv) bool { return e.what == 'u' })
	do := af(func(ctx context.Context) error {
		for _, e := range evs {
			if err := mouseDo(ctx, lp, e); err != nil {
				return err
			}
		}
		return nil
	})
	to := vncActTO
	click := js && up // the live page has no other click: a new page or a file may come
	if click {
		resetDownloadState()
		to += *delay
	}
	err = vncRun(lp.ctx, to, af(func(ctx context.Context) error {
		if loaderID(ctx) != lp.loader {
			newPage = true
			return nil
		}
		if !click {
			err := runIn(ctx, do)
			foc = focusNow(ctx)
			return err
		}
		err := runIn(ctx, waitNav(do))
		newPage = loaderID(ctx) != lp.loader
		foc = focusNow(ctx)
		return err
	}))
	if click {
		dlTrack.Lock()
		file := dlTrack.ev != nil
		dlTrack.Unlock()
		if file {
			dl = waitForDownload()
		}
	}
	note := "done"
	if err != nil {
		mouseHeld.on = false // the tab did not answer: no button is down that WRP can let go
		foc = focusInfo{Kind: "none"}
		note = err.Error()
	}
	// a click (a button that goes up) opened a tab, or closed this one (tabs.go)
	if up && tabSync() {
		newPage = true
	}
	if newPage {
		note = "the page is a new one"
		foc = focusInfo{Kind: "none"}
	}
	wrpCach.signLive() // the live updates look at the page (live.go),
	liveHand(r)        //  and their answers do not wait
	answer(foc, newPage, note)
}
