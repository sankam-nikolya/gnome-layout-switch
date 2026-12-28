//go:generate env CGO_ENABLED=0 go build -o ./gnome-layout-switch -ldflags "-s -w"

// Package main implements gnome-layout-switch, a lightweight daemon that switches
// GNOME keyboard layout on a configurable key combination (default: Ctrl+Shift).
// It works on both X11 and Wayland (GNOME 45–51+, including Ubuntu 26) via a
// bundled GNOME Shell Extension that exports D-Bus Next() / Previous() / GetCurrent().
//
// On Wayland, it reads directly from /dev/input/eventX devices (requires user to be
// in the 'input' group). On X11, it uses xinput test-xi2.
//
// The daemon can be run manually or installed as a systemd user service for automatic
// startup on graphical login.
//
// Configuration is stored in ~/.config/gnome-layout-switch/config.json and can
// be managed via CLI flags or the -save-config flag.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// appVersion is a var, not a const, so the build can set it with
// -ldflags "-X main.appVersion=...".
var appVersion = "1.5.0"

const (
	appName = "gnome-layout-switch"

	// Own extension D-Bus names.
	extDest       = "org.gnome.Shell"
	extObjectPath = "/org/gnome/Shell/Extensions/GnomeLayoutSwitch"
	extIface      = "org.gnome.Shell.Extensions.GnomeLayoutSwitch"
	extUUID       = "gnome-layout-switch@gnome-layout-switch"

	// X11 keycodes (xinput test-xi2 / xev).
	x11Key1Default = "37,105" // Left/Right Ctrl
	x11Key2Default = "50,62"  // Left/Right Shift

	// Linux EV_KEY codes (input-event-codes.h) — required for /dev/input/eventX (Wayland).
	linuxKey1Default = "29,97" // KEY_LEFTCTRL, KEY_RIGHTCTRL
	linuxKey2Default = "42,54" // KEY_LEFTSHIFT, KEY_RIGHTSHIFT

	// commandTimeout limits gdbus and gnome-extensions calls: the event loop
	// waits for them, and gdbus alone would wait 25 s for a hung GNOME Shell.
	commandTimeout = 2 * time.Second
)

// EventData represents a parsed xinput event from xinput test-xi2.
// Type is the event type (e.g., "RawKeyPress", "RawKeyRelease").
// Detail is the keycode as uint16.
type EventData struct {
	Type   string
	Detail uint16
}

// Config holds the application configuration.
// Key1 and Key2 are comma-separated keycodes for the trigger combination.
// Input is the /dev/input/eventX path; empty on Wayland means all keyboards.
// Debug enables verbose logging.
// Device is an optional name filter for auto-detection.
type Config struct {
	Key1   string `json:"key1"`  // comma-separated keycodes
	Key2   string `json:"key2"`  // comma-separated keycodes
	Input  string `json:"input"` // /dev/input/eventX; empty = all keyboards
	Debug  bool   `json:"debug"`
	Device string `json:"device"` // optional friendly name filter for auto-detect
}

var (
	cfg     Config
	key1Set = make(map[uint16]struct{})
	key2Set = make(map[uint16]struct{})

	key1Pressed = false
	key2Pressed = false
	canSwitch   = false

	extensionMissing = false
)

// defaultConfigPath returns the default configuration file path.
// Uses XDG_CONFIG_HOME if set, otherwise ~/.config/gnome-layout-switch/config.json.
func defaultConfigPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, appName, "config.json")
	}

	home, _ := os.UserHomeDir()

	return filepath.Join(home, ".config", appName, "config.json")
}

// loadConfig reads and parses the JSON configuration file at path.
// Populates the global cfg variable. Returns error if file does not exist or JSON is invalid.
func loadConfig(path string) error {
	data, err := os.ReadFile(path) //nolint:gosec // the user chooses the config path
	if err != nil {
		return err
	}

	return json.Unmarshal(data, &cfg)
}

// saveConfig writes the current configuration to path as indented JSON.
// Creates parent directories if needed (0750). File permissions 0600.
func saveConfig(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0o600)
}

// logKey logs a key event in debug mode. Only the configured keys are logged:
// the log goes to the journal, which must not collect typed passwords.
func logKey(code uint16, down bool) {
	if !cfg.Debug {
		return
	}

	_, isKey1 := key1Set[code]
	_, isKey2 := key2Set[code]

	if !isKey1 && !isKey2 {
		return
	}

	state := "up"
	if down {
		state = "down"
	}

	log.Printf("Key %d %s", code, state)
}

