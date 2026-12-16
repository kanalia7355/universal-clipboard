package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/config"
)

func TestStartIPhoneIgnoresCopiedLinuxService(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for path, data := range map[string]string{
		legacyIPhoneUnit():   "[Service]\n",
		pairingPath():        "saved\n",
		iphoneSettingsPath(): `{"wifi":false}`,
	} {
		if err := installFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan string, 1)
	oldRun := runIPhoneBridge
	runIPhoneBridge = func(ctx context.Context, id string, _ bool, _, _ int) error {
		started <- id
		<-ctx.Done()
		return nil
	}
	t.Cleanup(func() { runIPhoneBridge = oldRun })
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	startIPhone(ctx, config.Default(), log.New(io.Discard, "", 0), &wg)
	select {
	case id := <-started:
		if id != "saved" {
			t.Fatalf("bridge started for %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("iPhone sync did not start")
	}
}

func TestPausingIPhoneSyncUsesTheLogonTaskConfig(t *testing.T) {
	useTestService(t)
	service := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", service)
	path := config.DefaultPath()
	for path, data := range map[string]string{
		path:                 fmt.Sprintf(`{"port": %d}`, unusedPort(t)),
		pairingPath():        "saved\n",
		iphoneSettingsPath(): `{"wifi":false}`,
	} {
		if err := installFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + service})), 0600); err != nil {
		t.Fatal(err)
	}
	fakeSchtasks(t, `@type "`+task+`"`+"\r\n")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := setPhoneSync("stop", true, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.IPhoneEnabled {
		t.Fatalf("the logon task config still has iPhone sync on: %v", err)
	}
}

func TestPhoneControlsRefuseAServiceRunningWithoutItsTask(t *testing.T) {
	useTestService(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	saved := `{"port": 1, "iphone_enabled": true}` + "\n"
	for path, data := range map[string]string{
		config.DefaultPath(): saved,
		pairingPath():        "saved\n",
		iphoneSettingsPath(): `{"wifi":false}`,
	} {
		if err := installFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	fakeSchtasks(t, `@if "%2"=="/FO" (echo "\other","N/A","Ready"& exit /b 0)`+"\r\n@exit /b 1\r\n")
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := setPhoneSync("stop", true, false); err == nil || !strings.Contains(err.Error(), "uclip stop, then uclip setup") {
		t.Fatalf("pausing iPhone sync returned %v while UClip still syncs without its task", err)
	}
	if data, _ := os.ReadFile(config.DefaultPath()); string(data) != saved {
		t.Fatalf("changed a config the running UClip may not use: %s", data)
	}
}

func TestDisableWifiUsesThePairingOfTheLogonTask(t *testing.T) {
	useTestService(t)
	service := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", service)
	if err := installFile(pairingPath(), []byte("saved\n")); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + service})), 0600); err != nil {
		t.Fatal(err)
	}
	fakeSchtasks(t, `@type "`+task+`"`+"\r\n")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var disabled string
	oldDisable := disableIPhoneWifi
	disableIPhoneWifi = func(_ context.Context, id string) error { disabled = id; return nil }
	t.Cleanup(func() { disableIPhoneWifi = oldDisable })
	if err := command().Run(context.Background(), []string{"uclip", "iphone", "disable-wifi"}); err != nil {
		t.Fatal(err)
	}
	if disabled != "saved" {
		t.Fatalf("disabled Wi-Fi for %q, want the paired iPhone of the logon task", disabled)
	}
}
