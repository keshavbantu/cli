package webapp

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Infisical/infisical-merge/packages/pam/session"
)

const (
	testUser     = "ops@corp.test"
	testPassword = "unique-Passw0rd-7f3a"
)

const loginPage = `<form method=post action=/login><input name=u type=text><input name=p type=password><button>Sign in</button></form>`

const appPage = `<!doctype html><style>body{margin:0;height:3000px}#box{position:fixed;right:0;top:0;width:200px;height:200px;background:rgb(255,0,0)}
button,input,a{position:absolute;left:40px;width:160px;height:30px}</style>
<button id=toggle style="top:40px">Toggle</button><form onsubmit="report('submitted');return false"><input id=text style="top:100px"></form><a style="top:160px" href="/secret">secret</a>
<a style="top:220px" href="%[1]s/link">link</a><a style="top:260px" href="/redirect">redirect</a>
<button style="top:300px" onclick="fetch('%[1]s/fetch',{mode:'no-cors'}).finally(()=>report('fetched'))">fetch</button>
<a style="top:340px" href="/popup" target=_blank>popup</a><button style="top:380px" onclick="alert('hi');report('alerted')">alert</button>
<a style="top:420px" href="/download">download</a><a style="top:460px" href="/busy">busy</a>
<button style="top:500px" onclick="report(confirm('sure?')?'confirmed':'declined')">confirm</button>
<button style="top:540px" onclick="rtc()">webrtc</button>
<button style="top:580px" onclick="report('hung').then(()=>{for(;;);})">hang</button><div id=box></div>
<script>let n=0;const report=(v)=>fetch('/report',{method:'POST',body:v});
toggle.onclick=()=>{n++;box.style.background=n%%2?'rgb(0,0,255)':'rgb(255,0,0)';report('clicks='+n)};
text.oninput=()=>report('text='+text.value);onscroll=()=>report('scroll='+scrollY);
const rtc=()=>{const c=new RTCPeerConnection({iceServers:[{urls:'stun:%[2]s'}]});c.createDataChannel('x');c.onicegatheringstatechange=()=>{if(c.iceGatheringState==='complete')report('ice done')};c.createOffer().then(o=>c.setLocalDescription(o));setTimeout(()=>report('ice waited'),3000)}</script>`

type testApp struct {
	*httptest.Server
	other     *httptest.Server
	stun      net.PacketConn
	login     string
	mu        sync.Mutex
	reports   []string
	otherHits []string
	stunHits  int
}

func (a *testApp) reported(value string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Contains(a.reports, value)
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	a := &testApp{login: loginPage}
	a.other = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.otherHits = append(a.otherHits, r.URL.Path)
		a.mu.Unlock()
		_, _ = io.WriteString(w, loginPage)
	}))
	t.Cleanup(a.other.Close)
	stun, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a.stun = stun
	t.Cleanup(func() { _ = stun.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			if _, _, err := stun.ReadFrom(buf); err != nil {
				return
			}
			a.mu.Lock()
			a.stunHits++
			a.mu.Unlock()
		}
	}()
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/login":
			if r.FormValue("u") == testUser && r.FormValue("p") == testPassword {
				http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/"})
			}
			http.Redirect(w, r, "/?signed-in", http.StatusSeeOther)
		case "/report":
			body, _ := io.ReadAll(r.Body)
			a.mu.Lock()
			a.reports = append(a.reports, string(body))
			a.mu.Unlock()
		case "/redirect":
			http.Redirect(w, r, a.other.URL+"/redirected", http.StatusFound)
		case "/secret":
			_, _ = io.WriteString(w, `<input type=password autofocus oninput="fetch('/report',{method:'POST',body:'secret='+this.value})">`)
		case "/popup":
			_, _ = io.WriteString(w, `<body style="margin:0;background:rgb(0,255,0)">`)
		case "/download":
			w.Header().Set("Content-Disposition", "attachment; filename=secret.bin")
			_, _ = w.Write(bytes.Repeat([]byte("downloaded"), 1000))
		case "/busy":
			_, _ = io.WriteString(w, `<canvas id=c width=1280 height=800></canvas><script>let i=0;const x=c.getContext('2d');(function d(){x.fillStyle='hsl('+(i++*7%360)+',80%,50%)';x.fillRect(0,0,1280,800);requestAnimationFrame(d)})()</script>`)
		default:
			if _, err := r.Cookie("session"); err != nil {
				_, _ = io.WriteString(w, a.login)
				return
			}
			fmt.Fprintf(w, appPage, a.other.URL, stun.LocalAddr())
		}
	}))
	t.Cleanup(a.Server.Close)
	return a
}

