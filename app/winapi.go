package main

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modShell32  = windows.NewLazySystemDLL("shell32.dll")
	modOle32    = windows.NewLazySystemDLL("ole32.dll")
	modIphlpapi = windows.NewLazySystemDLL("iphlpapi.dll")
	modUser32   = windows.NewLazySystemDLL("user32.dll")

	procSHBrowseForFolderW   = modShell32.NewProc("SHBrowseForFolderW")
	procSHGetPathFromIDListW = modShell32.NewProc("SHGetPathFromIDListW")
	procCoTaskMemFree        = modOle32.NewProc("CoTaskMemFree")
	procGetExtendedTcpTable  = modIphlpapi.NewProc("GetExtendedTcpTable")
	procSetForegroundWindow  = modUser32.NewProc("SetForegroundWindow")
	procShowWindow           = modUser32.NewProc("ShowWindow")
)

// hardenProcess runs before anything else loads a DLL.
func hardenProcess() {
	// V-05: only System32 is searched for DLLs, so a WebView2Loader.dll planted next to the exe
	// is never loaded; go-webview2 then uses its embedded copy.
	_ = windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	// V-17: no Windows Error Reporting dumps of this process (they would contain names and IPs).
	if exe, err := os.Executable(); err == nil {
		if k, _, err := registry.CreateKey(registry.CURRENT_USER,
			`Software\Microsoft\Windows\Windows Error Reporting\ExcludedApplications`, registry.SET_VALUE); err == nil {
			_ = k.SetDWordValue(filepath.Base(exe), 1)
			k.Close()
		}
	}
	const semFailCriticalErrors, semNoGPFaultErrorBox = 0x0001, 0x0002
	windows.SetErrorMode(semFailCriticalErrors | semNoGPFaultErrorBox)
}

// setNotContentIndexed keeps Windows Search from indexing names and contents (V-16).
func setNotContentIndexed(p string) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return
	}
	a, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return
	}
	_ = windows.SetFileAttributes(ptr, a|windows.FILE_ATTRIBUTE_NOT_CONTENT_INDEXED)
}

// writeMarkOfTheWeb tags a downloaded file as coming from the Internet (V-15), so SmartScreen,
// Office Protected View and antivirus treat it accordingly.
func writeMarkOfTheWeb(p string) error {
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	// Completed files are made read-only by the storage, and Windows refuses new streams on
	// read-only files: lift the attribute for the write only.
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return err
	}
	if attrs&windows.FILE_ATTRIBUTE_READONLY != 0 {
		if err := windows.SetFileAttributes(ptr, attrs&^windows.FILE_ATTRIBUTE_READONLY); err != nil {
			return err
		}
		defer windows.SetFileAttributes(ptr, attrs)
	}
	return os.WriteFile(p+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0o600)
}

func freeSpace(dir string) (uint64, error) {
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &free, &total, &totalFree); err != nil {
		return 0, err
	}
	return free, nil
}

type browseInfo struct {
	Owner       uintptr
	Root        uintptr
	DisplayName *uint16
	Title       *uint16
	Flags       uint32
	Callback    uintptr
	LParam      uintptr
	Image       int32
}

// pickFolder shows the Windows folder dialog. It returns "" if the user cancels.
func pickFolder(owner uintptr, title string) (string, error) {
	type result struct {
		path string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		// Deferred first so it runs last: the caller gets an answer even after a panic.
		r := result{err: errors.New("folder dialog not available")}
		defer func() { ch <- r }()
		defer recoverQuiet()
		r.path, r.err = browseForFolder(owner, title)
	}()
	r := <-ch
	return r.path, r.err
}

// browseForFolder runs the dialog on a thread of its own, with COM in a single-threaded apartment.
func browseForFolder(owner uintptr, title string) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// S_FALSE: COM was already initialised on this thread. It still needs its CoUninitialize.
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(windows.S_FALSE) {
		return "", err
	}
	defer windows.CoUninitialize()
	name := make([]uint16, windows.MAX_PATH)
	t, _ := windows.UTF16PtrFromString(title)
	const bifReturnOnlyFSDirs, bifNewDialogStyle, bifEditBox = 0x1, 0x40, 0x10
	bi := browseInfo{Owner: owner, DisplayName: &name[0], Title: t, Flags: bifReturnOnlyFSDirs | bifNewDialogStyle | bifEditBox}
	pidl, _, _ := procSHBrowseForFolderW.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return "", nil
	}
	defer procCoTaskMemFree.Call(pidl)
	buf := make([]uint16, 32768)
	ok, _, _ := procSHGetPathFromIDListW.Call(pidl, uintptr(unsafe.Pointer(&buf[0])))
	if ok == 0 {
		return "", errors.New("invalid folder")
	}
	return windows.UTF16ToString(buf), nil
}

// showInExplorer opens Explorer with the file selected, without ShellExecute (no "Recent" entry).
func showInExplorer(p string) error {
	if strings.ContainsAny(p, "\"\r\n") {
		return errors.New("invalid path")
	}
	win := os.Getenv("SystemRoot")
	if win == "" {
		win = `C:\Windows`
	}
	exe := filepath.Join(win, "explorer.exe")
	cmd := exec.Command(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: fmt.Sprintf(`"%s" /select,"%s"`, exe, p)}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release() // never waited for: close the process handle now
	return nil
}

