package main

// A page opens a tab (a link to _blank, window.open), with a client that
// gets WRP's pictures or its HTML over HTTP. WRP shows one tab. In the
// browser the new tab is in front, and WRP's tab behind it is hidden: it
// draws no frames. WRP did not show the new tab: the link did nothing
// ("Sign in" on Gmail's first page), each wait for a frame ran to its end,
// and the next click waited for one for ever (scrollToClick).
//
// As in a browser, the new tab is WRP's tab from then on: the user
// clicked for that page. The tab that it came from stays behind it, as
// the page left it: the new page may talk to it (a login in a window of
// its own). Bk in a tab with no page to go back to closes that tab, and
// WRP is in the tab behind it again. So it is when a page closes its own
// tab.
//
// Not with -vnc and -mcp: they have their own tabs (vncTabSync, the tabs
// tool), and their own answers to dialogs.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

type tabRef struct {
	ctx  context.Context
	cncl context.CancelFunc
}

// tabsBehind: the tabs that WRP's tab came from, the nearest one last.
// tabsLeft: the tabs that WRP left, or could not show: it does not go to
// them again. browserMu guards both.
var (
	tabsBehind []tabRef
	tabsLeft   = map[target.ID]bool{}
)

// tabsMax: the tabs behind WRP's tab, at most. The oldest ones close.
const tabsMax = 8

// tabsOwn: WRP follows the tabs that pages open
func tabsOwn() bool {
	return !vncOn() && !mcpOn()
}

// pageTargets: the tabs, not the browser's own pages (Brave Origin's
// purchase dialog) or devtools
func pageTargets() ([]*target.Info, error) {
	ctx, cncl := context.WithTimeout(brRoot(), vncTabTO)
	defer cncl()
	infos, err := chromedp.Targets(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(infos, func(ti *target.Info) bool {
		return ti.Type != "page" || strings.HasPrefix(ti.URL, "chrome") || strings.HasPrefix(ti.URL, "brave:") ||
			strings.HasPrefix(ti.URL, "devtools:")
	}), nil
}

// tabDialogs answers the dialogs of the tab of ctx (alert, confirm, prompt,
// "Leave site?"): one that only tells something is accepted, one that asks
// is refused, as -vnc and -mcp do (vncDialog, mcpDialogs). A dialog stops
// its page until it has an answer, and no one sees it: a click on a button
// with an alert waited for ever, and WRP with it.
func tabDialogs(ctx context.Context) {
	if !tabsOwn() || ctx == nil {
		return
	}
	chromedp.Listen(ctx, func(ev any) {
		e, ok := ev.(*page.EventJavascriptDialogOpening)
		if !ok {
			return
		}
		go func() {
			yes := e.Type == page.DialogTypeAlert || e.Type == page.DialogTypeBeforeunload
			how := "refused"
			if yes {
				how = "accepted"
			}
			if err := vncRun(ctx, vncActTO, cmd(page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: yes})); err != nil {
				how += fmt.Sprintf(" (%v)", err)
			}
			log.Printf("The page showed a dialog (%s) %q: %s", e.Type, e.Message, how)
		}()
	})
}

// tabGone: the tab of ctx is no more (the page closed it), or its browser
func tabGone(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if ctx.Err() != nil {
		return true
	}
	d, err := chromedp.Detached(ctx)
	if err != nil {
		return false // no tab yet
	}
	select {
	case <-d:
		return true
	default:
		return false
	}
}

// tabFront puts WRP's tab in front of the other tabs in its window: there
// it draws frames
func tabFront() {
	if err := vncRun(brCtx(), vncActTO, cmd(page.BringToFront, cdp.Empty{})); err != nil {
		log.Printf("WRP's tab not to the front: %v", err)
	}
}