type memoryLogger struct {
	mu     sync.Mutex
	events []session.SessionEvent
	broken bool
}

func (l *memoryLogger) LogSessionEvent(event session.SessionEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken {
		return errors.New("disk full")
	}
	l.events = append(l.events, event)
	return nil
}

func (l *memoryLogger) fail() {
	l.mu.Lock()
	l.broken = true
	l.mu.Unlock()
}

func (l *memoryLogger) recorded(t *testing.T, eventType string) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, event := range l.events {
		if event.ChannelType != session.SessionChannelWeb {
			t.Fatalf("channel type %q", event.ChannelType)
		}
		var data map[string]any
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data["type"] == eventType {
			out = append(out, data)
		}
	}
	return out
}

type testTab struct {
	t      *testing.T
	conn   net.Conn
	logger *memoryLogger
	done   chan error

	mu     sync.Mutex
	frames [][]byte
	ready  bool
	ended  string
	page   string
	raw    bytes.Buffer
}

func openTab(t *testing.T, app *testApp, change func(*Config)) *testTab {
	t.Helper()
	if !IsSupported() {
		t.Skip("no Chromium on this machine")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}

	tab := &testTab{t: t, conn: client, logger: &memoryLogger{}, done: make(chan error, 1)}
	config := Config{URL: app.URL, Username: testUser, Password: testPassword, SessionID: "test", Logger: tab.logger}
	if change != nil {
		change(&config)
	}
	go func() { tab.done <- NewProxy(config).HandleConnection(context.Background(), server) }()
	go tab.read()
	t.Cleanup(func() {
		_ = client.Close()
		select {
		case <-tab.done:
		case <-time.After(20 * time.Second):
			t.Error("the session did not stop after its tab closed")
		}
	})
	return tab
}

func (tab *testTab) read() {
	for {
		var header [5]byte
		if _, err := io.ReadFull(tab.conn, header[:]); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(header[:4])-1)
		if _, err := io.ReadFull(tab.conn, body); err != nil {
			return
		}
		tab.mu.Lock()
		if header[4] == messageFrame {
			tab.frames = append(tab.frames, body)
		} else {
			tab.raw.Write(body)
			var control map[string]any
			_ = json.Unmarshal(body, &control)
			if control["type"] == "ready" {
				tab.ready = true
			} else if control["type"] == "page" {
				tab.page, _ = control["url"].(string)
			} else if reason, ok := control["reason"].(string); ok {
				tab.ended = reason
			}
		}
		tab.mu.Unlock()
	}
}

func (tab *testTab) state() (frames int, ready bool, ended string) {
	tab.mu.Lock()
	defer tab.mu.Unlock()
	return len(tab.frames), tab.ready, tab.ended
}

func (tab *testTab) waitFor(what string, check func() bool) {
	tab.t.Helper()
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if check() {
			return
		}
	}
	_, ready, ended := tab.state()
	tab.t.Fatalf("timed out waiting for %s (ready %v, ended %q)", what, ready, ended)
}

func (tab *testTab) waitReady() {
	tab.t.Helper()
	tab.waitFor("the first frame", func() bool { n, ready, _ := tab.state(); return ready && n > 0 })
}

func (tab *testTab) waitPage(address string) {
	tab.t.Helper()
	tab.waitFor(address, func() bool { tab.mu.Lock(); defer tab.mu.Unlock(); return tab.page == address })
}