// isWayland detects if the current session is Wayland.
// Checks XDG_SESSION_TYPE first, then falls back to WAYLAND_DISPLAY env var.
func isWayland() bool {
	if t := os.Getenv("XDG_SESSION_TYPE"); t != "" {
		return strings.EqualFold(t, "wayland")
	}

	return os.Getenv("WAYLAND_DISPLAY") != ""
}

// switchLayout switches the GNOME keyboard layout via the bundled Shell extension.
// Logs an error with installation hints if the D-Bus call fails.
func switchLayout() {
	if cfg.Debug {
		log.Println(">>> Switching layout")
	}

	if tryExtensionNext() {
		extensionMissing = false
		return
	}

	// Log the hint once per outage: the greeter service keeps running after
	// login, when there is no greeter Shell to answer.
	if extensionMissing {
		return
	}

	extensionMissing = true

	log.Println("Unable to switch layout: extension not available." +
		"\nInstall and enable the bundled extension:" +
		"\n  gnome-extensions enable " + extUUID +
		"\n  (or re-run ./install.sh)" +
		"\nOn Wayland, log out and back in after enabling the extension.")
}

// tryExtensionNext calls the own extension's Next() method via D-Bus.
// Returns true if the call succeeded (layout was switched).
func tryExtensionNext() bool {
	out, err := callExtension("Next")
	if err != nil {
		if cfg.Debug {
			log.Printf("Own extension Next() failed: %v", err)
		}

		return false
	}

	if cfg.Debug {
		log.Printf("Own extension Next() OK: %s", strings.TrimSpace(string(out)))
	}

	return true
}

// callExtension calls one method of the bundled extension's D-Bus interface
// through gdbus and returns the combined output.
func callExtension(method string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "gdbus", "call", "--session", //nolint:gosec // arguments are constants
		"--dest", extDest,
		"--object-path", extObjectPath,
		"--method", extIface+"."+method)

	if cfg.Debug {
		log.Printf("Trying: %s", strings.Join(cmd.Args, " "))
	}

	return cmd.CombinedOutput()
}

// checkExtension reports whether the own GNOME Shell extension is available
// and prints diagnostic information. Used by -check flag and at startup.
//
// The D-Bus call is the real test. The state that gnome-extensions info
// prints is only diagnostics: it is ENABLED on GNOME 42–45, ACTIVE on 46+.
func checkExtension() (ok bool, detail string) {
	out, err := callExtension("GetCurrent")
	if err == nil {
		return true, fmt.Sprintf("extension OK (GetCurrent → %s)", strings.TrimSpace(string(out)))
	}

	dbusErr := fmt.Sprintf("%v: %s", err, strings.TrimSpace(string(out)))

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()

	info, infoErr := exec.CommandContext(ctx, "gnome-extensions", "info", extUUID).CombinedOutput()
	if infoErr != nil {
		return false, fmt.Sprintf("extension %s is not installed or the session bus is not available (gnome-extensions info failed: %v)\nD-Bus call failed: %s", extUUID, infoErr, dbusErr)
	}

	return false, fmt.Sprintf("extension %s does not answer on D-Bus: %s\n%s\n"+
		"Run: gnome-extensions enable %s; on Wayland, log out and back in after enabling.",
		extUUID, dbusErr, strings.TrimSpace(string(info)), extUUID)
}

// handleKey tracks the press state of the two configured keys and calls
// switchLayout() when the chord is released. Any other key pressed during
// the chord cancels the switch, so Ctrl+Shift+<key> shortcuts still work.
// Both backends (xinput on X11, /dev/input on Wayland) feed this function.
func handleKey(code uint16, down bool) {
	logKey(code, down)

	_, isKey1 := key1Set[code]
	_, isKey2 := key2Set[code]

	if down {
		switch {
		case isKey1:
			key1Pressed = true
			canSwitch = key2Pressed
		case isKey2:
			key2Pressed = true
			canSwitch = key1Pressed
		default:
			canSwitch = false
		}

		return
	}

	doSwitch := false

	if isKey1 {
		doSwitch = key2Pressed
		key1Pressed = false
	}

	if isKey2 {
		doSwitch = doSwitch || key1Pressed
		key2Pressed = false
	}

	if canSwitch && doSwitch {
		// One switch per chord, also when both Shift keys are released in turn.
		canSwitch = false

		onSwitch()
	}
}

