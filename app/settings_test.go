package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNormalize(t *testing.T) {
	tests := []struct {
		name  string
		in    Settings
		check func(Settings) bool
	}{
		{"port 1023 resets", Settings{ListenPort: 1023}, func(s Settings) bool { return s.ListenPort == 0 }},
		{"port 1024 kept", Settings{ListenPort: 1024}, func(s Settings) bool { return s.ListenPort == 1024 }},
		{"port 65535 kept", Settings{ListenPort: 65535}, func(s Settings) bool { return s.ListenPort == 65535 }},
		{"port 65536 resets", Settings{ListenPort: 65536}, func(s Settings) bool { return s.ListenPort == 0 }},
		{"negative port resets", Settings{ListenPort: -1}, func(s Settings) bool { return s.ListenPort == 0 }},
		{"negative rates become unlimited", Settings{DownKBps: -5, UpKBps: -1}, func(s Settings) bool { return s.DownKBps == 0 && s.UpKBps == 0 }},
		{"huge rates clamped", Settings{DownKBps: 1 << 62, UpKBps: 1 << 55}, func(s Settings) bool {
			return s.DownKBps == maxRateKBps && s.UpKBps == maxRateKBps
		}},
		{"unknown enums", Settings{Encryption: "none", SeedMode: "leech"}, func(s Settings) bool {
			return s.Encryption == "preferred" && s.SeedMode == "ratio"
		}},
		{"required encryption kept", Settings{Encryption: "required", SeedMode: "forever"}, func(s Settings) bool {
			return s.Encryption == "required" && s.SeedMode == "forever"
		}},
		{"empty dir gets default", Settings{}, func(s Settings) bool { return s.DownloadDir == defaultSettings().DownloadDir }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.in
			s.normalize()
			if !tt.check(s) {
				t.Errorf("normalize(%+v) = %+v", tt.in, s)
			}
		})
	}
}

func TestApplyLimitsMaxRate(t *testing.T) {
	e := &Engine{downLimit: newTestLimiter(), upLimit: newTestLimiter()}
	e.settings.DownKBps, e.settings.UpKBps = maxRateKBps, maxRateKBps
	e.applyLimits()
	if e.downLimit.Limit() <= 0 || e.downLimit.Burst() <= 0 {
		t.Fatalf("limiter stalled: limit %v burst %d", e.downLimit.Limit(), e.downLimit.Burst())
	}
}

func TestLoadSettingsMissingUsesDefaults(t *testing.T) {
	st := &store{dir: t.TempDir()}
	s, err := st.loadSettings()
	if err != nil || s.RequireVPN != defaultSettings().RequireVPN {
		t.Fatalf("loadSettings = %+v, %v", s, err)
	}
}