func findVLC() string {
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
			k, err := registry.OpenKey(root, `SOFTWARE\VideoLAN\VLC`, registry.QUERY_VALUE|view)
			if err != nil {
				continue
			}
			dir, _, err := k.GetStringValue("InstallDir")
			k.Close()
			if err == nil {
				if p := filepath.Join(dir, "vlc.exe"); fileExists(p) {
					return p
				}
			}
		}
	}
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if d := os.Getenv(env); d != "" {
			if p := filepath.Join(d, "VideoLAN", "VLC", "vlc.exe"); fileExists(p) {
				return p
			}
		}
	}
	return ""
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// launchVLC plays a stream URL without adding it to VLC's recent list.
func launchVLC(streamURL, title string) error {
	vlc := findVLC()
	if vlc == "" {
		return errors.New("VLC not found: install it from videolan.org or use the built-in player (MP4/WebM)")
	}
	// No album art or metadata lookups on the Internet for what is being played.
	cmd := exec.Command(vlc, "--no-qt-recentplay", "--no-metadata-network-access", "--meta-title="+title, streamURL)
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release() // never waited for: close the process handle now
	return nil
}

const magnetKey = `Software\Classes\magnet`

func registerMagnetHandler() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, magnetKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	_ = k.SetStringValue("", "URL:Magnet link")
	_ = k.SetStringValue("URL Protocol", "")
	k.Close()
	c, _, err := registry.CreateKey(registry.CURRENT_USER, magnetKey+`\shell\open\command`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.SetStringValue("", fmt.Sprintf(`"%s" "%%1"`, exe))
}

func unregisterMagnetHandler() error {
	for _, sub := range []string{`\shell\open\command`, `\shell\open`, `\shell`, ``} {
		if err := registry.DeleteKey(registry.CURRENT_USER, magnetKey+sub); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
	}
	return nil
}

func magnetHandlerRegistered() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, magnetKey+`\shell\open\command`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetStringValue("")
	if err != nil {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false // an empty path would match any registered handler
	}
	return strings.Contains(strings.ToLower(v), strings.ToLower(exe))
}

// singleInstance returns false if another instance of the app runs for this user session.
func singleInstance() (bool, windows.Handle) {
	name, _ := windows.UTF16PtrFromString(`Local\SirThor-` + currentUserSID())
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return false, h
	}
	return true, h
}

func currentUserSID() string {
	tok := windows.GetCurrentProcessToken()
	u, err := tok.GetTokenUser()
	if err != nil {
		return "unknown"
	}
	return u.User.Sid.String()
}

// ---- who is connecting to the local server (V-03) ----

type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  uint32
	LocalPort  uint32
	RemoteAddr uint32
	RemotePort uint32
	OwningPID  uint32
}

// tcpOwnerPID finds the process that owns the client side of a loopback connection.
func tcpOwnerPID(client, server netip.AddrPort) (uint32, error) {
	const tcpTableOwnerPIDConnections = 4
	var size uint32
	procGetExtendedTcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, tcpTableOwnerPIDConnections, 0)
	for range 3 {
		buf := make([]byte, size+4096)
		size = uint32(len(buf))
		r, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0,
			windows.AF_INET, tcpTableOwnerPIDConnections, 0)
		if r == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if r != 0 {
			return 0, syscall.Errno(r)
		}
		// MIB_TCPTABLE_OWNER_PID: a DWORD count, then the rows. Never trust the count past the buffer.
		const rowSize = unsafe.Sizeof(mibTCPRowOwnerPID{})
		n := uintptr(*(*uint32)(unsafe.Pointer(&buf[0])))
		if n > (uintptr(len(buf))-4)/rowSize {
			return 0, errors.New("invalid TCP table")
		}
		rows := unsafe.Slice((*mibTCPRowOwnerPID)(unsafe.Pointer(&buf[4])), n)
		for _, row := range rows {
			if portFromRow(row.LocalPort) == client.Port() && portFromRow(row.RemotePort) == server.Port() &&
				addrFromRow(row.LocalAddr) == client.Addr() && addrFromRow(row.RemoteAddr) == server.Addr() {
				return row.OwningPID, nil
			}
		}
		return 0, errors.New("connection not found")
	}
	return 0, errors.New("cannot read the TCP table")
}

func portFromRow(p uint32) uint16 { return uint16(p>>8&0xff | p<<8&0xff00) }

func addrFromRow(a uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(a), byte(a >> 8), byte(a >> 16), byte(a >> 24)})
}

// processUserSID returns the SID of the account running pid.
func processUserSID(pid uint32) (string, error) {
	if pid == uint32(os.Getpid()) {
		return currentUserSID(), nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return "", err
	}
	defer tok.Close()
	u, err := tok.GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String(), nil
}

var procGetBestInterfaceEx = modIphlpapi.NewProc("GetBestInterfaceEx")

// bestInterfaceTo returns the interface Windows would use to reach dst (V-02 egress check).
func bestInterfaceTo(dst netip.Addr) (uint32, error) {
	var sa windows.RawSockaddrInet4
	sa.Family = windows.AF_INET
	sa.Addr = dst.As4()
	var idx uint32
	r, _, _ := procGetBestInterfaceEx.Call(uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(&idx)))
	if r != 0 {
		return 0, syscall.Errno(r)
	}
	return idx, nil
}