// onSwitch is called when the chord fires. Tests replace it.
var onSwitch = switchLayout

// processEvent handles xinput events for the X11 mode.
func processEvent(event *EventData) {
	switch event.Type {
	case "RawKeyPress":
		handleKey(event.Detail, true)
	case "RawKeyRelease":
		handleKey(event.Detail, false)
	}
}

const (
	EvTypeKey      = 1
	EvValueKeyDown = 1
	EvValueKeyUp   = 0

	// inputEventSize is sizeof(struct input_event) on 64-bit Linux.
	inputEventSize = 24
)

// InputEvent represents a raw Linux input event from /dev/input/eventX.
// Matches the struct layout of struct input_event from linux/input.h (24 bytes on 64-bit).
// Layout on Ubuntu's standard 64-bit x86_64/aarch64 ABI:
// timeval (sec int64 + usec int64) + type (uint16) + code (uint16) + value (int32) = 24 bytes.
// Using uint32 for Usec incorrectly made the record 20 bytes and desynchronized
// every subsequent event on 64-bit systems.
type InputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

// deviceEvent is one message from a device reader. A non-nil err means that
// the device is gone and its reader has stopped.
type deviceEvent struct {
	path  string
	event InputEvent
	err   error
}

// directEvent reads key events from every device that findPaths returns and
// follows hotplug: findPaths is called again when /dev/input changes.
// Waits when there is no keyboard yet; exits fatally when keyboards exist but
// none can be opened for lack of permission.
func directEvent(findPaths func() []string) {
	exitOnSignal(nil)

	events := make(chan deviceEvent, 64)
	changes := make(chan struct{}, 1)
	opened := make(map[string]struct{})

	// Watch before the first scan, so no device is missed in between.
	if err := watchInputDir("/dev/input", changes); err != nil {
		log.Printf("Hotplug detection is off: %v", err)
	}

	if err := openDevices(findPaths(), opened, events); err != nil {
		if errors.Is(err, fs.ErrPermission) && len(opened) == 0 {
			log.Fatalf("Cannot open a keyboard device: %v\n"+
				"Add user to 'input' group:\n"+
				"  sudo usermod -aG input $USER\n"+
				"Then log out and back in.", err)
		}

		log.Printf("Cannot open input device: %v", err)
	}

	if len(opened) == 0 {
		log.Println("No keyboard device found. Waiting for one to be connected.")
	}

	// udev creates the node first and sets its permissions later, so the
	// rescan runs once /dev/input has been quiet for a moment.
	rescan := time.NewTimer(0)
	rescan.Stop()

	for {
		select {
		case ev := <-events:
			if ev.err != nil {
				log.Printf("Input device closed: %s: %v", ev.path, ev.err)
				delete(opened, ev.path)
				// The release events of keys held on it never arrive.
				resetChord()
				rescan.Reset(rescanDelay)

				continue
			}

			processDirectEvent(ev.event)
		case <-changes:
			rescan.Reset(rescanDelay)
		case <-rescan.C:
			if err := openDevices(findPaths(), opened, events); err != nil {
				log.Printf("Cannot open input device: %v", err)
			}
		}
	}
}

const rescanDelay = 500 * time.Millisecond

// openDevices starts a reader for each path that is not in opened yet and
// returns the errors of the paths that could not be opened.
func openDevices(paths []string, opened map[string]struct{}, events chan<- deviceEvent) error {
	var errs []error

	for _, path := range paths {
		if _, ok := opened[path]; ok {
			continue
		}

		file, err := os.Open(path) //nolint:gosec // an input device found in /proc or set by the user
		if err != nil {
			errs = append(errs, err)
			continue
		}

		opened[path] = struct{}{}

		log.Printf("Using input device: %s", path)

		go readDevice(path, file, events)
	}

	return errors.Join(errs...)
}

