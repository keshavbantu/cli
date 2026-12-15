package webapp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

var (
	errNoLoginForm   = errors.New("no simple login form found")
	errLoginRejected = errors.New("still on the login page after signing in")
)

const (
	loginFormTimeout   = 15 * time.Second
	loginResultTimeout = 15 * time.Second
	loginPollInterval  = 250 * time.Millisecond
	evaluateTimeout    = 2 * time.Second
)

const visiblePasswordsJS = `const usable = (el) => el.getClientRects().length > 0 && !el.disabled && !el.readOnly;
const passwords = [...document.querySelectorAll('input[type=password]')].filter(usable);`

const loginStateJS = `() => { ` + visiblePasswordsJS + `
return { ready: document.readyState === 'complete', passwords: passwords.length, document: performance.timeOrigin }; }`

// Checking the origin in the same call that fills the form means a redirect can't slip in between
// and hand the password to another site.
const fillLoginJS = `(url, username, password) => { ` + visiblePasswordsJS + `
if (location.origin !== new URL(url).origin || passwords.length !== 1) return false;
const field = passwords[0];
const setValue = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
const fill = (el, value) => {
  el.focus();
  setValue.call(el, value);
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
};
const names = [...(field.form || document).querySelectorAll('input:not([type]),input[type=text],input[type=email],input[type=tel]')]
  .filter((el) => usable(el) && el.compareDocumentPosition(field) & Node.DOCUMENT_POSITION_FOLLOWING);
if (names.length > 0) fill(names[names.length - 1], username);
fill(field, password);
return true; }`

const submitLoginJS = `() => { ` + visiblePasswordsJS + `
const form = passwords[0] && passwords[0].form;
const button = form && form.querySelector('button[type=submit],input[type=submit],button:not([type])');
if (!button) return false;
button.click();
return true; }`

type loginState struct {
	Ready     bool    `json:"ready"`
	Passwords int     `json:"passwords"`
	Document  float64 `json:"document"`
}

func call[T any](ctx context.Context, function string, args ...any) (T, error) {
	encoded := make([]string, len(args))
	for i, arg := range args {
		raw, err := json.Marshal(arg)
		if err != nil {
			var zero T
			return zero, err
		}
		encoded[i] = string(raw)
	}
	callCtx, cancel := context.WithTimeout(ctx, evaluateTimeout)
	defer cancel()
	return chromedp.Run(callCtx, chromedp.Evaluate[T]("("+function+")("+strings.Join(encoded, ",")+")"))
}

// poll retries through errors, since a page that is navigating fails calls until the next one loads.
func poll(ctx context.Context, timeout time.Duration, check func(loginState) bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		if state, err := call[loginState](ctx, loginStateJS); err == nil && check(state) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return false, nil
			}
			return false, ctx.Err()
		case <-time.After(loginPollInterval):
		}
	}
}

func signIn(ctx context.Context, address, username, password string) error {
	var before loginState
	found, err := poll(ctx, loginFormTimeout, func(s loginState) bool {
		before = s
		return s.Ready && s.Passwords == 1
	})
	if err != nil {
		return err
	}
	if !found {
		return errNoLoginForm
	}

	filled, err := call[bool](ctx, fillLoginJS, address, username, password)
	if err != nil {
		// The error can quote the script, which holds the password.
		return errors.New("failed to fill the login form")
	}
	if !filled {
		return errNoLoginForm
	}
	// Frameworks enable the submit button only after they have seen the new values.
	time.Sleep(loginPollInterval)
	submitted, err := call[bool](ctx, submitLoginJS)
	if err == nil && !submitted {
		err = chromedp.Do(ctx, chromedp.KeyEvent(kb.Enter))
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	signedIn, rejected := 0, 0
	done, err := poll(ctx, loginResultTimeout, func(s loginState) bool {
		switch {
		case !s.Ready:
			signedIn, rejected = 0, 0
		case s.Passwords == 0:
			signedIn, rejected = signedIn+1, 0
		case s.Document != before.Document:
			signedIn, rejected = 0, rejected+1
		default:
			signedIn = 0
		}
		return signedIn >= 2 || rejected >= 2
	})
	if err != nil {
		return err
	}
	if !done || signedIn < 2 {
		return errLoginRejected
	}
	return nil
}
