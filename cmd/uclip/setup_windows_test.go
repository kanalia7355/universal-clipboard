package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/config"
	"github.com/narasaka/universal-clipboard/internal/protocol"
)

type parsedTask struct {
	UserID string `xml:"Triggers>LogonTrigger>UserId"`
	Exec   struct {
		Command   string
		Arguments string
	} `xml:"Actions>Exec"`
	Battery string `xml:"Settings>DisallowStartIfOnBatteries"`
}

func parseTask(t *testing.T, text string) parsedTask {
	t.Helper()
	var task parsedTask
	decoder := xml.NewDecoder(strings.NewReader(text))
	decoder.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := decoder.Decode(&task); err != nil {
		t.Fatal(err)
	}
	return task
}

func useTestService(t *testing.T) {
	t.Helper()
	var suffix [8]byte
	rand.Read(suffix[:])
	id := hex.EncodeToString(suffix[:])
	event, name := stopEvent, taskName
	stopEvent = windows.StringToUTF16Ptr(`Local\dev.narasaka.uclip.test-` + id)
	taskName = func() string { return "UClip-test-" + id }
	t.Cleanup(func() { stopEvent, taskName = event, name })
}

func TestTaskRunsExecutableHidden(t *testing.T) {
	bin := `C:\Program Files\R&D <tools>\uclip.exe`
	task := parseTask(t, taskXML(bin, "S-1-5-21-1", nil))
	if task.Exec.Command != "conhost.exe" || task.Exec.Arguments != `--headless "C:\Program Files\R&D <tools>\uclip.exe" up --service` {
		t.Fatalf("action %+v", task.Exec)
	}
	if task.UserID != "S-1-5-21-1" || task.Battery != "false" {
		t.Fatalf("task %+v", task)
	}
}