// readDevice sends the key events of one device until a read fails.
func readDevice(path string, r io.ReadCloser, events chan<- deviceEvent) {
	defer func() { _ = r.Close() }()

	// One read() returns as many whole events as fit in the buffer; a single
	// key press produces three (EV_MSC, EV_KEY, EV_SYN).
	buf := make([]byte, inputEventSize*64)

	for {
		n, err := r.Read(buf)

		for off := 0; off+inputEventSize <= n; off += inputEventSize {
			if event := decodeInputEvent(buf[off : off+inputEventSize]); event.Type == EvTypeKey {
				events <- deviceEvent{path: path, event: event}
			}
		}

		if err != nil {
			events <- deviceEvent{path: path, err: err}
			return
		}
	}
}

// watchInputDir signals changes when a device node appears in dir or its
// permissions change. Signals are merged while one is pending.
func watchInputDir(dir string, changes chan<- struct{}) error {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("inotify: %w", err)
	}

	// The descriptor is non-blocking, so reads wait in the Go poller.
	watch := os.NewFile(uintptr(fd), "inotify")

	if _, err := syscall.InotifyAddWatch(fd, dir, syscall.IN_CREATE|syscall.IN_ATTRIB); err != nil {
		_ = watch.Close()
		return fmt.Errorf("watch %s: %w", dir, err)
	}

	go func() {
		defer func() { _ = watch.Close() }()

		buf := make([]byte, 4096)

		for {
			if _, err := watch.Read(buf); err != nil {
				log.Printf("Hotplug detection stopped: %v", err)
				return
			}

			select {
			case changes <- struct{}{}:
			default:
			}
		}
	}()

	return nil
}

// resetChord forgets all held keys.
func resetChord() {
	key1Pressed, key2Pressed, canSwitch = false, false, false
}

// exitOnSignal exits cleanly on SIGINT or SIGTERM, after cleanup if not nil.
func exitOnSignal(cleanup func()) {
	sigCh := make(chan os.Signal, 1)

	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		log.Println("Shutting down...")

		if cleanup != nil {
			cleanup()
		}

		os.Exit(0)
	}()
}

// decodeInputEvent decodes one little-endian struct input_event (24 bytes).
func decodeInputEvent(b []byte) InputEvent {
	return InputEvent{
		Sec:   int64(binary.LittleEndian.Uint64(b[0:8])),  //nolint:gosec // same bits, signed in the kernel struct
		Usec:  int64(binary.LittleEndian.Uint64(b[8:16])), //nolint:gosec // same bits, signed in the kernel struct
		Type:  binary.LittleEndian.Uint16(b[16:18]),
		Code:  binary.LittleEndian.Uint16(b[18:20]),
		Value: int32(binary.LittleEndian.Uint32(b[20:24])), //nolint:gosec // same bits, signed in the kernel struct
	}
}

// processDirectEvent handles raw Linux input events for the Wayland mode.
// Only EV_KEY press and release are used; autorepeat (value 2) is ignored.
func processDirectEvent(event InputEvent) {
	if event.Type != EvTypeKey || (event.Value != EvValueKeyDown && event.Value != EvValueKeyUp) {
		return
	}

	handleKey(event.Code, event.Value == EvValueKeyDown)
}

// parseXInputDetail parses "detail: 37" and returns the keycode.
// Text after the digits is ignored.
func parseXInputDetail(s string) (uint16, bool) {
	rest, ok := strings.CutPrefix(s, "detail:")
	if !ok {
		return 0, false
	}

	rest = strings.TrimLeft(rest, " \t")

	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}

	n, err := strconv.ParseUint(rest[:end], 10, 16)
	if err != nil {
		return 0, false
	}

	return uint16(n), true
}

// rawKeyType returns the event type for "RawKeyPress" or "RawKeyRelease",
// and "" for any other name.
func rawKeyType(name string) string {
	switch name {
	case "RawKeyPress", "RawKeyRelease":
		return name
	}

	return ""
}

var (
	xinputEventPrefix  = []byte("EVENT")
	xinputDetailPrefix = []byte("detail:")
	xinputRawKey       = []byte("RawKey")
)

// parseXInputEvents parses both standard multi-line XI2 events and the
// compact one-line form used by some xinput versions/wrappers:
//
//	EVENT type 13 (RawKeyPress)      EVENT RawKeyPress detail: 37
//	    detail: 37
//
// xinput test-xi2 --root also prints every mouse movement, so most lines
// are skipped by a prefix check without allocating.
func parseXInputEvents(r io.Reader, handle func(*EventData)) {
	scanner := bufio.NewScanner(r)
	currentType := ""

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())

		if bytes.HasPrefix(line, xinputEventPrefix) {
			currentType = parseXInputHeader(line, handle)
			continue
		}

		if currentType != "" && bytes.HasPrefix(line, xinputDetailPrefix) {
			if code, ok := parseXInputDetail(string(line)); ok {
				handle(&EventData{Type: currentType, Detail: code})
			}

			currentType = ""
		}
	}
}