// tabSync makes WRP's tab the one that a browser would show. WRP's tab is
// no more (the page closed it, a login window that is done): the tab
// behind it is WRP's tab again. The page opened a tab: that one is WRP's
// tab now. true: WRP's tab is another one. Then the picture that the
// client has is not that tab's.
func tabSync() bool {
	if !tabsOwn() || brCtx() == nil {
		return false
	}
	changed := false
	tabsBehind = slices.DeleteFunc(tabsBehind, func(t tabRef) bool {
		if !tabGone(t.ctx) {
			return false
		}
		if t.ctx.Err() == nil && t.ctx != brRoot() {
			go t.cncl() // chromedp's part of the tab
		}
		return true
	})
	if tabGone(brCtx()) && len(tabsBehind) > 0 {
		log.Printf("WRP's tab closed: WRP shows the tab behind it again, %d more behind", len(tabsBehind)-1)
		tabReturn()
		changed = true
	}
	infos, err := pageTargets()
	if err != nil {
		return changed
	}
	for id := range tabsLeft {
		if !slices.ContainsFunc(infos, func(ti *target.Info) bool { return ti.TargetID == id }) {
			delete(tabsLeft, id)
		}
	}
	cur := tabID(brCtx())
	for _, ti := range infos {
		if cur == "" || ti.OpenerID != cur || ti.TargetID == cur || tabsLeft[ti.TargetID] ||
			slices.ContainsFunc(tabsBehind, func(t tabRef) bool { return tabID(t.ctx) == ti.TargetID }) {
			continue
		}
		nctx, ncncl, err := mcpAttach(ti.TargetID)
		if err != nil {
			// not a tab that closed at once, as the tab of a download does
			if !errors.Is(err, chromedp.ErrTargetDetached) {
				log.Printf("The page opened a tab, not shown: %v", err)
			}
			tabsLeft[ti.TargetID] = true
			tabFront()
			continue
		}
		uaApply(nctx)
		winMinimize(nctx)
		selPopupInstall(nctx)
		tabDialogs(nctx)
		tabsBehind = append(tabsBehind, tabRef{brCtx(), brCncl()})
		setBrCtx(nctx, ncncl)
		// the oldest tabs close. Not the first one: it holds the browser.
		for i := 0; len(tabsBehind) > tabsMax && i < len(tabsBehind); {
			if t := tabsBehind[i]; t.ctx != brRoot() {
				tabsLeft[tabID(t.ctx)] = true
				go t.cncl()
				tabsBehind = slices.Delete(tabsBehind, i, i+1)
				continue
			}
			i++
		}
		log.Printf("The page opened a tab: WRP shows it now, %d behind it", len(tabsBehind))
		return true
	}
	return changed
}

// tabReturn closes WRP's tab. The tab behind it is WRP's tab again.
func tabReturn() bool {
	n := len(tabsBehind)
	if n == 0 {
		return false
	}
	old, oldCncl := brCtx(), brCncl()
	tabsLeft[tabID(old)] = true
	setBrCtx(tabsBehind[n-1].ctx, tabsBehind[n-1].cncl)
	tabsBehind = tabsBehind[:n-1]
	if old != brRoot() && old.Err() == nil {
		oldCncl() // chromedp closes the tab
	}
	tabFront()
	return true
}

// tabBack: Bk in a tab that a page opened, with no page to go back to. The
// tab closes, as in a browser on a phone. true: it did.
func tabBack() bool {
	if !tabsOwn() || len(tabsBehind) == 0 {
		return false
	}
	can := true
	err := vncRun(brCtx(), vncActTO, af(func(ctx context.Context) error {
		cur, entries, err := navHistory(ctx)
		if err != nil {
			return err
		}
		can = false
		for i := int64(0); i < cur && i < int64(len(entries)); i++ {
			if u := entries[i].URL; u != "" && u != "about:blank" {
				can = true
			}
		}
		return nil
	}))
	if err != nil || can {
		return false
	}
	log.Printf("Bk in a tab that a page opened, with no page before: the tab closes, %d more behind", len(tabsBehind)-1)
	return tabReturn()
}
