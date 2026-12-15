// Command notices writes THIRD-PARTY-NOTICES.txt: every module linked into SirThor.exe with its
// version, license, source address and the full text of its license and notice files.
//
// Run it from the repository root after any change to app/go.mod:
//
//	cd tools/notices && go run . -root ../..
//
// It reads the module cache, so run `go mod download` in app/ first if the cache is empty.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const header = `SirThor - licenses of the third-party components included in the executable

SirThor (github.com/Kei333x/sirthor) is released under the MIT license: see the LICENSE file.
The executable includes, unmodified, the modules listed below, each under its own license.
The source code of every module, including those under MPL-2.0, is available at the address
shown next to it, in the exact version used for the build, and through
https://proxy.golang.org.

`

const goNotice = `
Go standard library and runtime: BSD-3-Clause, Copyright The Go Authors
(https://go.dev/LICENSE).

`

// kinds maps a phrase found near the top of a license text to its SPDX-like name. Order matters:
// the first match wins.
var kinds = []struct{ phrase, name string }{
	{"mozilla public license", "MPL-2.0"},
	{"apache license", "Apache-2.0"},
	{"gnu lesser", "LGPL"},
	{"gnu affero", "AGPL"},
	{"gnu general", "GPL"},
	{"permission is hereby granted, free of charge", "MIT"},
	{"redistribution and use in source and binary", "BSD"},
	{"permission to use, copy, modify, and", "ISC"},
}

type module struct {
	path, version, dir string
	licenses           []string
	files              []string
}

func main() {
	root := flag.String("root", ".", "repository root")
	flag.Parse()
	if err := run(*root); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run(root string) error {
	mods, err := linkedModules(filepath.Join(root, "app"))
	if err != nil {
		return err
	}
	var list, texts bytes.Buffer
	for _, m := range mods {
		if err := m.load(&texts); err != nil {
			return err
		}
		if len(m.licenses) == 0 {
			return fmt.Errorf("%s %s: no license file found in %s", m.path, m.version, m.dir)
		}
		fmt.Fprintf(&list, "%-12s %s %s  https://pkg.go.dev/%s@%s\n",
			strings.Join(m.licenses, "/"), m.path, m.version, m.path, m.version)
	}
	out := header + list.String() + goNotice + texts.String()
	return os.WriteFile(filepath.Join(root, "THIRD-PARTY-NOTICES.txt"), []byte(out), 0o644)
}

// linkedModules lists the modules that end up in the Windows build of the app, the app itself
// excluded.
func linkedModules(appDir string) ([]*module, error) {
	cmd := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}", ".")
	cmd.Dir = appDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=windows", "GOARCH=amd64")
	cmd.Stderr = os.Stderr
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	seen := map[string]*module{}
	for _, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		f := strings.Split(line, "|")
		if len(f) != 3 || f[1] == "" {
			continue // blank line, or the main module (no version)
		}
		seen[f[0]] = &module{path: f[0], version: f[1], dir: f[2]}
	}
	mods := make([]*module, 0, len(seen))
	for _, m := range seen {
		mods = append(mods, m)
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].path < mods[j].path })
	return mods, nil
}

// load finds the module's license and notice files, classifies the licenses and appends every
// text to w.
func (m *module) load(w *bytes.Buffer) error {
	names, err := licenseFiles(m.dir)
	if err != nil {
		return err
	}
	kindSet := map[string]bool{}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(m.dir, name))
		if err != nil {
			return err
		}
		text := strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(string(b), "?"), "\r\n", "\n"))
		if !strings.HasPrefix(strings.ToUpper(filepath.Base(name)), "NOTICE") {
			kindSet[kind(text, name)] = true
		}
		rule := strings.Repeat("=", 78)
		fmt.Fprintf(w, "%s\n%s %s - %s\n%s\n\n%s\n\n", rule, m.path, m.version, filepath.ToSlash(name), rule, text)
	}
	for k := range kindSet {
		m.licenses = append(m.licenses, k)
	}
	sort.Strings(m.licenses)
	return nil
}

// licenseFiles returns the license and notice files at the top of dir or, when there are none,
// the files of its LICENSES folder (the REUSE layout).
func licenseFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		up := strings.ToUpper(e.Name())
		if e.Type().IsRegular() && (strings.HasPrefix(up, "LICENSE") || strings.HasPrefix(up, "LICENCE") ||
			strings.HasPrefix(up, "COPYING") || strings.HasPrefix(up, "UNLICENSE") || strings.HasPrefix(up, "NOTICE")) {
			names = append(names, e.Name())
		}
	}
	if len(names) > 0 {
		return names, nil
	}
	sub, err := os.ReadDir(filepath.Join(dir, "LICENSES"))
	if err != nil {
		return nil, nil
	}
	for _, e := range sub {
		if e.Type().IsRegular() {
			names = append(names, filepath.Join("LICENSES", e.Name()))
		}
	}
	return names, nil
}

// kind names the license from its text, falling back to the file name (REUSE files are named
// after their SPDX identifier).
func kind(text, name string) string {
	head := strings.ToLower(text)
	if len(head) > 3000 {
		head = head[:3000]
	}
	for _, k := range kinds {
		if strings.Contains(head, k.phrase) {
			return k.name
		}
	}
	return strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
}
