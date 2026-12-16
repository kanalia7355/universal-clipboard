package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/narasaka/universal-clipboard/internal/clipboard"
	"github.com/narasaka/universal-clipboard/internal/config"
)

var taskName = func() string {
	if account, err := user.Current(); err == nil {
		return "UClip-" + account.Uid
	}
	return "UClip"
}

var (
	desktopEnvKeys = []string{"XDG_CONFIG_HOME", "TS_SOCKET"}
	androidEnvKeys = []string{"ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_ADDRESS", "ANDROID_ADB_SERVER_PORT"}
	taskEnvKeys    = slices.Concat(desktopEnvKeys, androidEnvKeys)
)

var taskEnvToken = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

var errAddrInUse error = windows.WSAEADDRINUSE

var stopEvent = windows.StringToUTF16Ptr(`Local\dev.narasaka.uclip.stop`)

func logPath() string {
	return filepath.Join(filepath.Dir(config.CacheDir()), "uclip.log")
}

func taskXML(bin, sid string, env []string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>UClip desktop clipboard sync</Description><Documentation>%[3]s</Documentation></RegistrationInfo>
  <Triggers><LogonTrigger><UserId>%[2]s</UserId></LogonTrigger></Triggers>
  <Principals>
    <Principal id="Author"><UserId>%[2]s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="Author">
    <Exec><Command>conhost.exe</Command><Arguments>%[1]s</Arguments></Exec>
  </Actions>
</Task>
`, html.EscapeString(taskArgs(bin, env)), html.EscapeString(sid), installID(bin))
}

func installID(bin string) string {
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(bin))))
	return "uclip-install-" + hex.EncodeToString(sum[:16])
}

func taskArgs(bin string, env []string) string {
	args := "--headless " + syscall.EscapeArg(bin) + " up --service"
	for _, entry := range env {
		args += " --task-env=" + base64.RawURLEncoding.EncodeToString([]byte(entry))
	}
	return args
}

func setupEnv(previousTask func() ([]byte, error), pairedAndroid bool) ([]string, error) {
	configHome, err := filepath.Abs(filepath.Dir(filepath.Dir(config.DefaultPath())))
	if err != nil {
		return nil, fmt.Errorf("resolve the UClip config folder: %w", err)
	}
	env := append([]string{"XDG_CONFIG_HOME=" + configHome}, shellEnv([]string{"TS_SOCKET"})...)
	if _, err := loadAndroidPairing(); err != nil {
		return env, nil
	}
	adbServer := shellEnv(androidEnvKeys)
	if len(adbServer) == 0 && !pairedAndroid {
		task, err := previousTask()
		if err != nil && !errors.Is(err, errNoService) {
			return nil, err
		}
		adbServer = previousAdbServer(task, configHome)
	}
	return append(env, adbServer...), nil
}

func shellEnv(keys []string) []string {
	var env []string
	for _, key := range keys {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func previousAdbServer(task []byte, configHome string) []string {
	encoded, err := taskEnvTokens(task)
	if err != nil {
		return nil
	}
	env, err := decodeTaskEnv(encoded)
	sameProfile := func(entry string) bool { return strings.EqualFold(entry, "XDG_CONFIG_HOME="+configHome) }
	if err != nil || !slices.ContainsFunc(env, sameProfile) {
		return nil
	}
	return slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return !slices.Contains(androidEnvKeys, key)
	})
}

func decodeTaskEnv(encoded []string) ([]string, error) {
	var env []string
	for _, token := range encoded {
		entry, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return nil, fmt.Errorf("read the UClip task environment: %w", err)
		}
		key, _, _ := strings.Cut(string(entry), "=")
		if !slices.Contains(taskEnvKeys, key) {
			return nil, fmt.Errorf("the UClip task sets unsupported variable %q. Run uclip setup again", key)
		}
		env = append(env, string(entry))
	}
	return env, nil
}

func applyTaskEnv(encoded []string) error {
	env, err := decodeTaskEnv(encoded)
	if err != nil {
		return err
	}
	for _, key := range androidEnvKeys {
		os.Unsetenv(key)
	}
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

var errUnknownTask = errors.New("the UClip task does not run uclip up --service. Run uclip setup again")

func taskEnvTokens(task []byte) ([]string, error) {
	_, rest, opened := bytes.Cut(task, []byte("<Arguments>"))
	arguments, _, closed := bytes.Cut(rest, []byte("</Arguments>"))
	if !opened || !closed {
		return nil, errUnknownTask
	}
	args, err := windows.DecomposeCommandLine(html.UnescapeString(string(arguments)))
	if err != nil || len(args) < 4 || args[0] != "--headless" || !slices.Equal(args[2:4], []string{"up", "--service"}) {
		return nil, errUnknownTask
	}
	var encoded []string
	for _, arg := range args[4:] {
		token, ok := strings.CutPrefix(arg, "--task-env=")
		if !ok || !taskEnvToken.MatchString(token) {
			return nil, errUnknownTask
		}
		encoded = append(encoded, token)
	}
	return encoded, nil
}

func useTaskEnv(task []byte) error {
	os.Unsetenv("XDG_CONFIG_HOME")
	encoded, err := taskEnvTokens(task)
	if err != nil {
		return err
	}
	return applyTaskEnv(encoded)
}

func taskServiceRunning(task []byte) bool {
	if useTaskEnv(task) != nil {
		return false
	}
	path := config.DefaultPath()
	if _, err := os.Stat(path); err != nil {
		return false
	}
	cfg, err := config.Load(path)
	if err != nil {
		return false
	}
	return daemonHealth(context.Background(), fmt.Sprintf("127.0.0.1:%d", cfg.Port)).DeviceID == cfg.DeviceID
}

func loadServiceConfig() (*config.Config, error) {
	path := config.DefaultPath()
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errors.New("expected a JSON object in config.json")
	}
	var saved string
	if json.Unmarshal(fields["device_id"], &saved) == nil && saved != "" {
		return cfg, nil
	}
	if fields["device_id"], err = json.Marshal(cfg.DeviceID); err != nil {
		return nil, err
	}
	if data, err = json.MarshalIndent(fields, "", "  "); err != nil {
		return nil, err
	}
	if err := installFile(path, append(data, '\n')); err != nil {
		return nil, fmt.Errorf("save the UClip device ID: %w", err)
	}
	return cfg, nil
}

func schtasks(args ...string) ([]byte, error) {
	out, err := exec.Command("schtasks", args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return out, fmt.Errorf("schtasks %s: %s", args[0], msg)
		}
		return out, fmt.Errorf("schtasks %s: %w", args[0], err)
	}
	return out, nil
}

func registeredTask() ([]byte, error) {
	return readTask("Run uclip setup to repair it")
}

func setupTask() ([]byte, error) {
	return readTask("Its adb server settings cannot be kept. Set the adb server variables and run uclip setup again, or run uclip setup --android to pair again")
}

func readTask(repair string) ([]byte, error) {
	name := taskName()
	task, err := queryTask(name)
	if err == nil {
		return task, nil
	}
	listed, listErr := taskListed(name)
	if listErr != nil {
		return nil, fmt.Errorf("read the UClip task: %w. List scheduled tasks: %w", err, listErr)
	}
	if !listed {
		return nil, errNoService
	}
	return nil, fmt.Errorf("read the UClip task: %w. %s", err, repair)
}

func taskListed(name string) (bool, error) {
	out, err := schtasks("/Query", "/FO", "CSV", "/NH")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		field, _, _ := strings.Cut(strings.TrimSpace(line), ",")
		if strings.EqualFold(field, `"\`+name+`"`) {
			return true, nil
		}
	}
	return false, nil
}

func serviceRunning() (bool, error) {
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, stopEvent)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check whether UClip is running: %w", err)
	}
	windows.CloseHandle(h)
	return true, nil
}

func stopService() (bool, error) {
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, stopEvent)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("signal UClip to stop: %w", err)
	}
	err = windows.SetEvent(h)
	windows.CloseHandle(h)
	if err != nil {
		return false, fmt.Errorf("signal UClip to stop: %w", err)
	}
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		running, err := serviceRunning()
		if err != nil || !running {
			return true, err
		}
	}
	return true, fmt.Errorf("UClip is still stopping. Check %s", logPath())
}

func checkService() error {
	task, err := registeredTask()
	if err != nil {
		return err
	}
	return useTaskEnv(task)
}

var errRunningWithoutTask = errors.New("UClip is running without its login task, so sync is still active and phone settings were not changed. Run uclip stop, then uclip setup")

func useServiceEnv() (func() error, error) {
	serviceErr := checkService()
	if serviceErr != nil && !errors.Is(serviceErr, errNoService) {
		return nil, serviceErr
	}
	return func() error {
		if serviceErr == nil {
			return nil
		}
		running, err := serviceRunning()
		if err != nil {
			return err
		}
		if running {
			return errRunningWithoutTask
		}
		return serviceErr
	}, nil
}

func lockService() (func(), error) {
	runtime.LockOSThread()
	h, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(windows.UTF16PtrToString(stopEvent)+".control"))
	if h != 0 {
		switch event, waitErr := windows.WaitForSingleObject(h, 30_000); event {
		case windows.WAIT_OBJECT_0, windows.WAIT_ABANDONED:
			return func() {
				windows.ReleaseMutex(h)
				windows.CloseHandle(h)
				runtime.UnlockOSThread()
			}, nil
		case uint32(windows.WAIT_TIMEOUT):
			err = errors.New("another uclip command is still starting, stopping or restarting UClip. Try again")
		default:
			err = waitErr
		}
		windows.CloseHandle(h)
	}
	runtime.UnlockOSThread()
	return nil, fmt.Errorf("wait for other uclip commands: %w", err)
}

var errRunningElsewhere = errors.New("UClip is running in the foreground or another Windows session. Stop uclip up with Ctrl+C or run uclip stop from the desktop session")

func checkForeground(ctx context.Context, port int) error {
	running, err := serviceRunning()
	if err != nil {
		return err
	}
	if !running && daemonHealth(ctx, fmt.Sprintf("127.0.0.1:%d", port)).DeviceID != "" {
		return errRunningElsewhere
	}
	return nil
}

func mayStillStart(err error) error {
	return fmt.Errorf("%w. Its login task may still start UClip, so run uclip stop if it should stay stopped. Check %s", err, logPath())
}

const (
	maxTaskRuns   = 3
	taskRunWindow = 2 * time.Second
)

func startService(ctx context.Context, cfg *config.Config) error {
	address := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	var runErr error
	var lastRun time.Time
	runs := 0
	started := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		running, err := serviceRunning()
		if err != nil {
			return err
		}
		launched := runs > 0 && runErr == nil
		if (running || launched) && daemonHealth(ctx, address).DeviceID == cfg.DeviceID {
			return nil
		}
		if started && !running {
			return fmt.Errorf("UClip stopped while starting. Check %s", logPath())
		}
		started = running
		if !running && time.Since(lastRun) >= taskRunWindow {
			if runs == maxTaskRuns {
				break
			}
			_, runErr = schtasks("/Run", "/TN", taskName())
			lastRun = time.Now()
			runs++
		}
		select {
		case <-ctx.Done():
			if runs > 0 {
				return mayStillStart(ctx.Err())
			}
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if runErr != nil && !started {
		return runErr
	}
	return mayStillStart(errors.New("UClip did not start in time"))
}

func restartService(start bool) error {
	cfg, err := loadServiceConfig()
	if err != nil {
		return err
	}
	unlock, err := lockService()
	if err != nil {
		return err
	}
	defer unlock()
	stopped, err := stopService()
	if err != nil {
		return err
	}
	if !stopped && !start {
		return nil
	}
	return startService(context.Background(), cfg)
}

func manageService(action string) error {
	unlock, err := lockService()
	if err != nil {
		return err
	}
	defer unlock()
	if action == "stop" {
		stopped, err := stopService()
		if err != nil || stopped {
			return err
		}
		task, err := registeredTask()
		if err != nil {
			return err
		}
		if taskServiceRunning(task) {
			return errRunningElsewhere
		}
		return nil
	}
	if err := checkService(); err != nil {
		return err
	}
	cfg, err := loadServiceConfig()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if err := checkForeground(ctx, cfg.Port); err != nil {
		return err
	}
	return startService(ctx, cfg)
}

func setupFlags() []cli.Flag { return phoneSetupFlags() }

func addPlatformCommands(cmd *cli.Command) {
	up := cmd.Command("up")
	up.Flags = append(up.Flags,
		&cli.BoolFlag{Name: "service", Hidden: true},
		&cli.StringSliceFlag{Name: "task-env", Hidden: true},
	)
	up.Before = serviceMode
	addPhoneCommands(cmd)
}

func openServiceLog(path string) (*os.File, error) {
	os.Rename(path, strings.TrimSuffix(path, ".log")+".old.log")
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
}

func serviceMode(ctx context.Context, c *cli.Command) (context.Context, error) {
	if encoded := c.StringSlice("task-env"); len(encoded) > 0 {
		if err := applyTaskEnv(encoded); err != nil {
			return ctx, err
		}
		if !c.IsSet("config") {
			if err := c.Set("config", config.DefaultPath()); err != nil {
				return ctx, err
			}
		}
	}
	if !c.Bool("service") {
		return ctx, nil
	}
	h, err := windows.CreateEvent(nil, 0, 0, stopEvent)
	if h == 0 {
		return ctx, fmt.Errorf("create stop event: %w", err)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		windows.CloseHandle(h)
		return ctx, errors.New("UClip is already running")
	}
	path := logPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return ctx, err
	}
	f, err := openServiceLog(path)
	if err != nil {
		return ctx, err
	}
	os.Stdout, os.Stderr = f, f
	log.SetOutput(f)
	debug.SetCrashOutput(f, debug.CrashOptions{})

	ctx, cancel := context.WithCancel(ctx)
	go func() {
		windows.WaitForSingleObject(h, windows.INFINITE)
		cancel()
	}()
	return ctx, nil
}

func runSetup(ctx context.Context, c *cli.Command) error {
	useIPhone, useAndroid := c.Bool("iphone"), c.Bool("android")
	wifi, reuse := c.Bool("wifi"), c.Bool("reuse")
	hasPhone := useIPhone || useAndroid
	if c.NArg() != 0 || (useIPhone && useAndroid) || (!hasPhone && (wifi || reuse)) {
		return fmt.Errorf("usage: uclip setup [--iphone | --android] [--wifi] [--reuse]")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	backend, err := openClipboard(clipboard.Options{})
	if err != nil {
		return err
	}
	backend.Close()
	cfg, err := loadServiceConfig()
	if err != nil {
		return err
	}
	if useIPhone && reuse {
		if _, err := savedPhone(); err != nil {
			return err
		}
	}
	if err := checkForeground(ctx, cfg.Port); err != nil {
		return err
	}
	if useIPhone {
		if err := setupIPhone(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	if useAndroid {
		if err := setupAndroid(ctx, wifi, reuse); err != nil {
			return err
		}
	}
	env, err := setupEnv(setupTask, useAndroid && !reuse)
	if err != nil {
		return err
	}
	account, err := user.Current()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "uclip-task-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "task.xml")
	if err := os.WriteFile(path, utf16File(taskXML(bin, account.Uid, env)), 0600); err != nil {
		return err
	}
	if err := replaceService(ctx, cfg, path); err != nil {
		return err
	}
	warnSharedPairing()
	logs := `Logs    Get-Content -Wait "` + logPath() + `"`
	if !hasPhone {
		setupComplete("Desktop sync starts automatically at login.", "Status  "+statusCommand(cfg.Port), logs)
		return nil
	}
	return phoneSetupComplete(cfg, useIPhone, useAndroid, wifi, reuse, logs)
}

func replaceService(ctx context.Context, cfg *config.Config, task string) error {
	unlock, err := lockService()
	if err != nil {
		return err
	}
	defer unlock()
	stopped, err := stopService()
	if err != nil {
		return err
	}
	if _, err := schtasks("/Create", "/TN", taskName(), "/XML", task, "/F"); err != nil {
		if stopped {
			return fmt.Errorf("UClip stopped but the login task could not be updated. Run uclip start to resume the previous setup: %w", err)
		}
		return err
	}
	if err := startService(ctx, cfg); err != nil {
		return fmt.Errorf("the login task was updated but startup failed. Run uclip setup again from the intended profile: %w", err)
	}
	return nil
}

func utf16File(text string) []byte {
	units := utf16.Encode([]rune("\ufeff" + text))
	data := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(data[2*i:], u)
	}
	return data
}

func restartUpgradedServices(bin string) error {
	running, err := serviceRunning()
	if err != nil {
		return err
	}
	if !running {
		task, err := queryTask(taskName())
		if err == nil && bytes.Contains(task, []byte(installID(bin))) && taskServiceRunning(task) {
			return errors.New("The previous version is running in the foreground or another Windows session. Press Ctrl+C and rerun uclip up, or run uclip stop and uclip start from the desktop session")
		}
		return nil
	}
	task, err := registeredTask()
	if errors.Is(err, errNoService) {
		return errors.New("UClip is running without its login task. Run uclip setup to restart it")
	}
	if err != nil {
		return err
	}
	if !bytes.Contains(task, []byte(installID(bin))) {
		return nil
	}
	if err := useTaskEnv(task); err != nil {
		return err
	}
	cfg, err := loadServiceConfig()
	if err != nil {
		return err
	}
	unlock, err := lockService()
	if err != nil {
		return err
	}
	defer unlock()
	if running, err := serviceRunning(); err != nil || !running {
		return err
	}
	current, err := registeredTask()
	if err != nil {
		return err
	}
	if !bytes.Equal(task, current) {
		return nil
	}
	stopped, err := stopService()
	if err != nil || !stopped {
		return err
	}
	return startService(context.Background(), cfg)
}

func queryTask(name string) ([]byte, error) {
	cmd := exec.Command("schtasks", "/Query", "/TN", name, "/XML")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if stderr := strings.TrimSpace(string(exit.Stderr)); stderr != "" {
			return nil, errors.New(stderr)
		}
	}
	return out, err
}
