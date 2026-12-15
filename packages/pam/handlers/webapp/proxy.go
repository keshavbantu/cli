// Package webapp runs an internal website in a headless Chromium on the gateway. The user's tab
// only ever receives pictures of it and sends back clicks and keys, so it can't alter the recording.
package webapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/rs/zerolog/log"
)

const (
	maxFramesPerSecond = 15
	jpegQuality        = 70
	openTimeout        = 30 * time.Second
	writeTimeout       = 20 * time.Second
	doubleClickWindow  = 500 * time.Millisecond
	doubleClickSlack   = 4
	maxWaitingInputs   = 1024
)

type Config struct {
	URL          string
	AllowedHosts []string
	Username     string
	Password     string
	SessionID    string
	Logger       eventLogger
}

type Proxy struct{ config Config }

func NewProxy(config Config) *Proxy { return &Proxy{config: config} }

// sessionError carries the sentence the user is shown, apart from the cause that is logged.
type sessionError struct {
	reason string
	cause  error
}

func (e *sessionError) Error() string { return e.cause.Error() }
func (e *sessionError) Unwrap() error { return e.cause }

var errBrowserStopped = fail("The browser on the gateway stopped.", errors.New("chromium exited"))

func fail(reason string, cause error) error { return &sessionError{reason: reason, cause: cause} }

func (p *Proxy) HandleConnection(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// A hung page never finishes an input. Reading has to carry on regardless, or the tab closing
	// would go unnoticed and the browser would be left running.
	inputs := make(chan inputMessage, maxWaitingInputs)
	go func() {
		for {
			message, err := readInput(conn)
			if err != nil {
				cancel(err)
				return
			}
			select {
			case inputs <- message:
			default:
				cancel(fail("The web app stopped responding.", errors.New("too many inputs are waiting")))
				return
			}
		}
	}()

	err := p.run(ctx, conn, inputs)
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
		return nil
	}

	reason := "The session ended because of a problem on the gateway."
	var known *sessionError
	if errors.As(err, &known) {
		reason = known.reason
	} else if errors.Is(err, errInvalidInput) {
		reason = "The session ended because the gateway received something it didn't understand."
	}
	_ = sendControl(conn, map[string]any{"type": "ended", "reason": reason})
	return fmt.Errorf("web app session ended: %w", err)
}

func sendControl(conn net.Conn, message map[string]any) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return send(conn, messageControl, body)
}

func send(conn net.Conn, messageType byte, body []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return writeMessage(conn, messageType, body)
}

func (p *Proxy) run(ctx context.Context, conn net.Conn, inputs <-chan inputMessage) error {
	target, err := url.Parse(p.config.URL)
	if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return fail("This account's URL is not valid.", errors.New("invalid web app URL"))
	}
	egress, err := startEgressProxy(p.config.SessionID, target, p.config.AllowedHosts)
	if err != nil {
		return err
	}
	defer egress.close()

	browser, err := startBrowser(egress.address())
	if err != nil {
		return fail("The gateway could not start a browser for this session.", err)
	}
	defer browser.close()

	// Calls must run on the browser's own context, so the session ending has to cancel that one too.
	browserCtx, cancelBrowser := context.WithCancel(browser.ctx)
	defer cancelBrowser()
	defer context.AfterFunc(ctx, cancelBrowser)()

	if err := p.open(browserCtx); err != nil {
		return err
	}

	s := &stream{
		browser:  browserCtx,
		conn:     conn,
		recorder: &recorder{logger: p.config.Logger, start: time.Now()},
		maskedUp: map[string]bool{},
	}
	errs := make(chan error, 4)
	if err := s.start(errs); err != nil {
		return err
	}
	go func() { errs <- s.handleInputs(ctx, inputs) }()
	log.Info().Str("sessionId", p.config.SessionID).Msg("Web app session is streaming")

	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-browser.gone:
		return errBrowserStopped
	case err := <-errs:
		// Losing the browser also breaks whatever was using it, and that error can arrive first.
		if browser.ctx.Err() != nil {
			return errBrowserStopped
		}
		return err
	}
}

func (p *Proxy) open(ctx context.Context) error {
	openCtx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	response, err := chromedp.Run(openCtx, chromedp.NavigateResponse(p.config.URL))
	if err != nil {
		return fail("The gateway could not open this web app.", errors.New("failed to load the web app"))
	}
	if response != nil && response.Status >= 500 {
		return fail("The gateway could not open this web app.", fmt.Errorf("web app answered with status %d", response.Status))
	}
	if p.config.Password == "" {
		return nil
	}
	err = signIn(ctx, p.config.URL, p.config.Username, p.config.Password)
	switch {
	case errors.Is(err, errNoLoginForm):
		return fail("Infisical could not find a simple login form on this web app.", err)
	case errors.Is(err, errLoginRejected):
		return fail("The web app did not accept this account's login.", err)
	case err != nil:
		return fail("Infisical could not log in to this web app.", err)
	}
	return nil
}