// R1: a damaged settings file must not switch the kill-switch off.
func TestLoadSettingsCorruptFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"syntax error", `{"requireVpn": tr`},
		{"empty file", ``},
		{"type error after valid fields", `{"vpnAdapter": "x", "requireVpn": "no"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &store{dir: t.TempDir()}
			writeFile(t, st.settingsPath(), tt.content)
			writeFile(t, st.settingsPath()+".corrupt", "older copy")

			s, err := st.loadSettings()
			var ce *errCorrupt
			if !errors.As(err, &ce) {
				t.Fatalf("error = %v, want errCorrupt", err)
			}
			if !s.RequireVPN || s.VPNAdapter != "" {
				t.Fatalf("settings not failing closed: %+v", s)
			}
			if b, _ := os.ReadFile(st.settingsPath() + ".corrupt"); string(b) != "older copy" {
				t.Error("an earlier .corrupt copy was overwritten")
			}
			if b, _ := os.ReadFile(st.settingsPath() + ".corrupt-1"); string(b) != tt.content {
				t.Errorf("damaged file not kept: %q", b)
			}
			if _, err := os.Stat(st.settingsPath() + ".tmp"); !os.IsNotExist(err) {
				t.Error("temporary file left behind")
			}
			// The next start must still fail closed, without the damaged file.
			again, err := st.loadSettings()
			if err != nil || !again.RequireVPN {
				t.Errorf("second load = %+v, %v", again, err)
			}
		})
	}
}

// The fail-closed copy is written before the damaged file is moved aside: if it cannot be written
// (disk full), the damaged file stays and the next start fails closed again.
func TestLoadSettingsCorruptReplacementFails(t *testing.T) {
	st := &store{dir: t.TempDir()}
	const damaged = `{"requireVpn": fal`
	writeFile(t, st.settingsPath(), damaged)
	// A folder in place of the temporary file makes the write fail, as a full disk would.
	writeFile(t, filepath.Join(st.settingsPath()+".tmp", "keep"), "")
	for i := range 2 {
		s, err := st.loadSettings()
		var ce *errCorrupt
		if !errors.As(err, &ce) || !s.RequireVPN {
			t.Fatalf("load %d = %+v, %v", i, s, err)
		}
		if b, _ := os.ReadFile(st.settingsPath()); string(b) != damaged {
			t.Fatalf("load %d: damaged file moved without a replacement: %q", i, b)
		}
		if st.corruptSettingsCopy() != "" {
			t.Fatalf("load %d: .corrupt copy made without a replacement", i)
		}
	}
}

// settings.json missing next to a .corrupt copy means the replacement never landed: still closed.
func TestLoadSettingsMissingAfterQuarantineFailsClosed(t *testing.T) {
	for _, name := range []string{"settings.json.corrupt", "settings.json.corrupt-3"} {
		t.Run(name, func(t *testing.T) {
			st := &store{dir: t.TempDir()}
			writeFile(t, filepath.Join(st.dir, name), "{")
			s, err := st.loadSettings()
			var ce *errCorrupt
			if !errors.As(err, &ce) || !s.RequireVPN {
				t.Fatalf("loadSettings = %+v, %v", s, err)
			}
			if s.VPNAdapter != "" || s.Incognito {
				t.Errorf("not the defaults: %+v", s)
			}
		})
	}
}

func TestLoadSettingsUnreadableFailsClosed(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if err := os.Mkdir(st.settingsPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := st.loadSettings()
	if err == nil || !s.RequireVPN {
		t.Fatalf("loadSettings = %+v, %v", s, err)
	}
	if fi, err := os.Stat(st.settingsPath()); err != nil || !fi.IsDir() {
		t.Error("unreadable settings were moved or replaced")
	}
}

func TestLoadRecords(t *testing.T) {
	st := &store{dir: t.TempDir()}
	if r, err := st.loadRecords(); r != nil || err != nil {
		t.Fatalf("missing file: %v, %v", r, err)
	}
	if err := st.saveRecords([]record{{InfoHash: "a"}}); err != nil {
		t.Fatal(err)
	}
	if r, err := st.loadRecords(); err != nil || len(r) != 1 {
		t.Fatalf("round trip: %v, %v", r, err)
	}
	if _, err := os.Stat(st.recordsPath() + ".tmp"); !os.IsNotExist(err) {
		t.Error("temporary file left behind")
	}

	writeFile(t, st.recordsPath(), `[{"infoHash": `)
	r, err := st.loadRecords()
	var ce *errCorrupt
	if r != nil || !errors.As(err, &ce) || ce.moved == "" {
		t.Fatalf("corrupt file: %v, %v", r, err)
	}
	if b, _ := os.ReadFile(filepath.Join(st.dir, "torrents.json.corrupt")); string(b) != `[{"infoHash": ` {
		t.Errorf("damaged library not kept: %q", b)
	}
}

func TestWriteJSONReplacesAtomically(t *testing.T) {
	st := &store{dir: t.TempDir()}
	p := filepath.Join(st.dir, "x.json")
	for _, v := range []int{1, 2} {
		if err := st.writeJSON(p, v); err != nil {
			t.Fatal(err)
		}
	}
	var got int
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &got); err != nil || got != 2 {
		t.Fatalf("content %q, %v", b, err)
	}
}

// Portable mode turns on with a Data folder next to the exe, or with the Dati folder of earlier
// versions, which also keeps its Download folder as the default when it exists.
func TestPortableLayout(t *testing.T) {
	tests := []struct {
		name          string
		dirs, files   []string
		wantOK        bool
		wantData      string
		wantDownloads string
	}{
		{"not portable", nil, nil, false, "", ""},
		{"Download alone", []string{"Download"}, nil, false, "", ""},
		{"Data is a file", nil, []string{"Data"}, false, "", ""},
		{"Data", []string{"Data"}, nil, true, "Data", "Downloads"},
		{"Data ignores an old Download", []string{"Data", "Download"}, nil, true, "Data", "Downloads"},
		{"Data wins over Dati", []string{"Data", "Dati", "Download"}, nil, true, "Data", "Downloads"},
		{"legacy Dati keeps Download", []string{"Dati", "Download"}, nil, true, "Dati", "Download"},
		{"legacy Dati without Download", []string{"Dati"}, nil, true, "Dati", "Downloads"},
		{"legacy Dati with Download as a file", []string{"Dati"}, []string{"Download"}, true, "Dati", "Downloads"},
		{"Dati when Data is a file", []string{"Dati"}, []string{"Data"}, true, "Dati", "Downloads"},
		{"Dati with settings wins over an empty Data", []string{"Data", "Dati"}, []string{"Dati/settings.json"}, true, "Dati", "Downloads"},
		{"Data with settings wins over Dati with settings", []string{"Data", "Dati"}, []string{"Data/settings.json", "Dati/settings.json"}, true, "Data", "Downloads"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range tt.dirs {
				if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range tt.files {
				writeFile(t, filepath.Join(dir, f), "")
			}
			var wantData, wantDownloads string
			if tt.wantOK {
				wantData, wantDownloads = filepath.Join(dir, tt.wantData), filepath.Join(dir, tt.wantDownloads)
			}
			data, downloads, ok := portableLayout(dir)
			if ok != tt.wantOK || data != wantData || downloads != wantDownloads {
				t.Errorf("portableLayout = %q, %q, %v; want %q, %q, %v", data, downloads, ok, wantData, wantDownloads, tt.wantOK)
			}
		})
	}
}