// parseXInputHeader handles one EVENT line. A compact line is a whole event and
// goes to handle; for a header line of a key event the event type is returned,
// because the detail line follows.
func parseXInputHeader(line []byte, handle func(*EventData)) string {
	if !bytes.Contains(line, xinputRawKey) {
		return ""
	}

	fields := strings.Fields(string(line[len(xinputEventPrefix):]))
	if len(fields) == 0 || line[len(xinputEventPrefix)] > ' ' {
		return ""
	}

	// Compact form: EVENT RawKeyPress detail: 37
	if t := rawKeyType(fields[0]); t != "" {
		if code, ok := parseXInputDetail(strings.Join(fields[1:], " ")); ok {
			handle(&EventData{Type: t, Detail: code})
		}

		return ""
	}

	// Header form: EVENT type 13 (RawKeyPress)
	if len(fields) >= 3 && fields[0] == "type" {
		name, _, _ := strings.Cut(strings.TrimPrefix(fields[2], "("), ")")
		return rawKeyType(name)
	}

	return ""
}

// xinputMode runs the X11 event loop using xinput test-xi2 --root.
// Parses xinput output and delegates events to processEvent.
// Sets up signal handling for clean shutdown.
func xinputMode() {
	cmd := exec.CommandContext(context.Background(), "xinput", "test-xi2", "--root")
	cmd.Stderr = os.Stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Fatalf("Unable to run xinput: %v", err)
	}

	if err := cmd.Start(); err != nil {
		log.Fatalf("Unable to run xinput: %v (check that xinput is installed and DISPLAY/XAUTHORITY are available)", err)
	}

	exitOnSignal(func() { _ = cmd.Process.Kill() })

	// Read until xinput closes stdout, then collect its exit status.
	parseXInputEvents(stdout, processEvent)

	if err := cmd.Wait(); err != nil {
		log.Fatalf("Unable to run xinput: %v (check that xinput is installed and DISPLAY/XAUTHORITY are available)", err)
	}

	// Exit with an error, so systemd restarts the daemon.
	log.Fatal("xinput exited unexpectedly")
}

// inputDevice describes one block of /proc/bus/input/devices.
type inputDevice struct {
	name     string   // N: Name=...
	handlers string   // H: Handlers=...
	keys     []uint64 // B: KEY= bitmap, lowest key codes first
}

// hasAnyKey reports whether the device can send at least one key of set.
func (d inputDevice) hasAnyKey(set map[uint16]struct{}) bool {
	for code := range set {
		word, bit := int(code)/64, code%64
		if word < len(d.keys) && d.keys[word]&(1<<bit) != 0 {
			return true
		}
	}

	return false
}

// parseKeyBitmap parses the value of a "B: KEY=" line: 64-bit hex words,
// highest key codes first. Returns nil if a word is invalid.
func parseKeyBitmap(s string) []uint64 {
	fields := strings.Fields(s)
	words := make([]uint64, len(fields))

	for i, f := range fields {
		v, err := strconv.ParseUint(f, 16, 64)
		if err != nil {
			return nil
		}

		words[len(fields)-1-i] = v
	}

	return words
}

// parseInputDevices parses /proc/bus/input/devices blocks into inputDevice values.
func parseInputDevices(r io.Reader) []inputDevice {
	var devices []inputDevice

	scanner := bufio.NewScanner(r)

	var cur inputDevice

	flush := func() {
		if cur.name != "" {
			devices = append(devices, cur)
		}

		cur = inputDevice{}
	}

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "N: Name="):
			cur.name = strings.Trim(strings.TrimPrefix(line, "N: Name="), `"`)
		case strings.HasPrefix(line, "H: Handlers="):
			cur.handlers = strings.TrimPrefix(line, "H: Handlers=")
		case strings.HasPrefix(line, "B: KEY="):
			cur.keys = parseKeyBitmap(strings.TrimPrefix(line, "B: KEY="))
		}
	}

	flush()

	return devices
}

