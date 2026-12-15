package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Settings are the user's choices.
type Settings struct {
	DownloadDir   string `json:"downloadDir"`
	VPNAdapter    string `json:"vpnAdapter"`    // "" = kill-switch off (P-01, P-02 optional)
	RequireVPN    bool   `json:"requireVpn"`    // P-02: never download without the VPN adapter
	Encryption    string `json:"encryption"`    // P-04: "preferred" | "required"
	DHT           bool   `json:"dht"`           // P-05
	SeedMode      string `json:"seedMode"`      // P-08: "stop" | "ratio" | "forever"
	AllowLANPeers bool   `json:"allowLanPeers"` // V-04
	BlocklistFile string `json:"blocklistFile"` // P-09
	Incognito     bool   `json:"incognito"`     // P-12
	DownKBps      int    `json:"downKBps"`      // A-07, 0 = unlimited
	UpKBps        int    `json:"upKBps"`
	ListenPort    int    `json:"listenPort"` // 0 = random each start (V-11)
}

func defaultSettings() Settings {
	home, _ := os.UserHomeDir()
	downloads := filepath.Join(home, "Downloads", "SirThor")
	if _, portableDownloads, ok := portableRoot(); ok {
		downloads = portableDownloads
	}
	return Settings{
		DownloadDir: downloads,
		Encryption:  "preferred",
		DHT:         true,
		SeedMode:    "ratio",
	}
}

// maxRateKBps keeps kbps*1024 far from overflowing and is still beyond any real link (1 TiB/s).
const maxRateKBps = 1 << 30

func (s *Settings) normalize() {
	d := defaultSettings()
	if s.DownloadDir == "" {
		s.DownloadDir = d.DownloadDir
	}
	if s.Encryption != "required" {
		s.Encryption = "preferred"
	}
	switch s.SeedMode {
	case "stop", "ratio", "forever":
	default:
		s.SeedMode = "ratio"
	}
	s.DownKBps = min(max(s.DownKBps, 0), maxRateKBps)
	s.UpKBps = min(max(s.UpKBps, 0), maxRateKBps)
	if s.ListenPort != 0 && (s.ListenPort < 1024 || s.ListenPort > 65535) {
		s.ListenPort = 0
	}
}

// networkKey changes when a setting requires restarting the torrent client.
func (s Settings) networkKey() string {
	b, _ := json.Marshal([]any{s.DownloadDir, s.VPNAdapter, s.RequireVPN, s.Encryption, s.DHT, s.AllowLANPeers, s.BlocklistFile, s.Incognito, s.ListenPort})
	return string(b)
}

// record is what survives a restart for each torrent (never written in incognito mode).
type record struct {
	InfoHash   string    `json:"infoHash"`
	Magnet     string    `json:"magnet,omitempty"`
	Name       string    `json:"name,omitempty"`
	Deselected []int     `json:"deselected,omitempty"`
	Paused     bool      `json:"paused,omitempty"`
	Screened   bool      `json:"screened,omitempty"` // Explorer-parsed files were deselected once
	Added      time.Time `json:"added"`
	Uploaded   int64     `json:"uploaded"`
	Downloaded int64     `json:"downloaded"`
}

// store keeps settings and torrent records in %LOCALAPPDATA%\SirThor,
// or in the Data folder next to the exe in portable mode.
type store struct {
	dir string
	mu  sync.Mutex
}

// portableDataDir is the folder that, when present next to SirThor.exe, turns on portable mode.
// legacyPortableDataDir is its name in versions with an Italian UI: an install that still has it
// stays portable and keeps its old Download folder, if there is one, as the default.
const (
	portableDataDir       = "Data"
	legacyPortableDataDir = "Dati"
)

// portableRoot returns the data folder and the default download folder when portable mode is on.
func portableRoot() (data, downloads string, ok bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", "", false
	}
	return portableLayout(filepath.Dir(exe))
}

// portableLayout picks the portable folders next to the exe in dir. Data wins over Dati, unless
// only Dati holds saved settings: starting from an empty Data would silently drop them, the VPN
// requirement included.
func portableLayout(dir string) (data, downloads string, ok bool) {
	downloads = filepath.Join(dir, "Downloads")
	current := filepath.Join(dir, portableDataDir)
	legacy := filepath.Join(dir, legacyPortableDataDir)
	if isDir(current) && !(isDir(legacy) && hasSettings(legacy) && !hasSettings(current)) {
		return current, downloads, true
	}
	if !isDir(legacy) {
		return "", "", false
	}
	if old := filepath.Join(dir, "Download"); isDir(old) {
		downloads = old
	}
	return legacy, downloads, true
}

