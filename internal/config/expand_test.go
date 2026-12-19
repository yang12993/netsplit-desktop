package config

import (
	"testing"
)

func TestExpandPathWindowsEnv(t *testing.T) {
	t.Setenv("LOCALAPPDATA", `C:\Users\demo\AppData\Local`)
	got := ExpandPath(`%LOCALAPPDATA%\Programs\antigravity\Antigravity.exe`)
	want := `C:\Users\demo\AppData\Local\Programs\antigravity\Antigravity.exe`
	if got != want {
		t.Fatalf("ExpandPath = %q, want %q", got, want)
	}
	if ExpandPath(`C:\plain\app.exe`) != `C:\plain\app.exe` {
		t.Fatal("plain path changed")
	}
}