func TestLogonTaskKeepsSetupEnvironment(t *testing.T) {
	shell := t.TempDir()
	t.Chdir(shell)
	want := map[string]string{
		"XDG_CONFIG_HOME":            `R&D cfg %USERPROFILE%`,
		"TS_SOCKET":                  `\\.\pipe\tailscale "test"\`,
		"ADB_SERVER_SOCKET":          "tcp:localhost:5038",
		"ANDROID_ADB_SERVER_ADDRESS": "192.0.2.8",
		"ANDROID_ADB_SERVER_PORT":    "15041",
	}
	for key, value := range want {
		t.Setenv(key, value)
	}
	if env, err := setupEnv(nil, false); err != nil || len(env) != 2 {
		t.Fatalf("setup without Android keeps %q (%v)", env, err)
	}
	if err := installFile(androidPairingPath(), []byte(`{"serial":"R5CT0000000"}`)); err != nil {
		t.Fatal(err)
	}
	env, err := setupEnv(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	want["XDG_CONFIG_HOME"] = filepath.Join(shell, want["XDG_CONFIG_HOME"])
	task := parseTask(t, taskXML(`C:\Program Files\uclip.exe`, "S-1-5-21-1", env))
	args, err := windows.DecomposeCommandLine(task.Exec.Arguments)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) < 4 || args[0] != "--headless" || !slices.Equal(args[2:4], []string{"up", "--service"}) {
		t.Fatalf("arguments %q", args)
	}
	for key := range want {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}

	cmd := command()
	up := cmd.Command("up")
	var configPath string
	var phoneBridges bool
	got := map[string]string{}
	up.Action = func(_ context.Context, c *cli.Command) error {
		configPath, phoneBridges = c.String("config"), usePhoneBridges(c)
		for key := range want {
			got[key] = os.Getenv(key)
		}
		return nil
	}
	serviceArgs := slices.DeleteFunc(slices.Clone(args[2:]), func(arg string) bool { return arg == "--service" })
	if err := cmd.Run(context.Background(), append([]string{"uclip"}, serviceArgs...)); err != nil {
		t.Fatal(err)
	}
	if wantPath := filepath.Join(want["XDG_CONFIG_HOME"], "uclip", "config.json"); configPath != wantPath {
		t.Fatalf("service reads %s, want %s", configPath, wantPath)
	}
	if !phoneBridges {
		t.Fatal("service config is not the default profile, so phone sync would not run")
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("%s = %q, want %q", key, got[key], value)
		}
	}
}

func TestSetupKeepsTheAdbServerOfTheSameProfile(t *testing.T) {
	adbKeys := []string{"ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_ADDRESS", "ANDROID_ADB_SERVER_PORT"}
	useShell := func(env ...string) {
		for _, key := range adbKeys {
			t.Setenv(key, "")
			os.Unsetenv(key)
		}
		for _, entry := range env {
			key, value, _ := strings.Cut(entry, "=")
			t.Setenv(key, value)
		}
	}
	usePairedProfile := func() {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if err := installFile(androidPairingPath(), []byte(`{"serial":"R5CT0000000"}`)); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(previousTask string, pairedAndroid bool) (string, []string) {
		t.Helper()
		env, err := setupEnv(func() ([]byte, error) { return []byte(previousTask), nil }, pairedAndroid)
		if err != nil {
			t.Fatal(err)
		}
		adbServer := slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			return !slices.Contains(adbKeys, key)
		})
		return taskXML(`C:\uclip.exe`, "S-1-5-21-1", env), adbServer
	}
	restored := func(task string) []string {
		t.Helper()
		useShell("ADB_SERVER_SOCKET=tcp:localhost:5038", "ANDROID_ADB_SERVER_ADDRESS=192.0.2.9")
		if err := useTaskEnv([]byte(task)); err != nil {
			t.Fatal(err)
		}
		var env []string
		for _, key := range adbKeys {
			if value, ok := os.LookupEnv(key); ok {
				env = append(env, key+"="+value)
			}
		}
		return env
	}
	custom := []string{"ANDROID_ADB_SERVER_ADDRESS=192.0.2.8", "ANDROID_ADB_SERVER_PORT=15041"}

	usePairedProfile()
	useShell(custom...)
	task, _ := setup("", false)
	useShell()
	for range 2 {
		var adbServer []string
		if task, adbServer = setup(task, false); !slices.Equal(adbServer, custom) {
			t.Fatalf("setup from a shell without adb settings uses %q, want %q", adbServer, custom)
		}
	}
	useShell("ANDROID_ADB_SERVER_PORT=5040")
	shellPort, adbServer := setup(task, false)
	if !slices.Equal(adbServer, []string{"ANDROID_ADB_SERVER_PORT=5040"}) {
		t.Fatalf("setup with a shell adb port uses %q", adbServer)
	}
	if env := restored(shellPort); !slices.Equal(env, adbServer) {
		t.Fatalf("the service uses adb server %q, want %q", env, adbServer)
	}
	useShell()
	defaultServer, adbServer := setup(task, true)
	if len(adbServer) != 0 {
		t.Fatalf("pairing Android again uses %q, want the default adb server", adbServer)
	}
	if env := restored(defaultServer); len(env) != 0 {
		t.Fatalf("the service uses adb server %q, want the default adb server", env)
	}
	usePairedProfile()
	if _, adbServer := setup(task, false); len(adbServer) != 0 {
		t.Fatalf("setup for another profile uses %q from the previous task", adbServer)
	}
}

func TestSetupStopsWhenItCannotReadTheAdbServerOfTheTask(t *testing.T) {
	useTestService(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, key := range append([]string{"TS_SOCKET"}, androidEnvKeys...) {
		t.Setenv(key, "")
	}
	if err := installFile(androidPairingPath(), []byte(`{"serial":"R5CT0000000"}`)); err != nil {
		t.Fatal(err)
	}
	listing := func(name string) string {
		return `@if "%2"=="/FO" (echo "\` + name + `","N/A","Ready"& exit /b 0)` + "\r\n"
	}
	fakeSchtasks(t, listing(taskName())+"@echo ERROR: Access is denied.>&2\r\n@exit /b 1\r\n")
	if env, err := setupEnv(setupTask, false); err == nil || !strings.Contains(err.Error(), "Access is denied") {
		t.Fatalf("setup dropped the adb server of a task it could not read and kept %q (%v)", env, err)
	}
	if env, err := setupEnv(setupTask, true); err != nil || len(env) != 1 {
		t.Fatalf("pairing Android again keeps %q (%v)", env, err)
	}
	fakeSchtasks(t, listing(taskName()+"-other")+"@exit /b 1\r\n")
	if env, err := setupEnv(setupTask, false); err != nil || len(env) != 1 {
		t.Fatalf("setup without a task keeps %q (%v)", env, err)
	}
}

func TestStartReadsTheConfigOfTheLogonTask(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "service config")
	task := taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "shell config"))
	if err := useTaskEnv([]byte(task)); err != nil {
		t.Fatal(err)
	}
	if path, want := config.DefaultPath(), filepath.Join(dir, "uclip", "config.json"); path != want {
		t.Fatalf("uclip start checks %s, want %s", path, want)
	}
}

func TestStartKeepsTheDefaultProfileOfTheLogonTask(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	os.Unsetenv("XDG_CONFIG_HOME")
	env, err := setupEnv(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	task := taskXML(`C:\uclip.exe`, "S-1-5-21-1", env)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "shell config"))
	if err := useTaskEnv([]byte(task)); err != nil {
		t.Fatal(err)
	}
	if path, want := config.DefaultPath(), filepath.Join(home, ".config", "uclip", "config.json"); path != want {
		t.Fatalf("uclip start checks %s, want %s", path, want)
	}
}

func TestServiceConfigKeepsOneDeviceID(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := config.DefaultPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"port": 9000, "custom": {"keep": true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadServiceConfig()
	if err != nil {
		t.Fatal(err)
	}
	service, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DeviceID != service.DeviceID || service.Port != 9000 {
		t.Fatalf("setup expects device %s on port %d, service uses %s on port %d", cfg.DeviceID, cfg.Port, service.DeviceID, service.Port)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"keep": true`) {
		t.Fatalf("saving the device ID dropped a setting:\n%s", data)
	}
}

func TestServiceConfigKeepsALinkedConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	target := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(target, []byte(`{"port": 9000}`), 0600); err != nil {
		t.Fatal(err)
	}
	path := config.DefaultPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("symlinks do not resolve here: %v", err)
	}
	cfg, err := loadServiceConfig()
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config.json is no longer a link: %v", err)
	}
	saved, err := config.Load(target)
	if err != nil {
		t.Fatal(err)
	}
	if saved.DeviceID != cfg.DeviceID {
		t.Fatalf("linked config has device %s, setup expects %s", saved.DeviceID, cfg.DeviceID)
	}
}

func TestStopSignalsRunningServiceWithoutTask(t *testing.T) {
	useTestService(t)
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	signalled := make(chan struct{})
	go func() {
		if event, _ := windows.WaitForSingleObject(h, 10_000); event == windows.WAIT_OBJECT_0 {
			close(signalled)
		}
		windows.CloseHandle(h)
	}()
	if err := manageService("stop"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signalled:
	case <-time.After(time.Second):
		t.Fatal("UClip was not signalled to stop")
	}
}

func TestStopReportsServiceItCannotSignal(t *testing.T) {
	useTestService(t)
	sd, err := windows.SecurityDescriptorFromString("D:P")
	if err != nil {
		t.Fatal(err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	h, err := windows.CreateEvent(sa, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := manageService("stop"); err == nil || errors.Is(err, errNoService) {
		t.Fatalf("stop returned %v for a running UClip it cannot signal", err)
	}
}

func TestStopWithoutServiceExplainsNothingIsInstalled(t *testing.T) {
	useTestService(t)
	if err := manageService("stop"); !errors.Is(err, errNoService) {
		t.Fatalf("stop returned %v, want %v", err, errNoService)
	}
}

func fakeSchtasks(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schtasks.cmd"), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestTaskLookupTellsAMissingTaskFromAFailingScheduler(t *testing.T) {
	useTestService(t)
	listing := func(name string) string {
		return `@if "%2"=="/FO" (echo "\` + name + `","N/A","Ready"& exit /b 0)` + "\r\n"
	}
	for _, tc := range []struct {
		name, script, message string
		absent                bool
	}{
		{"scheduler unavailable", "@exit /b 1\r\n", "exit status 1", false},
		{"listed but unreadable", listing(taskName()) + "@echo ERROR: Access is denied.>&2\r\n@exit /b 1\r\n", "Access is denied", false},
		{"absent", listing(taskName()+"-other") + "@exit /b 1\r\n", errNoService.Error(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeSchtasks(t, tc.script)
			_, err := registeredTask()
			if err == nil || errors.Is(err, errNoService) != tc.absent || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got %v, want an error with %q, missing task %v", err, tc.message, tc.absent)
			}
		})
	}
}

func unusedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestStartRunsATaskThatExitsAtOnceOnlyAFewTimes(t *testing.T) {
	useTestService(t)
	runs := filepath.Join(t.TempDir(), "runs")
	fakeSchtasks(t, `@echo run>>"`+runs+`"`+"\r\n")
	if err := startService(context.Background(), &config.Config{Port: unusedPort(t), DeviceID: "service"}); err == nil {
		t.Fatal("started a task that never ran UClip")
	}
	data, _ := os.ReadFile(runs)
	if n := strings.Count(string(data), "run"); n == 0 || n > 5 {
		t.Fatalf("ran the task %d times", n)
	}
}

func TestSetupNeedsThePortAndTheServiceDeviceID(t *testing.T) {
	useTestService(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(protocol.PeerHealth{Version: "test", DeviceID: "foreground"})
	}))
	defer server.Close()
	cfg := &config.Config{Port: server.Listener.Addr().(*net.TCPAddr).Port, DeviceID: "service"}
	if err := checkForeground(context.Background(), cfg.Port); err == nil || !strings.Contains(err.Error(), "another Windows session") {
		t.Fatalf("setup returned %v while another UClip uses the port", err)
	}
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := startService(ctx, cfg); err == nil {
		t.Fatal("start accepted a UClip with another device ID")
	}
}