func (tab *testTab) waitEnded(contains string) {
	tab.t.Helper()
	tab.waitFor("the session to end", func() bool { _, _, ended := tab.state(); return ended != "" })
	if _, _, ended := tab.state(); !strings.Contains(ended, contains) {
		tab.t.Errorf("ended with %q, want it to mention %q", ended, contains)
	}
}

func (tab *testTab) send(format string, args ...any) {
	tab.t.Helper()
	if err := writeMessage(tab.conn, messageInput, fmt.Appendf(nil, format, args...)); err != nil {
		tab.t.Fatal(err)
	}
}

func (tab *testTab) click(x, y int) {
	tab.send(`{"type":"mouse","action":"down","x":%d,"y":%d,"button":"left","modifiers":0}`, x, y)
	tab.send(`{"type":"mouse","action":"up","x":%d,"y":%d,"button":"left","modifiers":0}`, x, y)
}

func (tab *testTab) typeText(text string) {
	for _, r := range text {
		code := fmt.Sprintf("Key%c", r)
		tab.send(`{"type":"key","action":"down","key":"%c","code":"%s","keyCode":0,"text":"%c","modifiers":0}`, r, code, r)
		tab.send(`{"type":"key","action":"up","key":"%c","code":"%s","keyCode":0,"text":"","modifiers":0}`, r, code)
	}
}

