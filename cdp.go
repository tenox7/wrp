package main

// Helpers for chromedp's typed API (v0.16 and later): a CDP command is a
// value, an action returns its value. Much of WRP runs commands inside
// actions with only the context at hand, as before.

import (
	"context"
	"errors"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

type act = chromedp.Action[chromedp.Void]

// cmd: the command c with params p as an action
func cmd[P, R any](c cdp.Command[P, R], p P) act {
	return func(ctx context.Context, t *chromedp.Target) (chromedp.Void, error) {
		_, err := cdp.Call(ctx, t, c, p)
		return chromedp.Void{}, err
	}
}

// af: f as an action, as chromedp.ActionFunc was. f runs commands on the
// tab with chromedp.Call.
func af(f func(ctx context.Context) error) act {
	return chromedp.Func(func(ctx context.Context, _ *chromedp.Target) error { return f(ctx) })
}

// runIn runs a from inside another action, on the same tab
func runIn(ctx context.Context, a act) error {
	_, err := runT(ctx, a)
	return err
}

// runT runs a from inside another action and returns its value
func runT[T any](ctx context.Context, a chromedp.Action[T]) (T, error) {
	c := chromedp.FromContext(ctx)
	if c == nil || c.Target == nil {
		var z T
		return z, chromedp.ErrInvalidContext
	}
	return a(ctx, c.Target)
}

// evalTo evaluates js on the tab of ctx (inside an action) into *res. A JS
// null leaves *res as it is, as chromedp did before v0.16.
func evalTo[T any](ctx context.Context, js string, res *T, opts ...chromedp.EvaluateOption) error {
	v, err := runT(ctx, chromedp.Evaluate[T](js, opts...))
	if errors.Is(err, chromedp.ErrJSNull) {
		return nil
	}
	if err == nil && res != nil {
		*res = v
	}
	return err
}

// frameTree: the tab's frames, on the tab of ctx (inside an action)
func frameTree(ctx context.Context) (*page.FrameTree, error) {
	r, err := chromedp.Call(ctx, page.GetFrameTree, cdp.Empty{})
	if err != nil {
		return nil, err
	}
	if r.FrameTree == nil || r.FrameTree.Frame == nil {
		return nil, errors.New("no frame")
	}
	return r.FrameTree, nil
}

// navHistory: the tab's history and where in it the tab is
func navHistory(ctx context.Context) (int64, []*page.NavigationEntry, error) {
	r, err := chromedp.Call(ctx, page.GetNavigationHistory, cdp.Empty{})
	return r.CurrentIndex, r.Entries, err
}

// layout: the tab's layout metrics (CSS px)
func layout(ctx context.Context) (page.GetLayoutMetricsResult, error) {
	r, err := chromedp.Call(ctx, page.GetLayoutMetrics, cdp.Empty{})
	if err == nil && (r.CSSVisualViewport == nil || r.CSSContentSize == nil) {
		err = errors.New("no layout metrics")
	}
	return r, err
}

// metrics: the viewport w x h at zoom z
func metrics(w, h int64, z float64) act {
	return cmd(emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{Width: w, Height: h, DeviceScaleFactor: z})
}

// evalInto: an action that evaluates js into *res, as the old
// chromedp.Evaluate(js, res) was
func evalInto[T any](js string, res *T, opts ...chromedp.EvaluateOption) act {
	return af(func(ctx context.Context) error { return evalTo(ctx, js, res, opts...) })
}

// wheelParams: Input.dispatchMouseEvent for a wheel. cdproto leaves out a
// delta of 0, and Chrome refuses a wheel event without both deltas.
type wheelParams struct {
	Type      input.DispatchMouseEventType `json:"type"`
	X         float64                      `json:"x"`
	Y         float64                      `json:"y"`
	Modifiers int64                        `json:"modifiers,omitempty"`
	DeltaX    float64                      `json:"deltaX"`
	DeltaY    float64                      `json:"deltaY"`
}

var wheelEvent = cdp.Command[wheelParams, cdp.Empty]{Method: input.CommandDispatchMouseEvent}

// wheel: a mouse wheel turn of dx, dy at x, y
func wheel(x, y, dx, dy float64, mods int64) act {
	return cmd(wheelEvent, wheelParams{Type: chromedp.MouseWheel, X: x, Y: y, Modifiers: mods, DeltaX: dx, DeltaY: dy})
}
