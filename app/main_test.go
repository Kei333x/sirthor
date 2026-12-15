package main

import (
	"os"
	"path/filepath"
	"testing"
)

// After WM_ENDSESSION the engine is closed for good and instance.json is gone: the process must
// exit, or it would stay alive, stopped and unreachable, when the shutdown does not happen.
func TestEndSessionCleansUpAndExits(t *testing.T) {
	var codes []int
	prev := exitProcess
	exitProcess = func(code int) { codes = append(codes, code) }
	t.Cleanup(func() { exitProcess = prev })

	e := newIdleEngine(t)
	dir := t.TempDir()
	s := &shutdown{eng: e, instance: filepath.Join(dir, "instance.json"), profile: filepath.Join(dir, "wv2-x")}
	writeFile(t, s.instance, "{}")
	writeFile(t, filepath.Join(s.profile, "f"), "x")

	s.endSession()
	if !e.Closed() {
		t.Error("engine still open")
	}
	for _, p := range []string{s.instance, s.profile} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s left behind", filepath.Base(p))
		}
	}
	if len(codes) != 1 || codes[0] != 0 {
		t.Fatalf("exit calls %v, want [0]", codes)
	}

	// A second WM_ENDSESSION (or main's own cleanup) after it is harmless.
	s.endSession()
	if len(codes) != 2 {
		t.Errorf("exit calls %v", codes)
	}
}

func TestEndSessionExitsAfterPanic(t *testing.T) {
	var codes []int
	prev := exitProcess
	exitProcess = func(code int) { codes = append(codes, code) }
	t.Cleanup(func() { exitProcess = prev })

	// An engine without a store panics while saving the library.
	s := &shutdown{eng: &Engine{}}
	s.endSession()
	if len(codes) != 1 {
		t.Fatalf("exit calls %v after a panic", codes)
	}
}
