package webapp

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/inspector"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/rs/zerolog/log"
)

const (
	browserPathEnv      = "INFISICAL_PAM_CHROMIUM_PATH"
	browserCloseTimeout = 5 * time.Second
	popupURLTimeout     = 3 * time.Second
)

var browserNames = []string{
	"chrome-headless-shell", "headless-shell", "chromium", "chromium-browser", "google-chrome", "google-chrome-stable",
}

func findBrowser() string {
	if configured := os.Getenv(browserPathEnv); configured != "" {
		path, err := exec.LookPath(configured)
		if err != nil {
			return ""
		}
		return path
	}
	for _, name := range browserNames {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	if runtime.GOOS == "darwin" {
		if path, err := exec.LookPath("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"); err == nil {
			return path
		}
	}
	return ""
}

// IsSupported reports whether this gateway can run web app sessions. Chromium refuses to run as
// root with its sandbox on, and the sandbox is what contains a malicious page, so root is out.
func IsSupported() bool {
	return os.Geteuid() != 0 && findBrowser() != ""
}

type remoteBrowser struct {
	ctx    context.Context
	gone   <-chan struct{}
	closed func()
}

func startBrowser(egressAddress string) (*remoteBrowser, error) {
	path := findBrowser()
	if path == "" {
		return nil, fmt.Errorf("no Chromium found on this gateway")
	}
	profile, err := os.MkdirTemp("", "infisical-pam-web-")
	if err != nil {
		return nil, fmt.Errorf("failed to create browser profile: %w", err)
	}

	if err := writePreferences(profile); err != nil {
		_ = os.RemoveAll(profile)
		return nil, fmt.Errorf("failed to write browser preferences: %w", err)
	}

	options := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(path),
		chromedp.UserDataDir(profile),
		// The gateway's environment can hold its own tokens.
		chromedp.NoInheritEnv,
		chromedp.Env("PATH="+os.Getenv("PATH"), "HOME="+profile, "TMPDIR="+profile),
		chromedp.WindowSize(pageWidth, pageHeight),
		chromedp.ProxyServer(egressAddress),
		// Chromium skips the proxy for loopback addresses unless told not to.
		chromedp.Flag("proxy-bypass-list", "<-loopback>"),
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("disable-quic", true),
		chromedp.Flag("disable-features", "Translate,BlinkGenPropertyTrees,AutofillServerCommunication,PasswordLeakDetection,OptimizationHints"),
	)
	allocatorCtx, cancelAllocator := chromedp.NewExecAllocator(context.Background(), options...)
	ctx, cancel := chromedp.NewContext(allocatorCtx)
	b := &remoteBrowser{ctx: ctx, closed: func() {
		closeCtx, done := context.WithTimeout(ctx, browserCloseTimeout)
		_ = chromedp.Cancel(closeCtx)
		done()
		cancel()
		cancelAllocator()
		if err := os.RemoveAll(profile); err != nil {
			log.Warn().Err(err).Msg("Failed to delete web app browser profile")
		}
	}}

	if err := b.prepare(); err != nil {
		b.closed()
		return nil, fmt.Errorf("failed to start Chromium: %w", err)
	}
	return b, nil
}

// WebRTC sends UDP around the proxy. Headless shell only listens to the flag and full Chrome only
// to this preference, so both are set.
func writePreferences(profile string) error {
	dir := filepath.Join(profile, "Default")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "Preferences"), []byte(`{"webrtc":{"ip_handling_policy":"disable_non_proxied_udp"}}`), 0o600)
}

func (b *remoteBrowser) prepare() error {
	if err := chromedp.Do(b.ctx, chromedp.EmulateViewport(pageWidth, pageHeight)); err != nil {
		return err
	}
	if _, err := chromedp.CallBrowser(b.ctx, browser.SetDownloadBehavior, browser.SetDownloadBehaviorParams{
		Behavior: browser.SetDownloadBehaviorBehaviorDeny,
	}); err != nil {
		return err
	}
	// Full Chrome counts its toolbar in the window size, which would leave the page too short.
	// Headless shell has no toolbar and may not know the command, so a failure is fine there.
	if window, err := chromedp.CallBrowser(b.ctx, browser.GetWindowForTarget, browser.GetWindowForTargetParams{
		TargetID: chromedp.FromContext(b.ctx).Target.TargetID,
	}); err == nil {
		_, _ = chromedp.CallBrowser(b.ctx, browser.SetContentsSize, browser.SetContentsSizeParams{
			WindowID: window.WindowID, Width: pageWidth, Height: pageHeight,
		})
	}
	detached, err := chromedp.Detached(b.ctx)
	if err != nil {
		return err
	}
	b.watch(detached, chromedp.Events(b.ctx, inspector.TargetCrashed))
	go b.answerDialogs(chromedp.Events(b.ctx, page.JavascriptDialogOpening))
	go b.foldPopups(chromedp.BrowserEvents(b.ctx, target.TargetCreated))
	return nil
}

// Closing the page, the page crashing and the whole browser dying are each reported differently.
func (b *remoteBrowser) watch(detached <-chan struct{}, crashes func(func(inspector.EventTargetCrashed, error) bool)) {
	gone := make(chan struct{})
	b.gone = gone
	var once sync.Once
	go func() {
		for range crashes {
			break
		}
		once.Do(func() { close(gone) })
	}()
	go func() {
		select {
		case <-detached:
		case <-b.ctx.Done():
		}
		once.Do(func() { close(gone) })
	}()
}

// A dialog blocks the page until it is answered and never shows up in the stream. Confirmations
// are declined, because the user can't see what they would be agreeing to.
func (b *remoteBrowser) answerDialogs(dialogs func(func(page.EventJavascriptDialogOpening, error) bool)) {
	for dialog, err := range dialogs {
		if err != nil {
			return
		}
		accept := dialog.Type == page.DialogTypeAlert || dialog.Type == page.DialogTypeBeforeunload
		_, _ = chromedp.Call(b.ctx, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: accept})
	}
}

// Only the main tab is streamed and recorded, so a page that opens another one is moved into it.
func (b *remoteBrowser) foldPopups(targets func(func(target.EventTargetCreated, error) bool)) {
	main := chromedp.FromContext(b.ctx).Target.TargetID
	for created, err := range targets {
		if err != nil {
			return
		}
		if created.TargetInfo.Type == "page" && created.TargetInfo.TargetID != main {
			go b.foldPopup(main, created.TargetInfo.TargetID)
		}
	}
}

func (b *remoteBrowser) foldPopup(main, popup target.ID) {
	address := ""
	for deadline := time.Now().Add(popupURLTimeout); address == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		targets, err := chromedp.Targets(b.ctx)
		if err != nil {
			return
		}
		for _, info := range targets {
			if info.TargetID == popup && strings.HasPrefix(info.URL, "http") {
				address = info.URL
			}
		}
	}
	_, _ = chromedp.CallBrowser(b.ctx, target.CloseTarget, target.CloseTargetParams{TargetID: popup})
	_, _ = chromedp.CallBrowser(b.ctx, target.ActivateTarget, target.ActivateTargetParams{TargetID: main})
	if address != "" {
		_, _ = chromedp.Call(b.ctx, page.Navigate, page.NavigateParams{URL: address})
	}
}
