package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/sys/windows"
	"golang.org/x/text/unicode/norm"
)

// Limits applied to every torrent once its metadata is known (protection against "torrent bombs").
const (
	maxFiles        = 10000
	maxDepth        = 32
	maxPathLen      = 4096
	minPieceLength  = 16 << 10
	maxPieceLength  = 256 << 20 // BEP 3 does not require a power of two; maxPieces bounds the rest
	maxPieces       = 600000
	maxComponentLen = 180
)

var reservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true, "CONIN$": true, "CONOUT$": true,
}

func init() {
	for _, p := range []string{"COM", "LPT"} {
		for _, d := range []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³"} {
			reservedNames[p+d] = true
		}
	}
}

// isInvisibleOrBidi reports characters that can disguise a file name, such as the
// right-to-left override used to make "x‮gpj.exe" display as "xexe.jpg".
func isInvisibleOrBidi(r rune) bool {
	switch {
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x200E, r == 0x200F, r == 0x061C:
		return true
	case r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF, r == 0x00AD:
		return true
	}
	return false
}

// sanitizeComponent turns one untrusted path element into a safe Windows file name.
// It never returns "", ".", "..", a reserved device name, or a name containing a separator.
func sanitizeComponent(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "_")
	}
	s = norm.NFC.String(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteRune('_')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteRune('_')
		case isInvisibleOrBidi(r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := fitComponent(b.String())
	if isReservedName(out) {
		out = fitComponent("_" + out)
	}
	return out
}

// fitComponent trims what Windows would strip and truncates to maxComponentLen. Trailing dots and
// spaces are removed again after truncating: Windows strips them silently, so "x.exe." would land
// on disk as "x.exe" while isDangerous only sees the extension ".".
func fitComponent(s string) string {
	out := trimComponent(s)
	if len(out) > maxComponentLen {
		ext := filepath.Ext(out)
		if len(ext) > 16 || !utf8.ValidString(ext) {
			ext = ""
		}
		cut := maxComponentLen - len(ext)
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = trimComponent(out[:cut] + ext)
	}
	return out
}

func trimComponent(s string) string {
	// Windows silently strips trailing dots and spaces, which would let two names collide.
	s = strings.TrimRight(strings.TrimLeft(s, " "), ". ")
	if s == "" {
		return "_"
	}
	return s
}

// isReservedName reports DOS device names, which Windows matches before the first dot and
// ignoring trailing spaces ("CON .txt", "com1.log").
func isReservedName(s string) bool {
	base := s
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	return reservedNames[strings.ToUpper(strings.TrimRight(base, " "))]
}

// safeRelPath is the storage.FilePathMaker: it maps a torrent file to a path relative to the
// download directory that can never leave it.
func safeRelPath(info *metainfo.Info, fi *metainfo.FileInfo) string {
	parts := []string{torrentDirName(info)}
	for _, p := range fi.BestPath() {
		parts = append(parts, sanitizeComponent(p))
	}
	return filepath.Join(parts...)
}

// torrentDirName is the per-torrent folder (or, for a single-file torrent, the file name). Every
// torrent gets one: a nameless torrent would otherwise spill its files straight into the download
// directory, next to other torrents' files.
func torrentDirName(info *metainfo.Info) string {
	name := info.BestName()
	if s := sanitizeComponent(name); name != "" && name != metainfo.NoName && s != "_" {
		return s
	}
	// The piece hashes identify the content, so two nameless torrents never share a folder.
	if len(info.Pieces) >= 6 {
		return "unnamed_" + hex.EncodeToString(info.Pieces[:6])
	}
	return "unnamed"
}

// validateInfo checks the torrent's metadata against the limits and the target directory before
// any byte is written. It rejects torrents whose sanitized paths would collide.
func validateInfo(info *metainfo.Info, root string) error {
	files := info.UpvertedFiles()
	if len(files) > maxFiles {
		return fmt.Errorf("too many files (%d, maximum %d)", len(files), maxFiles)
	}
	if info.PieceLength < minPieceLength {
		return fmt.Errorf("pieces too small (%d bytes)", info.PieceLength)
	}
	if info.PieceLength > maxPieceLength {
		return fmt.Errorf("pieces too large (%d bytes)", info.PieceLength)
	}
	if info.Length < 0 {
		return errors.New("negative torrent length")
	}
	if n := info.NumPieces(); n > maxPieces {
		return fmt.Errorf("too many pieces (%d, maximum %d)", n, maxPieces)
	}
	seenFiles := make(map[string]bool, len(files))
	seenDirs := make(map[string]bool)
	var total int64
	for i := range files {
		fi := &files[i]
		if fi.Length < 0 {
			return errors.New("a file has a negative length")
		}
		if fi.Length > math.MaxInt64-total {
			return errors.New("invalid total torrent size")
		}
		total += fi.Length
		if len(fi.BestPath()) > maxDepth {
			return errors.New("folders nested too deeply")
		}
		rel := safeRelPath(info, fi)
		full := filepath.Join(root, rel)
		if len(full) > maxPathLen {
			return errors.New("file path too long")
		}
		if !isInside(root, full) {
			return errors.New("path outside the download folder")
		}
		key := strings.ToLower(rel)
		if seenFiles[key] || seenDirs[key] {
			return fmt.Errorf("two files with the same name: %s", rel)
		}
		seenFiles[key] = true
		for d := filepath.Dir(key); d != "." && d != string(filepath.Separator); d = filepath.Dir(d) {
			if seenFiles[d] {
				return fmt.Errorf("a file and a folder with the same name: %s", d)
			}
			seenDirs[d] = true
		}
		if err := checkNoReparsePoints(root, full); err != nil {
			return err
		}
		if fi.Length == 0 {
			if err := checkZeroLengthTarget(full); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkZeroLengthTarget refuses an empty torrent file whose path already holds data: the storage
// creates empty files as soon as it opens, without .part, so the existing file would become part
// of the torrent (and older versions of the library truncated it).
func checkZeroLengthTarget(full string) error {
	fi, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot check %s: %w", full, err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > 0 {
		return fmt.Errorf("a non-empty file with the same name already exists: %s", full)
	}
	return nil
}

// validatingStorage runs validateInfo before the file storage creates anything on disk. For a
// magnet the metadata arrives from peers and the storage opens at once, before whenInfo could
// check it. On failure the library discards the metadata and would fetch it again forever, so
// onReject is told to drop the torrent; it is called with the client lock held and must not block.
type validatingStorage struct {
	storage.ClientImplCloser
	root     string
	onReject func(metainfo.Hash, error)
}

func (s validatingStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	if err := validateInfo(info, s.root); err != nil {
		if s.onReject != nil {
			s.onReject(ih, err)
		}
		return storage.TorrentImpl{}, err
	}
	return s.ClientImplCloser.OpenTorrent(ctx, info, ih)
}

func isInside(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// checkNoReparsePoints refuses paths where an existing element below root is a junction or
// symbolic link, which could redirect writes outside the download directory.
func checkNoReparsePoints(root, full string) error {
	rel, err := filepath.Rel(root, full)
	if err != nil {
		return err
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		for _, candidate := range []string{cur, cur + ".part"} {
			attrs, err := getFileAttributes(candidate)
			if err != nil {
				continue // does not exist yet
			}
			if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				return fmt.Errorf("the folder contains a link (junction or symlink): %s", candidate)
			}
		}
	}
	return nil
}

func getFileAttributes(p string) (uint32, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return 0, err
	}
	a, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return 0, err
	}
	return a, nil
}

// checkDownloadRoot rejects download folders that are links themselves or live in system folders.
func checkDownloadRoot(root string) (string, error) {
	if root == "" || !filepath.IsAbs(root) {
		return "", errors.New("the download folder must be a full path")
	}
	root = filepath.Clean(root)
	// Only a local drive letter: UNC shares and \\?\ or \\.\ device paths bypass the checks
	// below, and a share would receive the user's Windows credentials.
	if vol := filepath.VolumeName(root); len(vol) != 2 || vol[1] != ':' {
		return "", errors.New("the download folder must be on a drive with a letter, for example D:\\")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("cannot create the download folder: %w", err)
	}
	if a, err := getFileAttributes(root); err == nil && a&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", errors.New("the download folder cannot be a link (junction or symlink)")
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	for _, env := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)", "ProgramData"} {
		if sys := os.Getenv(env); sys != "" && isInside(filepath.Clean(sys), real) {
			return "", errors.New("do not use a system folder for downloads")
		}
	}
	return root, nil
}

