package main

import (
	"testing"
	"unsafe"
)

// Shell_NotifyIconW, RegisterClassExW and the other calls reject or misread structures whose size
// does not match the SDK's.
func TestTrayStructSizes(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("sizes checked for 64-bit only")
	}
	if n := unsafe.Sizeof(notifyIconData{}); n != 976 {
		t.Errorf("NOTIFYICONDATAW size %d, want 976", n)
	}
	if n := unsafe.Sizeof(wndClassEx{}); n != 80 {
		t.Errorf("WNDCLASSEXW size %d, want 80", n)
	}
	if n := unsafe.Sizeof(browseInfo{}); n != 64 {
		t.Errorf("BROWSEINFOW size %d, want 64", n)
	}
	if n := unsafe.Sizeof(mibTCPRowOwnerPID{}); n != 24 {
		t.Errorf("MIB_TCPROW_OWNER_PID size %d, want 24", n)
	}
}