// findKeyboardEvents returns the /dev/input/eventX paths of all keyboards
// listed in /proc/bus/input/devices.
// Optional nameFilter (case-insensitive) restricts them by name.
func findKeyboardEvents(nameFilter string) []string {
	f, err := os.Open("/proc/bus/input/devices")
	if err != nil {
		log.Printf("Cannot list input devices: %v", err)
		return nil
	}
	defer func() { _ = f.Close() }()

	return selectKeyboardDevices(parseInputDevices(f), nameFilter)
}

// selectKeyboardDevices returns the paths of the devices that can send both
// keys of the chord. This leaves out mice, buttons, lid switches and audio
// jacks without guessing by device name.
func selectKeyboardDevices(devices []inputDevice, nameFilter string) []string {
	lowerFilter := strings.ToLower(nameFilter)

	var paths []string

	for _, d := range devices {
		if !strings.Contains(strings.ToLower(d.name), lowerFilter) ||
			!d.hasAnyKey(key1Set) || !d.hasAnyKey(key2Set) {
			continue
		}

		for part := range strings.FieldsSeq(d.handlers) {
			if strings.HasPrefix(part, "event") {
				paths = append(paths, "/dev/input/"+part)
				break
			}
		}
	}

	return paths
}

// systemdQuote makes s safe as one ExecStart= argument: % and $ are doubled
// so systemd does not expand them, and an argument with whitespace, quotes
// or backslashes is put in double quotes (for example --device "AT Translated").
func systemdQuote(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	s = strings.ReplaceAll(s, "$", "$$")

	if !strings.ContainsAny(s, " \t\n\"'\\;") {
		return s
	}

	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)

	return `"` + s + `"`
}

// serviceArgs builds the ExecStart command line from cfg.
func serviceArgs(exe string, wayland bool) []string {
	args := []string{exe}

	if cfg.Input != "" {
		args = append(args, "--input", cfg.Input)
	} else if wayland {
		// Wayland needs /dev/input; X11 must not force --auto-input
		// (that path requires the input group and fails with permission denied).
		args = append(args, "--auto-input")
	}

	if cfg.Device != "" {
		args = append(args, "--device", cfg.Device)
	}

	if cfg.Key1 != x11Key1Default && cfg.Key1 != linuxKey1Default {
		args = append(args, "--key1", cfg.Key1)
	}

	if cfg.Key2 != x11Key2Default && cfg.Key2 != linuxKey2Default {
		args = append(args, "--key2", cfg.Key2)
	}

	if cfg.Debug {
		args = append(args, "--debug")
	}

	return args
}

// installService creates a systemd user service unit file.
// Uses the current binary path and configuration to build ExecStart.
// Writes to ~/.config/systemd/user/gnome-layout-switch.service.
// Prints instructions for enabling and starting the service.
//
// On Wayland (or when an explicit --input is set) the unit includes
// --auto-input / --input so the daemon reads /dev/input/event*.
// On X11 the unit starts the binary with no input flags so it uses
// xinput test-xi2 and does not require membership in the input group.
func installService() {
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}

	exe, _ = filepath.Abs(exe)

	home, _ := os.UserHomeDir()

	unitDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o750); err != nil {
		log.Fatal(err)
	}

	unitPath := filepath.Join(unitDir, appName+".service")

	wayland := isWayland()
	args := serviceArgs(exe, wayland)

	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = systemdQuote(a)
	}

	execStart := strings.Join(quoted, " ")

	unit := fmt.Sprintf(`[Unit]
Description=GNOME Keyboard Layout Switcher (Ctrl+Shift)
Documentation=https://github.com/sankam-nikolya/gnome-layout-switch
After=graphical-session.target
PartOf=graphical-session.target
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
ExecStart=%s
Restart=on-failure
RestartSec=3
NoNewPrivileges=yes

[Install]
WantedBy=graphical-session.target
`, execStart)

	if err := os.WriteFile(unitPath, []byte(unit), 0o600); err != nil {
		log.Fatal(err)
	}

	fmt.Printf("Service unit written to:\n  %s\n\n", unitPath)
	fmt.Printf("Session detected: %s\n", map[bool]string{true: "Wayland", false: "X11"}[wayland])
	fmt.Printf("ExecStart: %s\n\n", execStart)
	fmt.Println("Enable and start it with:")
	fmt.Println("  systemctl --user daemon-reload")
	fmt.Println("  systemctl --user enable --now " + appName + ".service")
	fmt.Println()
	fmt.Println("Check status:")
	fmt.Println("  systemctl --user status " + appName + ".service")

	if wayland {
		fmt.Println()
		fmt.Println("Important on Wayland:")
		fmt.Println("  sudo usermod -aG input $USER")
		fmt.Println("  (then log out and back in)")
	}
}