// Extensions Windows can execute or that open with elevated trust. Classification uses the real,
// sanitized extension, so a right-to-left override cannot disguise it.
var dangerousExt = map[string]bool{
	".exe": true, ".com": true, ".scr": true, ".bat": true, ".cmd": true, ".pif": true, ".cpl": true,
	".msi": true, ".msp": true, ".msix": true, ".appx": true, ".appxbundle": true, ".ps1": true,
	".psm1": true, ".vbs": true, ".vbe": true, ".js": true, ".jse": true, ".wsf": true, ".wsh": true,
	".hta": true, ".jar": true, ".lnk": true, ".url": true, ".reg": true, ".chm": true, ".dll": true,
	".sys": true, ".iso": true, ".img": true, ".vhd": true, ".vhdx": true, ".application": true,
	".gadget": true, ".scf": true, ".inf": true, ".settingcontent-ms": true, ".library-ms": true,
	".docm": true, ".xlsm": true, ".pptm": true, ".one": true, ".msc": true, ".xll": true,
	".appinstaller": true, ".appref-ms": true, ".diagcab": true, ".rdp": true, ".wsc": true,
	".htm": true, ".html": true, ".svg": true, ".mht": true, ".mhtml": true,
}

// Files Explorer reads by itself when it shows the folder: they can point an icon at a remote
// share and leak the user's NTLM hash without a click. They start deselected.
var explorerParsedExt = map[string]bool{
	".url": true, ".lnk": true, ".scf": true, ".library-ms": true, ".searchconnector-ms": true,
	".theme": true, ".themepack": true,
}

func isExplorerParsed(name string) bool {
	return explorerParsedExt[strings.ToLower(filepath.Ext(name))] || strings.EqualFold(name, "desktop.ini")
}

func isDangerous(name string) bool {
	return dangerousExt[strings.ToLower(filepath.Ext(name))] || isExplorerParsed(name)
}

var inlineMediaExt = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mp3": "audio/mpeg",
	".m4a": "audio/mp4", ".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg",
	".wav": "audio/wav", ".flac": "audio/flac",
}

var externalMediaExt = map[string]bool{
	".mkv": true, ".avi": true, ".mov": true, ".wmv": true, ".flv": true, ".ts": true, ".m2ts": true,
	".mpg": true, ".mpeg": true, ".ogv": true, ".3gp": true, ".divx": true, ".vob": true,
	".aac": true, ".ac3": true, ".dts": true, ".wma": true, ".mka": true,
}

func mediaKind(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if _, ok := inlineMediaExt[ext]; ok {
		return "inline"
	}
	if externalMediaExt[ext] {
		return "external"
	}
	return ""
}

// displayName shows hidden characters instead of letting them reorder the text.
func displayName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if isInvisibleOrBidi(r) || r < 0x20 || r == 0x7f {
			fmt.Fprintf(&b, "[U+%04X]", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
