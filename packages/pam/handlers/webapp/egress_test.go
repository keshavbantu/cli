package webapp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestEgressProxy_OnlyReachesAllowedHostAndPort(t *testing.T) {
	var forwardedFor string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardedFor = r.Header.Get("X-Forwarded-For")
		_, _ = io.WriteString(w, "app")
	}))
	defer app.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "secure") }))
	defer secure.Close()
	reached := false
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()

	proxy, err := startEgressProxy("s", mustParse(t, app.URL), []string{secure.Listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	transport := secure.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(mustParse(t, proxy.address()))
	client := &http.Client{Transport: transport}

	for _, address := range []string{app.URL, secure.URL} {
		response, err := client.Get(address)
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", address, response.StatusCode)
		}
	}
	if forwardedFor != "" {
		t.Errorf("app was told about the proxy: %q", forwardedFor)
	}

	if _, err := client.Get(other.URL); err == nil || reached {
		t.Errorf("reached another port on the same host: err = %v", err)
	}
	for _, address := range []string{
		strings.Replace(other.URL, "https", "http", 1),
		strings.Replace(app.URL, "127.0.0.1", "localhost", 1),
		"http://169.254.169.254/latest/meta-data", "http://example.com", proxy.address(),
	} {
		response, err := client.Get(address)
		if err != nil {
			t.Fatalf("%s: %v", address, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", address, response.StatusCode)
		}
	}
}

func TestNormalizeHostPort(t *testing.T) {
	for raw, want := range map[string]string{
		"App.Corp:8443": "app.corp:8443", "[::1]:80": "[::1]:80", "bücher.example:80": "xn--bcher-kva.example:80",
		"app.corp": "", ":80": "", "app.corp:": "",
	} {
		got, err := normalizeHostPort(raw)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("%q: got %q, %v", raw, got, err)
		}
	}
}