type stream struct {
	browser  context.Context
	conn     net.Conn
	recorder *recorder
	// The page the session started on, after signing in. Home opens it and back stops there, so
	// neither lands on the login form.
	home       string
	firstEntry int64

	maskedUp     map[string]bool
	pressed      input.MouseButton
	lastClick    time.Time
	lastX, lastY float64
	clicksInARow int64
}

func (s *stream) record(event stampedEvent) error {
	if err := s.recorder.record(event); err != nil {
		return fail("The session ended because it could no longer be recorded.", fmt.Errorf("failed to record the session: %w", err))
	}
	return nil
}

func (s *stream) start(errs chan<- error) error {
	navigations := chromedp.Events(s.browser, page.FrameNavigated)
	inPage := chromedp.Events(s.browser, page.NavigatedWithinDocument)

	location, err := chromedp.Run(s.browser, chromedp.Location())
	if err != nil {
		return err
	}
	s.home = location
	history, err := chromedp.Call(s.browser, page.GetNavigationHistory, cdp.Empty{})
	if err != nil {
		return err
	}
	if i := int(history.CurrentIndex); i >= 0 && i < len(history.Entries) {
		s.firstEntry = history.Entries[i].ID
	}
	if err := sendControl(s.conn, map[string]any{"type": "ready", "width": pageWidth, "height": pageHeight}); err != nil {
		return err
	}
	if err := s.visited(location); err != nil {
		return err
	}

	go func() {
		for event, err := range navigations {
			if err != nil {
				return
			}
			if event.Frame == nil || event.Frame.ParentID != "" {
				continue
			}
			address := event.Frame.URL
			if event.Frame.UnreachableURL != "" {
				address = event.Frame.UnreachableURL
			}
			if err := s.visited(address); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		main := cdp.FrameID(chromedp.FromContext(s.browser).Target.TargetID)
		for event, err := range inPage {
			if err != nil {
				return
			}
			if event.FrameID != main {
				continue
			}
			if err := s.visited(event.URL); err != nil {
				errs <- err
				return
			}
		}
	}()

	return s.streamFrames(errs)
}

func (s *stream) streamFrames(errs chan<- error) error {
	frames := chromedp.Events(s.browser, page.ScreencastFrame)

	// Chromium can lose the last frame of a burst when acks are late, so every frame is acked at
	// once and the rate is limited here. The slot only ever holds the newest frame.
	latest := make(chan []byte, 1)
	go func() {
		for frame, err := range frames {
			if err != nil {
				return
			}
			_, _ = chromedp.Call(s.browser, page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: frame.SessionID})
			select {
			case <-latest:
			default:
			}
			latest <- frame.Data
		}
	}()
	go func() {
		for {
			select {
			case <-s.browser.Done():
				return
			case jpeg := <-latest:
				if err := s.sendFrame(jpeg); err != nil {
					errs <- err
					return
				}
				time.Sleep(time.Second / maxFramesPerSecond)
			}
		}
	}()

	quality := int64(jpegQuality)
	_, err := chromedp.Call(s.browser, page.StartScreencast, page.StartScreencastParams{
		Format: page.StartScreencastFormatJpeg, Quality: &quality, MaxWidth: pageWidth, MaxHeight: pageHeight,
	})
	return err
}

func (s *stream) visited(address string) error {
	if err := s.record(&navigationEvent{eventHeader{Type: "navigation"}, address}); err != nil {
		return err
	}
	return sendControl(s.conn, map[string]any{"type": "page", "url": address})
}

func (s *stream) sendFrame(jpeg []byte) error {
	if err := s.record(&frameEvent{eventHeader{Type: "frame"}, jpeg}); err != nil {
		return err
	}
	return send(s.conn, messageFrame, jpeg)
}

func (s *stream) handleInputs(ctx context.Context, inputs <-chan inputMessage) error {
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case message := <-inputs:
			if err := s.handleInput(message); err != nil {
				return err
			}
		}
	}
}

func (s *stream) handleInput(m inputMessage) error {
	switch m.Type {
	case "mouse":
		if err := s.record(&mouseEvent{eventHeader{Type: "mouse"}, m.Action, m.X, m.Y, m.Button}); err != nil {
			return err
		}
		return s.mouse(m)
	case "scroll":
		if err := s.record(&scrollEvent{eventHeader{Type: "scroll"}, m.X, m.Y, m.DeltaX, m.DeltaY}); err != nil {
			return err
		}
		_, err := chromedp.Call(s.browser, dispatchWheel, wheelParams{Type: "mouseWheel", X: m.X, Y: m.Y, DeltaX: m.DeltaX, DeltaY: m.DeltaY})
		return err
	case "navigate":
		if err := s.record(&navigateEvent{eventHeader{Type: "navigate"}, m.Action}); err != nil {
			return err
		}
		// A slow site must not hold up the user's next input, and a failed load is shown by the page.
		go s.navigate(m.Action)
		return nil
	default:
		return s.key(m)
	}
}

