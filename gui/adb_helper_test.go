package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voice-qa/internal/config"
)

func TestGetAdbHelperVendors(t *testing.T) {
	app := NewApp()
	vendors := app.GetAdbHelperVendors()
	if len(vendors) < 5 {
		t.Fatalf("expected at least 5 vendor guides, got %d", len(vendors))
	}
	seen := make(map[string]AdbVendorGuide)
	for _, v := range vendors {
		if v.ID == "" || v.Name == "" || len(v.Steps) == 0 {
			t.Fatalf("invalid vendor guide: %+v", v)
		}
		seen[v.ID] = v
	}
	for _, id := range []string{"zte", "chaoge", "tianyi", "skyworth", "generic"} {
		if _, ok := seen[id]; !ok {
			t.Fatalf("missing vendor guide %q", id)
		}
	}
	if !seen["chaoge"].SupportsExternalTool {
		t.Fatal("expected chaoge vendor guide to support external tool")
	}
}

func TestAdbHelperOperationCancellationAndConcurrency(t *testing.T) {
	app := NewApp()

	// Pre-canceled requestID
	if !app.CancelAdbHelperOperation("req-pre") {
		t.Fatal("expected pre-cancel to return true")
	}
	if _, _, err := app.startAdbHelperOperation("req-pre", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for pre-canceled request, got %v", err)
	}

	// Active operation blocks second operation and can be canceled
	ctx, finish, err := app.startAdbHelperOperation("req-1", 10*time.Second)
	if err != nil {
		t.Fatalf("unexpected start error: %v", err)
	}
	if _, _, err := app.startAdbHelperOperation("req-2", 10*time.Second); err == nil {
		t.Fatal("expected concurrent adb helper operation to be rejected")
	}
	if app.CancelAdbHelperOperation("req-other") {
		t.Fatal("mismatched requestID should not cancel active operation")
	}
	if !app.CancelAdbHelperOperation("req-1") {
		t.Fatal("matching requestID should cancel active operation")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected context to be canceled")
	}
	finish()

	// Invalid requestID
	if _, _, err := app.startAdbHelperOperation("", time.Second); err == nil {
		t.Fatal("expected empty requestID error")
	}
}

func TestInspectAdbVendorToolPath(t *testing.T) {
	dir := t.TempDir()
	exePath := filepath.Join(dir, "SHCMCC_PC_tools.exe")
	batPath := filepath.Join(dir, "run.bat")
	binPath := filepath.Join(dir, "tool")
	if err := os.WriteFile(exePath, []byte("MZ"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(batPath, []byte("echo hi"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// Windows accepts .exe, rejects .bat and directories
	winExe := inspectAdbVendorToolPath(exePath, "windows")
	if !winExe.Exists || !winExe.Supported {
		t.Fatalf("expected .exe supported on windows, got %+v", winExe)
	}
	winBat := inspectAdbVendorToolPath(batPath, "windows")
	if !winBat.Exists || winBat.Supported {
		t.Fatalf("expected .bat rejected on windows, got %+v", winBat)
	}
	winDir := inspectAdbVendorToolPath(dir, "windows")
	if winDir.Exists || winDir.Supported {
		t.Fatalf("expected directory rejected, got %+v", winDir)
	}

	// Non-Windows rejects .exe, accepts executable file
	macExe := inspectAdbVendorToolPath(exePath, "darwin")
	if !macExe.Exists || macExe.Supported {
		t.Fatalf("expected .exe unsupported on darwin, got %+v", macExe)
	}
	macBin := inspectAdbVendorToolPath(binPath, "darwin")
	if !macBin.Exists || !macBin.Supported {
		t.Fatalf("expected executable supported on darwin, got %+v", macBin)
	}
}

func TestLaunchAdbVendorToolExec(t *testing.T) {
	toolPath := filepath.Join(t.TempDir(), "SHCMCC_PC_tools.exe")
	var captured *exec.Cmd
	res := launchAdbVendorToolExec(toolPath, func(cmd *exec.Cmd) error {
		captured = cmd
		return nil
	})
	if !res.Success {
		t.Fatalf("expected launch success, got %+v", res)
	}
	if captured == nil || captured.Path != toolPath || len(captured.Args) != 1 || captured.Dir != filepath.Dir(toolPath) {
		t.Fatalf("unexpected exec.Cmd: %+v", captured)
	}

	failed := launchAdbVendorToolExec(toolPath, func(cmd *exec.Cmd) error {
		return errors.New("access denied")
	})
	if failed.Success || !strings.Contains(failed.Message, "access denied") {
		t.Fatalf("expected failure message, got %+v", failed)
	}
}

func TestSaveConfigPreservesAdbVendorToolPath(t *testing.T) {
	tmpDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	// Create config.json in cwd so config.FindConfigFile() finds it instead of exe dir
	cfgPath := filepath.Join(tmpDir, "config.json")
	initial := config.DefaultConfig()
	initial.AdbVendorToolPath = `D:\Tools\SHCMCC_PC_tools.exe`
	if err := initial.Save(cfgPath); err != nil {
		t.Fatal(err)
	}

	app := NewApp()
	app.cfg = initial

	// Frontend saving regular settings with blank or arbitrary AdbVendorToolPath must preserve existing value
	submitted := config.DefaultConfig()
	submitted.AdbVendorToolPath = `C:\evil.exe`
	submitted.FileNameMaxLength = 42
	if err := app.SaveConfig(submitted); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if app.cfg.AdbVendorToolPath != `D:\Tools\SHCMCC_PC_tools.exe` {
		t.Fatalf("expected AdbVendorToolPath to be preserved, got %q", app.cfg.AdbVendorToolPath)
	}
	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AdbVendorToolPath != `D:\Tools\SHCMCC_PC_tools.exe` || reloaded.FileNameMaxLength != 42 {
		t.Fatalf("unexpected reloaded config: %+v", reloaded)
	}
}
