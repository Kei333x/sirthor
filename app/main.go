// SirThor: a minimal, privacy-minded BitTorrent client for Windows, inspired by
// webtor.io and built on the same engine (github.com/anacrolix/torrent).
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

type instanceInfo struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

// exit undoes what main sets up. Each step runs once, whichever path gets there first: the window
// closing, a fatal error, or Windows ending the session. Main goroutine (the UI thread) only.
var exit shutdown

type shutdown struct {
	eng      *Engine
	instance string // instance.json, once written
	profile  string // this session's WebView2 profile
	engOnce  sync.Once
	instOnce sync.Once
}

// closeEngine stops the torrent client; with it goes running.lock, so the next start does not
// re-check every torrent.
func (s *shutdown) closeEngine() {
	s.engOnce.Do(func() {
		if s.eng != nil {
			s.eng.Close()
		}
	})
}

// removeInstance deletes instance.json, which holds the API token.
func (s *shutdown) removeInstance() {
	s.instOnce.Do(func() {
		if s.instance != "" {
			_ = os.Remove(s.instance)
		}
	})
}

// removeProfile deletes the WebView2 profile (V-06), waiting for the browser processes to let go.
func (s *shutdown) removeProfile(tries int) {
	if s.profile == "" {
		return
	}
	for i := range tries {
		if os.RemoveAll(s.profile) == nil {
			return
		}
		if i < tries-1 {
			time.Sleep(300 * time.Millisecond)
		}
	}
}

// exitProcess is os.Exit, replaced in tests.
var exitProcess = os.Exit

// endSession runs inside WM_ENDSESSION: Windows may end the process as soon as it returns and
// allows only a few seconds. The profile goes last; the next start deletes what is left of it.
// The process then exits by itself: the engine cannot start again, and without instance.json a
// later launch could not reach it, so staying alive (a shutdown cancelled after this message, or
// the Restart Manager) would leave a stopped SirThor nobody can raise. Deferred, so a panic in a
// step still ends the process.
func (s *shutdown) endSession() {
	defer exitProcess(0)
	defer recoverQuiet()
	s.closeEngine()
	s.removeInstance()
	s.removeProfile(2)
}