func TestLogStaysInTheUserCacheWithoutLocalAppData(t *testing.T) {
	t.Setenv("LOCALAPPDATA", "")
	if path := logPath(); !filepath.IsAbs(path) {
		t.Fatalf("service logs to %s, relative to its working directory", path)
	}
}

func TestStartIgnoresTheShellConfigForAnOldTask(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "shell config"))
	if err := useTaskEnv([]byte(taskXML(`C:\uclip.exe`, "S-1-5-21-1", nil))); err != nil {
		t.Fatal(err)
	}
	if path, want := config.DefaultPath(), filepath.Join(home, ".config", "uclip", "config.json"); path != want {
		t.Fatalf("uclip start checks %s, want %s", path, want)
	}
}

func serviceInOtherSession(t *testing.T, bin, deviceID string) string {
	t.Helper()
	useTestService(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(protocol.PeerHealth{Version: "test", DeviceID: "service"})
	}))
	t.Cleanup(server.Close)
	dir := filepath.Join(t.TempDir(), "service config")
	path := filepath.Join(dir, "uclip", "config.json")
	if deviceID != "" {
		port := server.Listener.Addr().(*net.TCPAddr).Port
		if err := config.Save(path, &config.Config{DeviceID: deviceID, Port: port}); err != nil {
			t.Fatal(err)
		}
	}
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(bin, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})), 0600); err != nil {
		t.Fatal(err)
	}
	fakeSchtasks(t, `@type "`+task+`"`+"\r\n")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "shell config"))
	return path
}

func TestStopAndUpgradeReportUClipInAnotherSession(t *testing.T) {
	bin := `C:\uclip.exe`
	serviceInOtherSession(t, bin, "service")
	if err := manageService("stop"); err == nil || !strings.Contains(err.Error(), "another Windows session") || !strings.Contains(err.Error(), "Ctrl+C") {
		t.Errorf("stop returned %v while UClip runs in another session", err)
	}
	if err := restartUpgradedServices(bin); err == nil || !strings.Contains(err.Error(), "another Windows session") || !strings.Contains(err.Error(), "Ctrl+C") {
		t.Errorf("upgrade returned %v while UClip runs in another session", err)
	}
}