func hasSettings(dataDir string) bool {
	fi, err := os.Stat(filepath.Join(dataDir, "settings.json"))
	return err == nil && fi.Mode().IsRegular()
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func appDataDir() (string, error) {
	if data, _, ok := portableRoot(); ok {
		return data, nil
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		var err error
		if base, err = os.UserConfigDir(); err != nil {
			return "", err
		}
	}
	dir := filepath.Join(base, "SirThor")
	return dir, os.MkdirAll(dir, 0o700)
}

func (st *store) settingsPath() string  { return filepath.Join(st.dir, "settings.json") }
func (st *store) recordsPath() string   { return filepath.Join(st.dir, "torrents.json") }
func (st *store) metainfoDir() string   { return filepath.Join(st.dir, "torrents") }
func (st *store) completionDir() string { return filepath.Join(st.dir, "completion") }
func (st *store) runningMarker() string { return filepath.Join(st.dir, "running.lock") }
func (st *store) instancePath() string  { return filepath.Join(st.dir, "instance.json") }
func (st *store) torrentFile(ih string) string {
	return filepath.Join(st.metainfoDir(), ih+".torrent")
}

// errCorrupt reports a store file that exists but cannot be used. The file is kept for recovery.
type errCorrupt struct {
	file  string
	moved string // where the file was moved, "" if it stays in place
	err   error
}

func (e *errCorrupt) Error() string {
	if e.moved != "" {
		// The JSON error is in English and means nothing to the user: it stays in Unwrap.
		return fmt.Sprintf("%s is not valid and was set aside as %s", e.file, filepath.Base(e.moved))
	}
	return fmt.Sprintf("cannot read %s: %v", e.file, e.err)
}

func (e *errCorrupt) Unwrap() error { return e.err }

// loadSettings returns the defaults only when no settings were ever saved. A file that cannot be
// read or parsed fails closed (R1): the kill-switch must not turn off because the file is damaged.
// It returns the settings to use together with the reason they are not the saved ones.
func (st *store) loadSettings() (Settings, error) {
	s := defaultSettings()
	b, err := os.ReadFile(st.settingsPath())
	var bad error
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if moved := st.corruptSettingsCopy(); moved != "" {
			// A damaged file was moved aside but its fail-closed replacement never landed.
			bad = &errCorrupt{file: filepath.Base(st.settingsPath()), moved: moved, err: err}
			break
		}
		s.normalize()
		return s, nil
	case err != nil:
		// Maybe held by another program for a moment: leave it where it is.
		bad = st.quarantine(st.settingsPath(), err, false, nil)
	default:
		if err = json.Unmarshal(b, &s); err == nil {
			s.normalize()
			return s, nil
		}
		// A type error leaves the fields decoded so far: start again from the defaults.
		s = failClosedSettings()
		// The fail-closed copy replaces the damaged file, so the next start fails closed too.
		repl, _ := json.MarshalIndent(s, "", "  ")
		bad = st.quarantine(st.settingsPath(), err, true, repl)
	}
	return failClosedSettings(), bad
}

func failClosedSettings() Settings {
	s := defaultSettings()
	s.RequireVPN = true
	s.normalize()
	return s
}

// corruptSettingsCopy returns a settings.json.corrupt* file left by an earlier start, or "".
// ReadDir and not Glob: the folder name may contain glob syntax such as "[".
func (st *store) corruptSettingsCopy() string {
	entries, _ := os.ReadDir(st.dir)
	prefix := filepath.Base(st.settingsPath()) + ".corrupt"
	for _, d := range entries {
		if strings.HasPrefix(strings.ToLower(d.Name()), prefix) {
			return filepath.Join(st.dir, d.Name())
		}
	}
	return ""
}

func (st *store) saveSettings(s Settings) error {
	return st.writeJSON(st.settingsPath(), s)
}

// loadRecords returns an error when torrents.json exists but cannot be used. A damaged file is
// moved aside so that saving the library again cannot overwrite it.
func (st *store) loadRecords() ([]record, error) {
	b, err := os.ReadFile(st.recordsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, st.quarantine(st.recordsPath(), err, false, nil)
	}
	var r []record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, st.quarantine(st.recordsPath(), err, true, nil)
	}
	return r, nil
}

// quarantine builds the errCorrupt for path and, when move is set, renames the file to
// path.corrupt (or path.corrupt-N), never replacing an earlier copy. A replacement is written
// before the move and put in the file's place after it: if it cannot be written (disk full) the
// damaged file stays where it is.
func (st *store) quarantine(path string, cause error, move bool, replacement []byte) error {
	e := &errCorrupt{file: filepath.Base(path), err: cause}
	if !move {
		return e
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	tmp := path + ".tmp"
	if replacement != nil {
		if err := writeSynced(tmp, replacement); err != nil {
			_ = os.Remove(tmp)
			return e
		}
	}
	for i := range 100 {
		dst := path + ".corrupt"
		if i > 0 {
			dst += "-" + strconv.Itoa(i)
		}
		// os.Rename replaces an existing target on Windows: look first.
		if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if os.Rename(path, dst) == nil {
			e.moved = dst
		}
		break
	}
	if replacement == nil {
		return e
	}
	if e.moved == "" {
		_ = os.Remove(tmp)
		return e
	}
	// If this fails the .corrupt copy alone keeps the next start failing closed.
	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
	}
	return e
}

func (st *store) saveRecords(r []record) error {
	return st.writeJSON(st.recordsPath(), r)
}

func (st *store) writeJSON(path string, v any) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeSynced(tmp, b); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// writeSynced flushes the data to disk before the rename, so a power cut cannot leave an empty
// or partial file in place of the old one.
func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	return errors.Join(werr, serr, cerr)
}

// clearHistory removes everything that reveals what was downloaded, except the files themselves.
func (st *store) clearHistory() error {
	var errs []error
	for _, p := range []string{st.recordsPath(), st.metainfoDir(), st.completionDir()} {
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