func (s *stream) navigate(action string) {
	switch action {
	case "home":
		_, _ = chromedp.Call(s.browser, page.Navigate, page.NavigateParams{URL: s.home})
	case "reload":
		_, _ = chromedp.Call(s.browser, page.Reload, page.ReloadParams{})
	default:
		history, err := chromedp.Call(s.browser, page.GetNavigationHistory, cdp.Empty{})
		if err != nil {
			return
		}
		next := int(history.CurrentIndex) + 1
		if action == "back" {
			next = int(history.CurrentIndex) - 1
			if history.Entries[history.CurrentIndex].ID == s.firstEntry {
				return
			}
		}
		if next < 0 || next >= len(history.Entries) {
			return
		}
		_, _ = chromedp.Call(s.browser, page.NavigateToHistoryEntry, page.NavigateToHistoryEntryParams{EntryID: history.Entries[next].ID})
	}
}

// cdproto drops deltas that are zero, but Chromium rejects a wheel event that lacks either one.
type wheelParams struct {
	Type   string  `json:"type"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	DeltaX float64 `json:"deltaX"`
	DeltaY float64 `json:"deltaY"`
}

var dispatchWheel = cdp.Command[wheelParams, cdp.Empty]{Method: input.CommandDispatchMouseEvent}

func (s *stream) mouse(m inputMessage) error {
	params := input.DispatchMouseEventParams{X: m.X, Y: m.Y, Modifiers: m.Modifiers, Button: input.MouseButton(m.Button)}
	switch m.Action {
	case "down":
		near := math.Abs(m.X-s.lastX) <= doubleClickSlack && math.Abs(m.Y-s.lastY) <= doubleClickSlack
		if near && time.Since(s.lastClick) < doubleClickWindow {
			s.clicksInARow++
		} else {
			s.clicksInARow = 1
		}
		s.lastClick, s.lastX, s.lastY, s.pressed = time.Now(), m.X, m.Y, params.Button
		params.Type, params.ClickCount = input.DispatchMouseEventTypeMousePressed, s.clicksInARow
	case "up":
		s.pressed = ""
		params.Type, params.ClickCount = input.DispatchMouseEventTypeMouseReleased, s.clicksInARow
	default:
		params.Type, params.Button = input.DispatchMouseEventTypeMouseMoved, s.pressed
	}
	_, err := chromedp.Call(s.browser, input.DispatchMouseEvent, params)
	return err
}

func (s *stream) key(m inputMessage) error {
	command, allowed := keyAllowed(m)
	if !allowed {
		return nil
	}
	masked := s.maskedUp[m.Code]
	if m.Action == "down" {
		masked = s.typingSecret()
		s.maskedUp[m.Code] = masked
	} else {
		delete(s.maskedUp, m.Code)
	}
	event := &keyEvent{eventHeader: eventHeader{Type: "key"}, Action: m.Action, Masked: masked}
	if !masked {
		event.Key, event.Code = m.Key, m.Code
	}
	if err := s.record(event); err != nil {
		return err
	}

	params := input.DispatchKeyEventParams{
		Type: input.DispatchKeyEventTypeKeyUp, Key: m.Key, Code: m.Code,
		WindowsVirtualKeyCode: m.KeyCode, Modifiers: m.Modifiers,
	}
	if m.Action == "down" {
		params.Type = input.DispatchKeyEventTypeKeyDown
		if command != "" {
			params.Commands = []string{command}
		} else {
			params.Text = m.Text
			if m.Key == "Enter" {
				// Without it Chromium sees the key but doesn't submit the form or add a line.
				params.Text = "\r"
			}
		}
	}
	_, err := chromedp.Call(s.browser, input.DispatchKeyEvent, params)
	return err
}

const typingSecretJS = `() => {
let el = document.activeElement;
for (;;) {
  if (!el) return false;
  if (el.shadowRoot && el.shadowRoot.activeElement) { el = el.shadowRoot.activeElement; continue; }
  if (el.tagName === 'IFRAME' || el.tagName === 'FRAME') {
    if (!el.contentDocument) return true;
    el = el.contentDocument.activeElement;
    continue;
  }
  return el.tagName === 'INPUT' && (el.type === 'password' || /password/.test(el.autocomplete));
}}`

// typingSecret says yes when it can't tell, so a password is never written down by mistake.
func (s *stream) typingSecret() bool {
	secret, err := call[bool](s.browser, typingSecretJS)
	return err != nil || secret
}