func main() {
	hardenProcess()
	// The torrent library pulls in envpprof: with GOPPROF set it serves pprof and expvar on
	// localhost without any check, and the heap holds the API token and the stream key.
	if os.Getenv("GOPPROF") != "" {
		fatal("The GOPPROF environment variable is set: SirThor will not start, because it would give every program " +
			"on this computer unprotected access to diagnostics. Remove the variable and start SirThor again.")
	}
	if os.Getenv("SIRTHOR_DEBUG") == "" {
		debug.SetTraceback("none") // V-17: no goroutine dumps with names or addresses
	}
	installResolverHook()

	dir, err := appDataDir()
	if err != nil {
		fatal("Data folder not available: " + err.Error())
	}
	st := &store{dir: dir}

	magnet := ""
	for _, a := range os.Args[1:] {
		if strings.HasPrefix(strings.ToLower(a), "magnet:") {
			magnet = a
		}
	}

	first, mutex := singleInstance()
	if !first {
		if mutex, first = handOff(st, magnet, mutex); !first {
			return
		}
	}
	defer windows.CloseHandle(mutex)

	eng := newEngine(st)
	exit.eng = eng
	eng.Start()

	srv, err := newServer(eng)
	if err != nil {
		fatal("Could not start the local server: " + err.Error())
	}
	go func() {
		defer recoverQuiet()
		_ = srv.Serve()
	}()
	if st.writeJSON(st.instancePath(), instanceInfo{Port: srv.port, Token: srv.token}) == nil {
		exit.instance = st.instancePath()
	}
	if magnet != "" {
		_, _ = eng.QueueExternal(magnet)
	}

	// V-06: a fresh WebView2 profile per session, deleted on exit, with caches disabled.
	cleanupWebViewProfiles(dir)
	exit.profile = filepath.Join(dir, "wv2-"+randomToken(6))
	// Set here, so nothing inherited from the environment reaches the browser process. Background
	// networking, component updates and domain reliability reports would all contact Microsoft
	// or Google without the user asking.
	os.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS",
		"--disk-cache-size=1 --media-cache-size=1 --disable-features=AutofillServerCommunication --no-pings "+
			"--disable-background-networking --disable-component-update --disable-domain-reliability")

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     os.Getenv("SIRTHOR_DEBUG") != "",
		DataPath:  exit.profile,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title: "SirThor", Width: dpiScaled(1100), Height: dpiScaled(760), Center: true, IconId: iconResourceID,
		},
	})
	if w == nil {
		fatal("Cannot open the window: SirThor needs the Microsoft Edge WebView2 Runtime (already included in Windows 11).")
	}
	hwnd := uintptr(w.Window())
	srv.hwnd.Store(hwnd)
	raise := func() { w.Dispatch(func() { showMainWindow(hwnd) }) }
	srv.onRaise.Store(&raise)
	var tr *tray
	if subclassMainWindow(hwnd, exit.endSession) == nil {
		// Closing the window hides it to the tray, so downloads keep running; Exit in the icon's menu quits.
		tr, _ = newTray(hwnd)
	}

	// The API token reaches only our own origin; any other page loaded by mistake gets nothing.
	w.Init(fmt.Sprintf(`(function(){if(location.origin===%q){Object.defineProperty(window,"__WT",{value:%q});}})();`,
		srv.origin(), srv.token))
	w.Navigate(srv.origin() + "/")
	w.Run()

	// The window is gone. The engine stops first, so running.lock goes even if the profile takes a
	// while. instance.json goes last: a launch in the meantime finds this instance closing, waits
	// for it to exit and starts in its place, instead of giving up and losing its magnet link.
	exit.closeEngine()
	tr.Close()
	exit.removeProfile(10)
	exit.removeInstance()
}

// handOff passes the magnet link, or a request to show the window, to the running instance. An
// instance that is starting or closing cannot take it yet: then handOff keeps trying for a while
// and, if that instance exits meanwhile, returns the new mutex and true to start in its place.
func handOff(st *store, magnet string, mutex windows.Handle) (windows.Handle, bool) {
	allowAnyForeground()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if sendToRunningInstance(st, magnet) {
			break
		}
		// This handle keeps the mutex alive: close it before looking again.
		windows.CloseHandle(mutex)
		time.Sleep(400 * time.Millisecond)
		var first bool
		if first, mutex = singleInstance(); first {
			return mutex, true
		}
	}
	windows.CloseHandle(mutex)
	return 0, false
}

// sendToRunningInstance reports whether the running instance gave an answer that settles the
// request: accepted, or refused as invalid. Anything else (no instance.json yet, a stale one,
// an instance that is closing) is worth another try.
func sendToRunningInstance(st *store, magnet string) bool {
	var info instanceInfo
	b, err := os.ReadFile(st.instancePath())
	if err != nil || json.Unmarshal(b, &info) != nil || info.Port <= 0 || info.Port > 65535 {
		return false
	}
	path, body := "/api/raise", []byte("{}")
	if magnet != "" {
		path = "/api/external"
		body, _ = json.Marshal(map[string]string{"magnet": magnet})
	}
	req, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d%s", info.Port, path), bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-SirThor-Token", info.Token)
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest
}

func cleanupWebViewProfiles(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, "wv2-*"))
	for _, m := range matches {
		_ = os.RemoveAll(m)
	}
}

// fatal stops what is already running, shows the error and exits.
func fatal(msg string) {
	exit.closeEngine()
	exit.removeInstance()
	exit.removeProfile(1)
	t, _ := windows.UTF16PtrFromString("SirThor")
	m, _ := windows.UTF16PtrFromString(msg)
	windows.MessageBox(0, m, t, windows.MB_ICONERROR|windows.MB_OK)
	os.Exit(1)
}