func TestStopAndUpgradeLeaveOtherUClipSetupsAlone(t *testing.T) {
	t.Run("another installation", func(t *testing.T) {
		serviceInOtherSession(t, `C:\other\uclip.exe`, "service")
		if err := restartUpgradedServices(`C:\uclip.exe`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("another device", func(t *testing.T) {
		serviceInOtherSession(t, `C:\uclip.exe`, "other")
		if err := manageService("stop"); err != nil {
			t.Fatal(err)
		}
		if err := restartUpgradedServices(`C:\uclip.exe`); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("missing config", func(t *testing.T) {
		path := serviceInOtherSession(t, `C:\uclip.exe`, "")
		if err := manageService("stop"); err != nil {
			t.Fatal(err)
		}
		if err := restartUpgradedServices(`C:\uclip.exe`); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("checking UClip created %s: %v", path, err)
		}
	})
	t.Run("no task scheduler", func(t *testing.T) {
		useTestService(t)
		fakeSchtasks(t, "@exit /b 1\r\n")
		if err := restartUpgradedServices(`C:\uclip.exe`); err != nil {
			t.Fatal(err)
		}
	})
}

func TestHelperStopsUClip(t *testing.T) {
	event := os.Getenv("UCLIP_TEST_STOP_EVENT")
	if event == "" {
		t.Skip("runs as the concurrent uclip stop of the upgrade tests")
	}
	stopEvent = windows.StringToUTF16Ptr(event)
	os.Stdout.WriteString("stopping\n")
	if err := manageService("stop"); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeKeepsUClipStoppedDuringTheTaskLookup(t *testing.T) {
	useTestService(t)
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	go func() {
		windows.WaitForSingleObject(h, 10_000)
		windows.CloseHandle(h)
	}()
	dir := filepath.Join(t.TempDir(), "service config")
	if err := config.Save(filepath.Join(dir, "uclip", "config.json"), &config.Config{DeviceID: "service", Port: unusedPort(t)}); err != nil {
		t.Fatal(err)
	}
	bin := `C:\uclip.exe`
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(bin, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})), 0600); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	t.Setenv("UCLIP_TEST_STOP_EVENT", windows.UTF16PtrToString(stopEvent))
	fakeSchtasks(t, `@if "%1"=="/Run" (echo run>>"`+runs+`"& exit /b 0)`+"\r\n"+
		`@if "%2"=="/FO" exit /b 1`+"\r\n"+
		`@if defined UCLIP_STOPPING exit /b 1`+"\r\n"+
		`@set UCLIP_STOPPING=1`+"\r\n"+
		`@"`+helper+`" -test.run=TestHelperStopsUClip >nul`+"\r\n"+
		`@if errorlevel 1 exit /b 1`+"\r\n"+
		`@type "`+task+`"`+"\r\n")
	if err := restartUpgradedServices(bin); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(runs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upgrade started UClip after uclip stop: %v", err)
	}
}

func stopDuringRestart(t *testing.T, restart func() error) {
	useTestService(t)
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var healthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(protocol.PeerHealth{Version: "test", DeviceID: "service"})
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "service config")
	if err := config.Save(filepath.Join(dir, "uclip", "config.json"), &config.Config{DeviceID: "service", Port: server.Listener.Addr().(*net.TCPAddr).Port}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", dir)
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})), 0600); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	fakeSchtasks(t, `@if "%1"=="/Run" (echo run>>"`+runs+`"& exit /b 0)`+"\r\n"+`@type "`+task+`"`+"\r\n")
	stopper := exec.Command(helper, "-test.run=TestHelperStopsUClip")
	stopper.Env = append(os.Environ(), "UCLIP_TEST_STOP_EVENT="+windows.UTF16PtrToString(stopEvent))
	output, err := stopper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	healthy.Store(true)
	stopperStarted := make(chan error, 1)
	replacementStopped := make(chan bool, 1)
	go func() {
		defer close(replacementStopped)
		windows.WaitForSingleObject(h, 10_000)
		err := stopper.Start()
		stopperStarted <- err
		if err == nil {
			bufio.NewReader(output).ReadString('\n')
			windows.WaitForSingleObject(h, 2_000)
		}
		healthy.Store(false)
		windows.CloseHandle(h)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if _, err := os.Stat(runs); err == nil {
				restarted, err := windows.CreateEvent(nil, 0, 0, stopEvent)
				if err != nil {
					if restarted != 0 {
						windows.CloseHandle(restarted)
					}
					return
				}
				healthy.Store(true)
				event, err := windows.WaitForSingleObject(restarted, 10_000)
				healthy.Store(false)
				windows.CloseHandle(restarted)
				replacementStopped <- err == nil && event == windows.WAIT_OBJECT_0
				return
			}
		}
	}()
	if err := restart(); err != nil {
		t.Fatal(err)
	}
	if err := <-stopperStarted; err != nil {
		t.Fatal(err)
	}
	if err := stopper.Wait(); err != nil {
		t.Fatalf("uclip stop failed: %v", err)
	}
	if !<-replacementStopped {
		t.Fatal("the restarted service did not receive a stop signal")
	}
	if running, err := serviceRunning(); err != nil || running {
		t.Fatalf("uclip stop succeeded, but UClip is running: %v, %v", running, err)
	}
}