func decode(t *testing.T, frame []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func (tab *testTab) colorAt(x, y int) (r, g, b uint32) {
	tab.mu.Lock()
	frame := tab.frames[len(tab.frames)-1]
	tab.mu.Unlock()
	r, g, b, _ = decode(tab.t, frame).At(x, y).RGBA()
	return r, g, b
}

func TestSession_LogsInThenStreamsRecordsAndTakesInput(t *testing.T) {
	app := newTestApp(t)
	tab := openTab(t, app, nil)
	tab.waitReady()
	if size := decode(t, tab.frames[0]).Bounds().Size(); size != image.Pt(pageWidth, pageHeight) {
		t.Errorf("frame size %v", size)
	}

	for i := 0; i < 7; i++ {
		tab.click(100, 55)
	}
	tab.waitFor("seven clicks", func() bool { return app.reported("clicks=7") })
	time.Sleep(500 * time.Millisecond)
	if r, _, b := tab.colorAt(1250, 50); b <= r {
		t.Error("the last frame is older than the page")
	}

	tab.click(100, 115)
	tab.typeText("hello")
	tab.waitFor("typed text", func() bool { return app.reported("text=hello") })
	tab.send(`{"type":"key","action":"down","key":"Enter","code":"Enter","keyCode":13,"text":"","modifiers":0}`)
	tab.waitFor("enter to submit the form", func() bool { return app.reported("submitted") })
	tab.send(`{"type":"key","action":"down","key":"F12","code":"F12","keyCode":123,"text":"","modifiers":0}`)
	tab.send(`{"type":"scroll","x":600,"y":600,"deltaX":0,"deltaY":300}`)
	tab.waitFor("scroll", func() bool { return app.reported("scroll=300") })
	tab.send(`{"type":"scroll","x":600,"y":600,"deltaX":0,"deltaY":-300}`)
	tab.waitFor("scroll back", func() bool { return app.reported("scroll=0") })

	tab.click(60, 175)
	tab.waitFor("the password page", func() bool {
		visited := tab.logger.recorded(t, "navigation")
		return strings.HasSuffix(visited[len(visited)-1]["url"].(string), "/secret")
	})
	time.Sleep(300 * time.Millisecond)
	tab.typeText("zq")
	tab.waitFor("typed secret", func() bool { return app.reported("secret=zq") })

	sent, _, _ := tab.state()
	if recorded := len(tab.logger.recorded(t, "frame")); recorded < sent {
		t.Errorf("recorded %d frames but sent %d", recorded, sent)
	}
	masked := 0
	for _, key := range tab.logger.recorded(t, "key") {
		if key["key"] == "z" || key["key"] == "q" || key["key"] == "F12" {
			t.Errorf("recorded %v", key)
		}
		if key["masked"] == true {
			masked++
		}
	}
	if masked != 4 {
		t.Errorf("%d masked keys, want 4", masked)
	}
	if len(tab.logger.recorded(t, "navigation")) == 0 || len(tab.logger.recorded(t, "mouse")) < 14 || len(tab.logger.recorded(t, "scroll")) != 2 {
		t.Error("navigation, mouse or scroll events are missing")
	}
	last := -1.0
	tab.logger.mu.Lock()
	defer tab.logger.mu.Unlock()
	for _, event := range tab.logger.events {
		if event.ElapsedTime <= last {
			t.Fatalf("time went from %v to %v", last, event.ElapsedTime)
		}
		last = event.ElapsedTime
		if bytes.Contains(event.Data, []byte(testPassword)) {
			t.Error("the password is in the recording")
		}
	}
	if strings.Contains(tab.raw.String(), testPassword) {
		t.Error("the password was sent to the tab")
	}
}

func TestSession_OpensWithoutLoginWhenNoPasswordIsSaved(t *testing.T) {
	app := newTestApp(t)
	app.login = `<h1>Team wiki</h1>`
	openTab(t, app, func(c *Config) { c.Password = "" }).waitReady()
}

func TestSession_CannotReachOtherSites(t *testing.T) {
	app := newTestApp(t)
	tab := openTab(t, app, nil)
	tab.waitReady()
	tab.click(60, 315)
	tab.waitFor("fetch", func() bool { return app.reported("fetched") })
	tab.click(100, 555)
	tab.waitFor("WebRTC", func() bool { return app.reported("ice waited") })
	tab.click(60, 275)
	tab.waitPage(app.other.URL + "/redirected")
	app.mu.Lock()
	defer app.mu.Unlock()
	if len(app.otherHits) != 0 || app.stunHits != 0 {
		t.Errorf("reached %v, and %d WebRTC packets went around the proxy", app.otherHits, app.stunHits)
	}
}

func TestSession_LeavesABlockedPageWithoutDisconnecting(t *testing.T) {
	app := newTestApp(t)
	tab := openTab(t, app, nil)
	tab.waitReady()
	tab.waitPage(app.URL + "/?signed-in")
	for _, action := range []string{"back", "home"} {
		tab.click(60, 235)
		tab.waitPage(app.other.URL + "/link")
		tab.send(`{"type":"navigate","action":"%s"}`, action)
		tab.waitPage(app.URL + "/?signed-in")
		time.Sleep(300 * time.Millisecond)
	}

	tab.send(`{"type":"navigate","action":"back"}`)
	tab.waitPage(app.other.URL + "/link")
	tab.send(`{"type":"navigate","action":"back"}`)
	tab.waitPage(app.URL + "/?signed-in")
	tab.send(`{"type":"navigate","action":"back"}`)
	time.Sleep(700 * time.Millisecond)
	tab.waitPage(app.URL + "/?signed-in")
	tab.click(60, 175)
	tab.waitPage(app.URL + "/secret")
	if len(app.otherHits) != 0 {
		t.Errorf("reached %v", app.otherHits)
	}
}

func TestSession_PageThingsThatCouldEscapeTheStream(t *testing.T) {
	app := newTestApp(t)
	tab := openTab(t, app, nil)
	tab.waitReady()
	tab.click(100, 395)
	tab.waitFor("alert", func() bool { return app.reported("alerted") })
	tab.click(100, 515)
	tab.waitFor("confirm", func() bool { return app.reported("declined") })
	tab.click(60, 435)
	time.Sleep(time.Second)
	tab.click(100, 55)
	tab.waitFor("the page after a download", func() bool { return app.reported("clicks=1") })

	tab.click(60, 355)
	tab.waitFor("the popup in the main view", func() bool {
		r, g, b := tab.colorAt(600, 600)
		return g > r+10000 && g > b+10000
	})
}

func TestSession_FrameRateIsCapped(t *testing.T) {
	app := newTestApp(t)
	tab := openTab(t, app, nil)
	tab.waitReady()
	tab.click(60, 475)
	time.Sleep(time.Second)
	before, _, _ := tab.state()
	time.Sleep(3 * time.Second)
	after, _, _ := tab.state()
	if perSecond := float64(after-before) / 3; perSecond > maxFramesPerSecond+1 || perSecond < 5 {
		t.Errorf("%.1f frames a second", perSecond)
	}
}

func TestSession_EndsWithAReason(t *testing.T) {
	t.Run("wrong credentials", func(t *testing.T) {
		tab := openTab(t, newTestApp(t), func(c *Config) { c.Password = "wrong" })
		tab.waitEnded("did not accept")
	})
	t.Run("no login form", func(t *testing.T) {
		app := newTestApp(t)
		app.login = `<a href="/sso">Continue with SSO</a>`
		openTab(t, app, nil).waitEnded("login form")
	})
	t.Run("login form on another allowed host", func(t *testing.T) {
		app := newTestApp(t)
		app.login = `<script>location = "` + app.other.URL + `"</script>`
		tab := openTab(t, app, func(c *Config) { c.AllowedHosts = []string{app.other.Listener.Addr().String()} })
		tab.waitEnded("login form")
		for _, hit := range app.otherHits {
			if hit == "/login" {
				t.Error("signed in on another site")
			}
		}
	})
	t.Run("app is down", func(t *testing.T) {
		app := newTestApp(t)
		app.Server.Close()
		openTab(t, app, nil).waitEnded("could not open")
	})
	t.Run("raw CDP", func(t *testing.T) {
		tab := openTab(t, newTestApp(t), nil)
		tab.waitReady()
		tab.send(`{"id":1,"method":"Runtime.evaluate","params":{"expression":"1"}}`)
		tab.waitEnded("didn't understand")
	})
	t.Run("recording fails", func(t *testing.T) {
		tab := openTab(t, newTestApp(t), nil)
		tab.waitReady()
		tab.logger.fail()
		tab.click(100, 55)
		tab.waitEnded("no longer be recorded")
		sent, _, _ := tab.state()
		if recorded := len(tab.logger.recorded(t, "frame")); sent > recorded {
			t.Errorf("sent %d frames but recorded %d", sent, recorded)
		}
	})
}

func TestSession_StopsWhenTheTabClosesOnAHungPage(t *testing.T) {
	app := newTestApp(t)
	tab := openTab(t, app, nil)
	tab.waitReady()
	tab.click(100, 595)
	tab.waitFor("the page to hang", func() bool { return app.reported("hung") })
	time.Sleep(300 * time.Millisecond)
	for range 5 {
		tab.click(100, 55)
	}
}

func TestSession_LeavesNothingBehind(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	first, second := newTestApp(t), newTestApp(t)
	one, two := openTab(t, first, nil), openTab(t, second, nil)
	one.waitReady()
	two.waitReady()
	profiles, _ := filepath.Glob(filepath.Join(temp, "infisical-pam-web-*"))
	if len(profiles) != 2 {
		t.Fatalf("%d browser profiles for two sessions", len(profiles))
	}
	_ = one.conn.Close()
	if err := <-one.done; err != nil {
		t.Errorf("closing the tab is not an error: %v", err)
	}
	one.done <- nil
	two.click(100, 55)
	two.waitFor("the other session", func() bool { return second.reported("clicks=1") })
	_ = two.conn.Close()
	<-two.done
	two.done <- nil
	if left, _ := os.ReadDir(temp); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestSession_EndsWhenChromiumCrashes(t *testing.T) {
	for name, pattern := range map[string]string{"the browser": "", "only the page": "--type=renderer"} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			tab := openTab(t, newTestApp(t), nil)
			tab.waitReady()
			pids, err := exec.Command("pgrep", "-f", "user-data-dir="+temp).Output()
			if err != nil {
				t.Skip("could not find the browser process")
			}
			main := strings.Fields(string(pids))[0]
			if pattern == "" {
				err = exec.Command("kill", "-9", main).Run()
			} else {
				err = exec.Command("pkill", "-9", "-P", main, "-f", "--", pattern).Run()
			}
			if err != nil {
				t.Fatal(err)
			}
			tab.waitEnded("stopped")
			<-tab.done
			tab.done <- nil
			if left, _ := os.ReadDir(temp); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}
