package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeStub(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func requireIsolatedTmp(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skipf("python3 unavailable: %v", err)
	}
	if err := exec.Command("unshare", "-r", "-m", "sh", "-c", "mount -t tmpfs tmpfs /tmp").Run(); err != nil {
		t.Skipf("unshare mount namespace unavailable: %v", err)
	}
}

// Stubs live in /var/tmp so mounting a fresh tmpfs over /tmp inside unshare does not hide them.
func newStubDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "sbx-desktop-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func runDesktopIsolated(t *testing.T, stubDir, preSetup, postCheck string) (string, error) {
	t.Helper()
	scriptPath, err := filepath.Abs("../sbx-desktop")
	if err != nil {
		t.Fatal(err)
	}
	homeDir := newStubDir(t)
	shellCmd := fmt.Sprintf(
		"mount -t tmpfs tmpfs /tmp && export HOME=%q PATH=%q SBX_DESKTOP_TERMINAL=0 && %s && bash %q && %s",
		homeDir,
		stubDir+":/usr/bin:/bin",
		preSetup,
		scriptPath,
		postCheck,
	)
	cmd := exec.Command("unshare", "-r", "-m", "bash", "-ec", shellCmd)
	out, runErr := cmd.CombinedOutput()
	return string(out), runErr
}

func installCommonDesktopStubs(t *testing.T, stubDir string) {
	t.Helper()
	writeStub(t, stubDir, "mksock", `exec python3 -c '
import os, socket, sys
p = sys.argv[1]
os.makedirs(os.path.dirname(p), exist_ok=True)
if os.path.exists(p):
    os.unlink(p)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(p)
s.close()
' "$1"`)
	writeStub(t, stubDir, "dbus-daemon", `mksock /tmp/dbus-session`)
	writeStub(t, stubDir, "Xvnc", `mksock /tmp/.X11-unix/X0`)
	writeStub(t, stubDir, "openbox", `touch /tmp/openbox-started`)
	writeStub(t, stubDir, "xsetroot", `exit 0`)
	writeStub(t, stubDir, "feh", `exit 0`)
	writeStub(t, stubDir, "tint2", `exit 0`)
	writeStub(t, stubDir, "fcitx5", `exit 0`)
	writeStub(t, stubDir, "cua-driver", `exit 0`)
	writeStub(t, stubDir, "sbx-audio", `touch /tmp/audio-up`)
	writeStub(t, stubDir, "curl", `[ -f /tmp/audio-up ]`)
	writeStub(t, stubDir, "sleep", `exit 0`)
}

func TestSBXDesktopAudioFailures(t *testing.T) {
	requireIsolatedTmp(t)

	t.Run("stale pulse socket recovers on warm desktop", func(t *testing.T) {
		stubDir := newStubDir(t)
		installCommonDesktopStubs(t, stubDir)
		writeStub(t, stubDir, "pactl", `
if [ ! -f /tmp/pulse-restarted ]; then
  exit 1
fi
if [ "$1" = "list" ]; then
  echo "0	sbx_out.monitor	module-null-sink.c	s16le 2ch 48000Hz	IDLE"
fi
exit 0
`)
		writeStub(t, stubDir, "pulseaudio", `
if [ -e /tmp/pulse-socket ]; then
  echo "stale socket was not removed before restart" >&2
  exit 1
fi
mksock /tmp/pulse-socket
touch /tmp/pulse-restarted
`)

		out, err := runDesktopIsolated(t, stubDir,
			"mksock /tmp/.X11-unix/X0 && mksock /tmp/pulse-socket",
			"[ -f /tmp/pulse-restarted ] && [ -f /tmp/audio-up ]",
		)
		if err != nil {
			t.Fatalf("sbx-desktop failed: %v\noutput:\n%s", err, out)
		}
		if strings.Contains(out, "continuing without audio") {
			t.Fatalf("unexpected fallback when pulseaudio recovered:\n%s", out)
		}
	})

	t.Run("broken pulseaudio on warm desktop exits zero", func(t *testing.T) {
		stubDir := newStubDir(t)
		installCommonDesktopStubs(t, stubDir)
		writeStub(t, stubDir, "pactl", `exit 1`)
		writeStub(t, stubDir, "pulseaudio", `echo "broken pulse config" >&2; exit 1`)

		out, err := runDesktopIsolated(t, stubDir,
			"mksock /tmp/.X11-unix/X0 && mksock /tmp/pulse-socket",
			"true",
		)
		if err != nil {
			t.Fatalf("sbx-desktop must not fail when audio breaks: %v\noutput:\n%s", err, out)
		}
		if !strings.Contains(out, "continuing without audio") {
			t.Fatalf("expected fallback warning, got:\n%s", out)
		}
	})

	t.Run("broken pulseaudio on cold desktop still starts openbox", func(t *testing.T) {
		stubDir := newStubDir(t)
		installCommonDesktopStubs(t, stubDir)
		writeStub(t, stubDir, "pactl", `exit 1`)
		writeStub(t, stubDir, "pulseaudio", `echo "broken pulse config" >&2; exit 1`)

		out, err := runDesktopIsolated(t, stubDir,
			"true",
			"[ -S /tmp/.X11-unix/X0 ] && [ -f /tmp/openbox-started ]",
		)
		if err != nil {
			t.Fatalf("cold sbx-desktop must still start openbox when audio fails: %v\noutput:\n%s", err, out)
		}
		if !strings.Contains(out, "continuing without audio") {
			t.Fatalf("expected fallback warning, got:\n%s", out)
		}
	})

	t.Run("hanging pactl is bounded by timeout", func(t *testing.T) {
		stubDir := newStubDir(t)
		installCommonDesktopStubs(t, stubDir)
		writeStub(t, stubDir, "timeout", `
echo "$*" >>/tmp/timeout-calls
exit 124
`)
		writeStub(t, stubDir, "pactl", `exit 1`)
		writeStub(t, stubDir, "pulseaudio", `exit 1`)

		out, err := runDesktopIsolated(t, stubDir,
			"mksock /tmp/.X11-unix/X0",
			`grep -q '^2 pactl info$' /tmp/timeout-calls`,
		)
		if err != nil {
			t.Fatalf("sbx-desktop hung or failed under timed-out pactl: %v\noutput:\n%s", err, out)
		}
		if !strings.Contains(out, "continuing without audio") {
			t.Fatalf("expected fallback warning, got:\n%s", out)
		}
	})
}