func TestStopDuringAnUpgradeKeepsUClipStopped(t *testing.T) {
	stopDuringRestart(t, func() error { return restartUpgradedServices(`C:\uclip.exe`) })
}

func TestStopWhilePausingPhoneSyncKeepsUClipStopped(t *testing.T) {
	stopDuringRestart(t, func() error { return restartService(false) })
}

func TestStartRecognizesTheTaskInAnotherSession(t *testing.T) {
	useTestService(t)
	runs := filepath.Join(t.TempDir(), "runs")
	fakeSchtasks(t, `@if "%1"=="/Run" echo run>>"`+runs+`"`+"\r\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := os.Stat(runs); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(protocol.PeerHealth{Version: "test", DeviceID: "desktop"})
	}))
	defer server.Close()
	cfg := &config.Config{Port: server.Listener.Addr().(*net.TCPAddr).Port, DeviceID: "desktop"}
	if err := startService(context.Background(), cfg); err != nil {
		t.Fatalf("start failed while the desktop task was healthy: %v", err)
	}
	if data, err := os.ReadFile(runs); err != nil || strings.Count(string(data), "run") != 1 {
		t.Fatalf("expected a single launch, got %q, %v", data, err)
	}
}

func TestStopDuringStartKeepsUClipStopped(t *testing.T) {
	useTestService(t)
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var healthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(protocol.PeerHealth{Version: "test", DeviceID: "service"})
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "service config")
	if err := config.Save(filepath.Join(dir, "uclip", "config.json"), &config.Config{DeviceID: "service", Port: server.Listener.Addr().(*net.TCPAddr).Port}); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(t.TempDir(), "task.xml")
	if err := os.WriteFile(task, []byte(taskXML(`C:\uclip.exe`, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})), 0600); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(t.TempDir(), "runs")
	fakeSchtasks(t, `@if "%1"=="/Run" (echo run>>"`+runs+`"& exit /b 0)`+"\r\n"+`@type "`+task+`"`+"\r\n")
	stopper := exec.Command(helper, "-test.run=^TestHelperStopsUClip$")
	stopper.Env = append(os.Environ(), "UCLIP_TEST_STOP_EVENT="+windows.UTF16PtrToString(stopEvent))
	output, err := stopper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(runs); err == nil {
				break
			}
		}
		if err := stopper.Start(); err != nil {
			stopped <- err
			return
		}
		bufio.NewReader(output).ReadString('\n')
		exited := make(chan error, 1)
		go func() { exited <- stopper.Wait() }()
		select {
		case err := <-exited:
			exited <- err
		case <-time.After(1500 * time.Millisecond):
		}
		h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
		if h == 0 {
			stopped <- err
			return
		}
		healthy.Store(true)
		select {
		case err := <-exited:
			stopped <- err
			windows.WaitForSingleObject(h, 5_000)
		default:
			windows.WaitForSingleObject(h, 10_000)
			healthy.Store(false)
			windows.CloseHandle(h)
			stopped <- <-exited
			return
		}
		healthy.Store(false)
		windows.CloseHandle(h)
	}()
	if err := manageService("start"); err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("uclip stop failed: %v", err)
	}
	if running, err := serviceRunning(); err != nil || running {
		t.Fatalf("uclip stop succeeded, but UClip is running: %v, %v", running, err)
	}
}