// parseKeySet parses comma-separated keycodes such as "37,105".
// Empty entries are skipped; an invalid entry or an empty set is an error.
func parseKeySet(s string) (map[uint16]struct{}, error) {
	set := make(map[uint16]struct{})

	for k := range strings.SplitSeq(s, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}

		code, err := strconv.ParseUint(k, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid key code %q: want a number from 0 to 65535", k)
		}

		set[uint16(code)] = struct{}{}
	}

	if len(set) == 0 {
		return nil, errors.New("no key codes")
	}

	return set, nil
}

// setKeys fills key1Set and key2Set from cfg. An empty value means the default.
// Direct /dev/input reading uses Linux EV_KEY codes instead of X11 keycodes,
// so there the X11 defaults are replaced with the Linux ones.
func setKeys(direct bool) error {
	if cfg.Key1 == "" {
		cfg.Key1 = x11Key1Default
	}

	if cfg.Key2 == "" {
		cfg.Key2 = x11Key2Default
	}

	if direct && cfg.Key1 == x11Key1Default {
		cfg.Key1 = linuxKey1Default
	}

	if direct && cfg.Key2 == x11Key2Default {
		cfg.Key2 = linuxKey2Default
	}

	var err error

	if key1Set, err = parseKeySet(cfg.Key1); err != nil {
		return fmt.Errorf("key1: %w", err)
	}

	if key2Set, err = parseKeySet(cfg.Key2); err != nil {
		return fmt.Errorf("key2: %w", err)
	}

	return nil
}

func printVersion() {
	fmt.Printf("%s %s\n", appName, appVersion)
}

func printHelp() {
	fmt.Printf(`%s %s — GNOME keyboard layout switcher (Ctrl+Shift)

USAGE:
  %s [OPTIONS]

DESCRIPTION:
  Listens for a key combination (default: Ctrl + Shift) and switches
  the GNOME input source via a bundled GNOME Shell extension.
  Works on X11 and Wayland (Ubuntu 26 / GNOME 45–51).

OPTIONS:
  -h, -help              Show help and exit
  -version               Show version and exit
  -check                 Check extension availability and exit

  -key1 string           First key codes, comma-separated
                         X11 default: "37,105" (Ctrl); Wayland: "29,97"
  -key2 string           Second key codes, comma-separated
                         X11 default: "50,62" (Shift); Wayland: "42,54"
  -input string          Path to /dev/input/eventX
                         (default on Wayland: all keyboards)
  -auto-input            Read all keyboards from /dev/input, also on X11
  -device string         Name filter for -auto-input
                         (e.g. "AT Translated", "Logitech")
  -debug                 Enable verbose logging (only the configured
                         keys are logged)

  -config string         Path to config.json
                         (default: ~/.config/%s/config.json)
  -save-config           Save current flags to config file and exit
  -install-service       Install systemd user service and exit

EXAMPLES:
  # X11 (uses xinput)
  %s

  # Wayland — auto-detect keyboard
  %s -auto-input

  # Wayland — explicit device
  %s -input /dev/input/event3

  # Check extension status
  %s -check

  # Custom keys (Ctrl+Alt) + save config
  %s -key1 37,105 -key2 64,108 -save-config   # X11 codes
  %s -key1 29,97 -key2 56,100 -save-config    # Wayland codes

  # Install as user service
  %s -install-service
  systemctl --user enable --now %s.service

WAYLAND NOTES:
  sudo usermod -aG input $USER   # then log out / log in

  Find devices:
    cat /proc/bus/input/devices | grep -A 10 -i keyboard
    libinput list-devices

EXTENSION (required for layout switching):
  Bundled: gnome-layout-switch@gnome-layout-switch
  Enable:  gnome-extensions enable %s
  (install.sh installs and enables it automatically)

`, appName, appVersion, appName, appName,
		appName, appName, appName, appName, appName, appName, appName, appName, extUUID)
}

