// WRP user agent and client hints
//
// Bot checks compare the User-Agent with the client hints (the Sec-CH-UA*
// headers and navigator.userAgentData). Chrome's --user-agent switch changes
// only the string and sends the hints empty, which no real browser does:
// Google search showed a captcha for it. Without the switch, headless puts
// HeadlessChrome in the string. So every tab gets both over CDP instead.
package main

import (
	"context"
	"encoding/json"
	"log"
	"regexp"
	"strings"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// Set on every tab, nil: the browser's own agent
var uaOvr *emulation.SetUserAgentOverrideParams

// The browser's hints can only be read on a secure page. This one is served
// by CDP itself and never goes to the network.
const uaProbe = "https://wrp.invalid/"

// uaInit works out the agent and its hints on the first tab, before that
// tab loads anything: the browser's own agent without "Headless", or the -ua
// one with the browser's hints made to agree with it
func uaInit(ctx context.Context) {
	var ua string
	var md emulation.UserAgentMetadata
	lctx, lcncl := context.WithCancel(ctx)
	defer lcncl()
	chromedp.Listen(lctx, func(ev interface{}) {
		if e, ok := ev.(*fetch.EventRequestPaused); ok {
			go chromedp.Call(ctx, fetch.FulfillRequest, fetch.FulfillRequestParams{
				RequestID:       e.RequestID,
				ResponseCode:    200,
				ResponseHeaders: []*fetch.HeaderEntry{{Name: "Content-Type", Value: "text/html"}},
				Body:            []byte("<html></html>"),
			})
		}
	})
	err := vncRun(ctx, vncTabTO,
		cmd(fetch.Enable, fetch.EnableParams{Patterns: []*fetch.RequestPattern{{URLPattern: uaProbe + "*"}}}),
		chromedp.Navigate(uaProbe),
		af(func(ctx context.Context) error { return evalTo(ctx, `navigator.userAgent`, &ua) }),
		af(func(ctx context.Context) error {
			return evalTo(ctx, `navigator.userAgentData.getHighEntropyValues(["architecture",
			"bitness", "formFactors", "fullVersionList", "model", "platformVersion", "wow64"])`, &md, chromedp.EvalAwaitPromise)
		}),
		cmd(fetch.Disable, cdp.Empty{}),
		chromedp.Navigate("about:blank"),
	)
	if err != nil {
		vncRun(ctx, vncTabTO, cmd(fetch.Disable, cdp.Empty{}), chromedp.Navigate("about:blank"))
		log.Printf("Unable to read the browser's client hints: %v", err)
	}
	for _, l := range [][]*emulation.UserAgentBrandVersion{md.Brands, md.FullVersionList} {
		for _, b := range l {
			if b.Brand == "HeadlessChrome" || b.Brand == "Chrome" { // headless-shell
				b.Brand = "Google Chrome"
			}
		}
	}
	if *userAgent == "jnrbsn" {
		*userAgent = fetchJnrbsnUserAgent()
	}
	switch {
	case *userAgent != "" && err == nil:
		uaOvr = uaFit(*userAgent, &md)
	case *userAgent != "":
		uaOvr = &emulation.SetUserAgentOverrideParams{UserAgent: *userAgent} // with empty hints
	case err == nil:
		// Chrome/159.0.0.0 like a real Chrome: headless-shell gives the full version
		ua = regexp.MustCompile(`(Headless)?Chrome/(\d+)[\d.]*`).ReplaceAllString(ua, "Chrome/${2}.0.0.0")
		uaOvr = &emulation.SetUserAgentOverrideParams{UserAgent: ua, UserAgentMetadata: &md}
	default:
		return // the browser's own
	}
	var ch []string
	if m := uaOvr.UserAgentMetadata; m != nil {
		for _, b := range m.Brands {
			ch = append(ch, b.Brand+" "+b.Version)
		}
		ch = append(ch, m.Platform)
	}
	log.Printf("User agent: %s, client hints: %s", uaOvr.UserAgent, strings.Join(ch, ", "))
}

// uaFit makes the browser's hints agree with a -ua agent: its Chrome version
// and platform. The agent of another browser (no Chrome/) gets no hints.
func uaFit(ua string, md *emulation.UserAgentMetadata) *emulation.SetUserAgentOverrideParams {
	o := &emulation.SetUserAgentOverrideParams{UserAgent: ua}
	v := regexp.MustCompile(`Chrome/((\d+)[\d.]*)`).FindStringSubmatch(ua)
	if v == nil {
		return o
	}
	for _, b := range md.Brands {
		if !strings.Contains(b.Brand, "Brand") { // not the GREASE one
			b.Version = v[2]
		}
	}
	for _, b := range md.FullVersionList {
		if !strings.Contains(b.Brand, "Brand") {
			b.Version = v[1]
		}
	}
	for _, p := range []struct{ tok, ch, nav string }{
		{"Windows", "Windows", "Win32"},
		{"Android", "Android", "Linux armv8l"},
		{"CrOS", "Chrome OS", "Linux x86_64"},
		{"Macintosh", "macOS", "MacIntel"},
		{"Linux", "Linux", "Linux x86_64"},
	} {
		if !strings.Contains(ua, p.tok) {
			continue
		}
		if p.ch != md.Platform {
			md.Platform, md.PlatformVersion, md.Model = p.ch, "", ""
			o.Platform = p.nav
		}
		break
	}
	md.Mobile = strings.Contains(ua, "Mobile")
	o.UserAgentMetadata = md
	return o
}

// uaApply sets the agent on the tab behind ctx, for the pages it loads next
func uaApply(ctx context.Context) {
	if ctx == nil || uaOvr == nil {
		return
	}
	if err := vncRun(ctx, vncTabTO, cmd(emulation.SetUserAgentOverride, *uaOvr)); err != nil {
		log.Printf("user agent not set on this tab: %v", err)
		return
	}
	uaFrames(ctx)
}

// Target.sendMessageToTarget, which cdproto no longer has: the way to talk
// to a session that is not flat
type sendToTargetParams struct {
	Message   string           `json:"message"`
	SessionID target.SessionID `json:"sessionId"`
}

var sendToTarget = cdp.Command[sendToTargetParams, cdp.Empty]{Method: "Target.sendMessageToTarget"}

// uaFrames sets the agent on the cross-site frames of the tab behind ctx.
// Such a frame runs in a process of its own, which the tab's override does
// not reach: its requests go out with the agent, but navigator.userAgent in
// it, and in its workers, says HeadlessChrome. Cloudflare's Turnstile box is
// such a frame, and it failed headless for that.
//
// Chrome holds each new frame and worker of the tab until it is told to run,
// so a frame gets the agent before its first script. The sessions are not
// flat: chromedp drops the messages of a flat session that it did not open,
// and a session of its own cannot attach to a frame that is held. Frames in
// those frames are not reached.
func uaFrames(ctx context.Context) {
	if err := vncRun(ctx, vncTabTO, cmd(target.SetAutoAttach, target.SetAutoAttachParams{
		AutoAttach: true, WaitForDebuggerOnStart: true, Flatten: new(false)})); err != nil {
		log.Printf("user agent not set on the frames of this tab: %v", err)
		return
	}
	ovr, _ := json.Marshal(uaOvr)
	setUA := `{"id":1,"method":"Emulation.setUserAgentOverride","params":` + string(ovr) + `}`
	chromedp.Listen(ctx, func(ev any) {
		e, ok := ev.(*target.EventAttachedToTarget)
		if !ok || e.TargetInfo == nil {
			return
		}
		var msgs []string
		if e.TargetInfo.Type == "iframe" {
			msgs = append(msgs, setUA)
		}
		if e.WaitingForDebugger {
			msgs = append(msgs, `{"id":2,"method":"Runtime.runIfWaitingForDebugger"}`)
		}
		if len(msgs) == 0 {
			return
		}
		go func() { // a listener must not run commands
			for _, m := range msgs {
				err := vncRun(ctx, vncActTO, cmd(sendToTarget, sendToTargetParams{Message: m, SessionID: e.SessionID}))
				if err != nil && ctx.Err() == nil {
					log.Printf("frame %s: %v", e.TargetInfo.TargetID, err)
				}
			}
		}()
	})
}
