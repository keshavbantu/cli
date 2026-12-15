package webapp

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/net/idna"
)

const (
	egressDialTimeout = 15 * time.Second
	maxBlockedLogged  = 100
)

// egressProxy is the only way out for one session's Chromium. The gateway can reach the whole
// private network, so the page must not be able to reach it through the browser.
type egressProxy struct {
	sessionID string
	allowed   map[string]bool
	listener  net.Listener
	server    *http.Server
	forward   *httputil.ReverseProxy

	mu      sync.Mutex
	blocked map[string]bool
}

func startEgressProxy(sessionID string, target *url.URL, extraHosts []string) (*egressProxy, error) {
	allowed := make(map[string]bool, len(extraHosts)+1)
	for _, hostPort := range append([]string{urlHostPort(target)}, extraHosts...) {
		normalized, err := normalizeHostPort(hostPort)
		if err != nil {
			return nil, err
		}
		allowed[normalized] = true
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("failed to start egress proxy: %w", err)
	}
	p := &egressProxy{
		sessionID: sessionID,
		allowed:   allowed,
		listener:  listener,
		blocked:   map[string]bool{},
		forward: &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) { r.Out.Host = r.In.URL.Host },
			Transport: &http.Transport{
				DialContext:        (&net.Dialer{Timeout: egressDialTimeout}).DialContext,
				DisableCompression: true,
				IdleConnTimeout:    30 * time.Second,
			},
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "The gateway could not reach this site.", http.StatusBadGateway)
			},
		},
	}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = p.server.Serve(listener) }()
	return p, nil
}

func (p *egressProxy) address() string { return "http://" + p.listener.Addr().String() }

func (p *egressProxy) close() {
	_ = p.server.Close()
	p.forward.Transport.(*http.Transport).CloseIdleConnections()
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hostPort := r.Host
	if r.Method != http.MethodConnect {
		if r.URL.Scheme != "http" || r.URL.Host == "" {
			http.Error(w, "Not supported.", http.StatusBadRequest)
			return
		}
		hostPort = urlHostPort(r.URL)
	}
	normalized, err := normalizeHostPort(hostPort)
	if err != nil || !p.allowed[normalized] {
		p.logBlocked(hostPort)
		http.Error(w, "This site is not allowed in this session.", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, normalized)
		return
	}
	p.forward.ServeHTTP(w, r)
}

func (p *egressProxy) logBlocked(destination string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.blocked[destination] || len(p.blocked) >= maxBlockedLogged {
		return
	}
	p.blocked[destination] = true
	log.Info().Str("sessionId", p.sessionID).Str("destination", destination).Msg("Blocked web app session from reaching a site that is not allowed")
}

func (p *egressProxy) tunnel(w http.ResponseWriter, hostPort string) {
	upstream, err := net.DialTimeout("tcp", hostPort, egressDialTimeout)
	if err != nil {
		http.Error(w, "The gateway could not reach this site.", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Not supported.", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(upstream, buffered)
		_ = upstream.Close()
	}()
	_, _ = io.Copy(client, upstream)
}

func urlHostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func normalizeHostPort(hostPort string) (string, error) {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("invalid host and port %q", hostPort)
	}
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), port), nil
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		ascii = strings.ToLower(host)
	}
	return net.JoinHostPort(ascii, port), nil
}