// options holds the command-line flags.
type options struct {
	showVersion bool
	check       bool
	saveConfig  bool
	install     bool
	autoInput   bool
	debug       bool
	configPath  string
	device      string
	key1        string
	key2        string
	input       string
}

func parseFlags() options {
	var o options

	flag.Usage = printHelp

	flag.BoolVar(&o.showVersion, "version", false, "Show version")
	flag.BoolVar(&o.check, "check", false, "Check extension availability and exit")
	flag.StringVar(&o.configPath, "config", "", "Path to config.json (default: ~/.config/"+appName+"/config.json)")
	flag.BoolVar(&o.saveConfig, "save-config", false, "Save current flags to config file and exit")
	flag.BoolVar(&o.install, "install-service", false, "Install systemd user service and exit")
	flag.BoolVar(&o.autoInput, "auto-input", false, "Read all keyboards from /dev/input (default on Wayland)")
	flag.StringVar(&o.device, "device", "", "Name filter for --auto-input (e.g. 'AT Translated')")
	flag.StringVar(&o.key1, "key1", "", "First key codes, comma-separated (default: 37,105 [Ctrl])")
	flag.StringVar(&o.key2, "key2", "", "Second key codes, comma-separated (default: 50,62 [Shift])")
	flag.StringVar(&o.input, "input", "", "Direct input device (/dev/input/eventX); default on Wayland: all keyboards")
	flag.BoolVar(&o.debug, "debug", false, "Enable debug logging")
	flag.Parse()

	return o
}

// configure fills cfg from the defaults, the config file and the flags, in
// that order, and returns the config file path.
func configure(o options) (string, error) {
	cfg = Config{Key1: x11Key1Default, Key2: x11Key2Default}

	path := o.configPath
	if path == "" {
		path = defaultConfigPath()
	}

	// Only a missing file is fine, and only if the user did not ask for it.
	err := loadConfig(path)
	if err != nil && (!errors.Is(err, fs.ErrNotExist) || (o.configPath != "" && !o.saveConfig)) {
		return "", fmt.Errorf("cannot load config %s: %w", path, err)
	}

	cfg.Key1 = cmp.Or(o.key1, cfg.Key1)
	cfg.Key2 = cmp.Or(o.key2, cfg.Key2)
	cfg.Input = cmp.Or(o.input, cfg.Input)
	cfg.Device = cmp.Or(o.device, cfg.Device)
	cfg.Debug = cfg.Debug || o.debug

	if err == nil && cfg.Debug {
		log.Printf("Loaded config from %s", path)
	}

	return path, nil
}

// runDaemon listens for the chord until the process is stopped.
func runDaemon(autoInput bool) {
	wayland := isWayland()
	direct := cfg.Input != "" || wayland || autoInput

	if err := setKeys(direct); err != nil {
		log.Fatal(err)
	}

	if cfg.Debug {
		session := "X11"
		if wayland {
			session = "Wayland"
		}

		log.Printf("Session: %s", session)
		log.Printf("Key1=%s  Key2=%s  Input=%s", cfg.Key1, cfg.Key2, cfg.Input)
	}

	// The daemon starts anyway: the extension may be enabled later.
	if ok, detail := checkExtension(); !ok {
		log.Printf("WARNING: primary layout backend unavailable: %s", detail)
	} else if cfg.Debug {
		log.Printf("Backend: %s", detail)
	}

	if !direct {
		xinputMode()
		return
	}

	directEvent(func() []string {
		if cfg.Input != "" {
			return []string{cfg.Input}
		}

		return findKeyboardEvents(cfg.Device)
	})
}

func main() {
	opts := parseFlags()

	if opts.showVersion {
		printVersion()
		return
	}

	if opts.check {
		ok, detail := checkExtension()
		if !ok {
			fmt.Printf("FAIL: %s\n", detail)
			os.Exit(1)
		}

		fmt.Printf("PASS: %s\n", detail)

		return
	}

	path, err := configure(opts)
	if err != nil {
		log.Fatal(err)
	}

	if !opts.saveConfig && !opts.install {
		runDaemon(opts.autoInput)
		return
	}

	if err := setKeys(false); err != nil {
		log.Fatal(err)
	}

	if !opts.saveConfig {
		installService()
		return
	}

	if err := saveConfig(path); err != nil {
		log.Fatal(err)
	}

	fmt.Printf("Config saved to %s\n", path)
}