func TestStartReadsTheTaskEnvironmentOnlyFromTheServiceArguments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(t.TempDir(), "service config")
	env := []string{"XDG_CONFIG_HOME=" + dir}
	oem := strings.NewReplacer("é", "\x82")
	for _, tc := range []struct {
		name, bin string
		env       []string
		export    func(string) string
		want      string
	}{
		{"executable folder with spaces", `C:\Program Files\--task-env=dGVzdA\uclip.exe`, env, nil, dir},
		{"executable folder without spaces", `C:\--task-env=dGVzdA\uclip.exe`, env, nil, dir},
		{"old task in such a folder", `C:\--task-env=dGVzdA\uclip.exe`, nil, nil, filepath.Join(home, ".config")},
		{"task metadata", `C:\uclip.exe`, env, func(task string) string {
			return strings.Replace(task, "<Description>", "<Author>PC\\--task-env=dGVzdA</Author><Description>", 1)
		}, dir},
		{"localized export with escaped characters", `C:\Users\José\R&D <tools>\--task-env=dGVzdA\uclip.exe`, env, func(task string) string {
			return oem.Replace(strings.ReplaceAll(task, "&#34;", `"`))
		}, dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "shell config"))
			task := taskXML(tc.bin, "S-1-5-21-1", tc.env)
			if tc.export != nil {
				task = tc.export(task)
			}
			if err := useTaskEnv([]byte(task)); err != nil {
				t.Fatal(err)
			}
			if path, want := config.DefaultPath(), filepath.Join(tc.want, "uclip", "config.json"); path != want {
				t.Fatalf("uclip start checks %s, want %s", path, want)
			}
		})
	}
}

func TestServiceLogPreservesMessagesWhenRotationFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "uclip.log")
	if err := os.WriteFile(path, []byte("previous\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "uclip.old.log"), 0700); err != nil {
		t.Fatal(err)
	}
	log, err := openServiceLog(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = log.WriteString("current\n")
	if closeErr := log.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "previous\ncurrent\n" {
		t.Fatalf("log after failed rotation: %q, %v", data, err)
	}
}

func TestStatusCommandUsesTheServicePort(t *testing.T) {
	if got := statusCommand(9090); got != "uclip status --port 9090" {
		t.Fatalf("custom port status command: %q", got)
	}
	if got := statusCommand(config.DefaultPort); got != "uclip status" {
		t.Fatalf("default status command: %q", got)
	}
}

func TestUpgradeLeavesAReplacedTaskRunning(t *testing.T) {
	useTestService(t)
	dir := t.TempDir()
	t.Setenv("USERPROFILE", dir)
	bin := `C:\one\uclip.exe`
	for name, exe := range map[string]string{"first.xml": bin, "second.xml": `C:\two\uclip.exe`} {
		task := taskXML(exe, "S-1-5-21-1", []string{"XDG_CONFIG_HOME=" + dir})
		if err := os.WriteFile(filepath.Join(dir, name), []byte(task), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fakeSchtasks(t, `@if exist "`+dir+`\first.xml" (type "`+dir+`\first.xml"& del "`+dir+`\first.xml"& exit /b 0)`+"\r\n"+
		`@type "`+dir+`\second.xml"`+"\r\n")
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := restartUpgradedServices(bin); err != nil {
		t.Error(err)
	}
	if event, err := windows.WaitForSingleObject(h, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("upgrade signaled the new installation: %d, %v", event, err)
	}
}
