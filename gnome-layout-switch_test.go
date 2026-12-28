package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func BenchmarkKeycodeLookupStringMap(b *testing.B) {
	keySet := make(map[string]struct{}, 10)
	for _, k := range []string{"37", "105", "50", "62"} {
		keySet[k] = struct{}{}
	}

	keycode := "37"

	b.ResetTimer()

	for range b.N {
		_, _ = keySet[keycode]
	}
}

func BenchmarkKeycodeLookupUint16Map(b *testing.B) {
	keySet := make(map[uint16]struct{}, 10)
	for _, k := range []uint16{37, 105, 50, 62} {
		keySet[k] = struct{}{}
	}

	keycode := uint16(37)

	b.ResetTimer()

	for range b.N {
		_, _ = keySet[keycode]
	}
}

func BenchmarkKeycodeStringConversion(b *testing.B) {
	keycode := uint16(37)

	b.ResetTimer()

	for range b.N {
		_ = strconv.Itoa(int(keycode))
	}
}

func BenchmarkConfigParsingString(b *testing.B) {
	key1 := "37,105"
	key2 := "50,62"
	key1Set := make(map[string]struct{})
	key2Set := make(map[string]struct{})

	b.ResetTimer()

	for range b.N {
		for _, k := range splitAndTrim(key1) {
			if k != "" {
				key1Set[k] = struct{}{}
			}
		}

		for _, k := range splitAndTrim(key2) {
			if k != "" {
				key2Set[k] = struct{}{}
			}
		}
	}
}

func BenchmarkConfigParsingUint16(b *testing.B) {
	key1 := "37,105"
	key2 := "50,62"
	key1Set := make(map[uint16]struct{})
	key2Set := make(map[uint16]struct{})

	b.ResetTimer()

	for range b.N {
		for _, k := range splitAndTrim(key1) {
			if k != "" {
				if keycode, err := strconv.ParseUint(k, 10, 16); err == nil {
					key1Set[uint16(keycode)] = struct{}{}
				}
			}
		}

		for _, k := range splitAndTrim(key2) {
			if k != "" {
				if keycode, err := strconv.ParseUint(k, 10, 16); err == nil {
					key2Set[uint16(keycode)] = struct{}{}
				}
			}
		}
	}
}

func BenchmarkProcessDirectEvent(b *testing.B) {
	// Setup global state for benchmark
	key1Set = make(map[uint16]struct{})
	key2Set = make(map[uint16]struct{})
	key1Set[37] = struct{}{}
	key2Set[50] = struct{}{}
	key1Pressed = false
	key2Pressed = false
	canSwitch = false

	event := InputEvent{
		Type:  EvTypeKey,
		Code:  37,
		Value: EvValueKeyDown,
	}

	b.ResetTimer()

	for range b.N {
		processDirectEvent(event)
	}
}

func BenchmarkProcessEvent(b *testing.B) {
	key1Set = make(map[uint16]struct{})
	key2Set = make(map[uint16]struct{})
	key1Set[37] = struct{}{}
	key2Set[50] = struct{}{}
	key1Pressed = false
	key2Pressed = false
	canSwitch = false

	event := &EventData{
		Type:   "RawKeyPress",
		Detail: 37,
	}

	b.ResetTimer()

	for range b.N {
		processEvent(event)
	}
}

func splitAndTrim(s string) []string {
	parts := []string{}

	for _, k := range splitComma(s) {
		k = trimSpace(k)
		if k != "" {
			parts = append(parts, k)
		}
	}

	return parts
}

func splitComma(s string) []string {
	var parts []string

	start := 0

	for i := range len(s) {
		if s[i] == ',' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}

	parts = append(parts, s[start:])

	return parts
}

func trimSpace(s string) string {
	start := 0

	end := len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}

	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}

	return s[start:end]
}

// Bitmaps come from real devices; the Microsoft name is one that a name-based
// filter for "mic" would reject.
const procBusInputDevicesSample = `I: Bus=0019 Vendor=0000 Product=0001 Version=0000
N: Name="Power Button"
P: Phys=PNP0C0C/button/input0
H: Handlers=kbd event0
B: PROP=0
B: EV=3
B: KEY=8000 10000000000000 0

N: Name="Lid Switch"
H: Handlers=event1
B: EV=21

N: Name="AT Translated Set 2 keyboard"
H: Handlers=sysrq kbd event3 leds
B: EV=120013
B: KEY=402000002 3803078f800d001 feffffdfffefffff fffffffffffffffe

N: Name="Intel HID events"
H: Handlers=rfkill kbd event7
B: EV=13
B: KEY=81000300000000 5000004000 1e294000000020 0

N: Name="HDA Intel PCH HDMI/DP,pcm=3"
H: Handlers=event13
B: EV=21

N: Name="YICHIP Wireless Device"
H: Handlers=sysrq kbd event16 leds
B: EV=120013
B: KEY=1000000000007 ff9f207ac14057ff febeffdfffefffff fffffffffffffffe

N: Name="YICHIP Wireless Device Mouse"
H: Handlers=mouse3 event17
B: EV=17
B: KEY=1f0000 0 0 0 0

N: Name="Microsoft Natural Ergonomic Keyboard 4000"
H: Handlers=sysrq kbd event20 leds
B: EV=120013
B: KEY=1000000000007 ff9f207ac14057ff febeffdfffefffff fffffffffffffffe
`

func TestSelectKeyboardDevices(t *testing.T) {
	withLinuxChord(t)

	devices := parseInputDevices(strings.NewReader(procBusInputDevicesSample))

	cases := map[string][]string{
		"":          {"/dev/input/event3", "/dev/input/event16", "/dev/input/event20"},
		"microsoft": {"/dev/input/event20"},
		"mouse":     nil,
	}

	for filter, want := range cases {
		if got := selectKeyboardDevices(devices, filter); !slices.Equal(got, want) {
			t.Errorf("filter %q: got %v, want %v", filter, got, want)
		}
	}
}

func TestParseKeyBitmap(t *testing.T) {
	d := inputDevice{keys: parseKeyBitmap("1 8000000000000000 2")}

	for code, want := range map[uint16]bool{1: true, 0: false, 127: true, 128: true, 129: false, 65535: false} {
		if got := d.hasAnyKey(map[uint16]struct{}{code: {}}); got != want {
			t.Errorf("key %d: got %v, want %v", code, got, want)
		}
	}

	if got := parseKeyBitmap("1 xyz"); got != nil {
		t.Errorf("invalid bitmap: got %v, want nil", got)
	}
}

func TestInputEvent64BitLayout(t *testing.T) {
	if got := binary.Size(InputEvent{}); got != 24 {
		t.Fatalf("InputEvent size = %d, want 24 bytes for 64-bit Linux", got)
	}
}

func TestInputEventDecoding64Bit(t *testing.T) {
	// Linux x86_64 input_event record: timeval(16) + type/code/value(8).
	buf := make([]byte, 24)
	binary.LittleEndian.PutUint64(buf[0:8], 123)
	binary.LittleEndian.PutUint64(buf[8:16], 456)
	binary.LittleEndian.PutUint16(buf[16:18], EvTypeKey)
	binary.LittleEndian.PutUint16(buf[18:20], 29)
	binary.LittleEndian.PutUint32(buf[20:24], EvValueKeyDown)

	var event InputEvent
	if err := binary.Read(bytes.NewReader(buf), binary.LittleEndian, &event); err != nil {
		t.Fatal(err)
	}

	if event.Sec != 123 || event.Usec != 456 || event.Type != EvTypeKey || event.Code != 29 || event.Value != EvValueKeyDown {
		t.Fatalf("decoded unexpected event: %+v", event)
	}
}

func TestXInputXI2MultilineEventParsing(t *testing.T) {
	// This is the standard format printed by xinput test-xi2 --root.
	input := "EVENT type 13 (RawKeyPress)\n    device: 3 (6)\n    detail: 37\n    flags:\n" +
		"EVENT type 14 (RawKeyRelease)\n    device: 3 (6)\n    detail: 37\n"
	got := parseXInputEventsForTest(input)

	want := []EventData{{Type: "RawKeyPress", Detail: 37}, {Type: "RawKeyRelease", Detail: 37}}
	if len(got) != len(want) {
		t.Fatalf("got %d events, want %d: %#v", len(got), len(want), got)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %#v, want %#v", i, got[i], want[i])
		}
	}
}

func TestXInputCompactEventParsing(t *testing.T) {
	input := "EVENT RawKeyPress detail: 37 (KEY_LEFTCTRL) valuators: 0\n" +
		"EVENT RawKeyRelease detail: 37 (KEY_LEFTCTRL) valuators: 0\n"

	got := parseXInputEventsForTest(input)
	if len(got) != 2 || got[0] != (EventData{Type: "RawKeyPress", Detail: 37}) || got[1] != (EventData{Type: "RawKeyRelease", Detail: 37}) {
		t.Fatalf("unexpected parsed events: %#v", got)
	}
}

func parseXInputEventsForTest(input string) []EventData {
	var got []EventData

	parseXInputEvents(strings.NewReader(input), func(event *EventData) { got = append(got, *event) })

	return got
}

// withChord sets Ctrl/Shift X11 keycodes, resets chord state and counts switches.
func withChord(t *testing.T) *int {
	t.Helper()

	setTestKeys(t, false)

	count := 0
	prev := onSwitch
	onSwitch = func() { count++ }

	t.Cleanup(func() { onSwitch = prev })

	return &count
}

// withLinuxChord is withChord with the /dev/input codes.
func withLinuxChord(t *testing.T) *int {
	t.Helper()

	count := withChord(t)

	setTestKeys(t, true)

	return count
}

func setTestKeys(t *testing.T, direct bool) {
	t.Helper()

	cfg = Config{}

	if err := setKeys(direct); err != nil {
		t.Fatal(err)
	}

	resetChord()
}

func keyRecord(code uint16, value uint32) []byte {
	b := make([]byte, inputEventSize)
	binary.LittleEndian.PutUint16(b[16:], EvTypeKey)
	binary.LittleEndian.PutUint16(b[18:], code)
	binary.LittleEndian.PutUint32(b[20:], value)

	return b
}

// Two keyboards are read at the same time, and a closed one can be reopened.
func TestOpenDevices(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "event0"), filepath.Join(dir, "event1")

	for path, code := range map[string]uint16{first: 29, second: 42} {
		if err := os.WriteFile(path, keyRecord(code, EvValueKeyDown), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	opened := make(map[string]struct{})
	events := make(chan deviceEvent, 8)

	err := openDevices([]string{first, second, filepath.Join(dir, "none")}, opened, events)
	if !errors.Is(err, fs.ErrNotExist) || len(opened) != 2 {
		t.Fatalf("err = %v, opened = %v", err, opened)
	}

	got := make(map[string]uint16)
	closed := 0

	for closed < 2 {
		select {
		case ev := <-events:
			if ev.err != nil {
				closed++
			} else {
				got[ev.path] = ev.event.Code
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no event from a device")
		}
	}

	if got[first] != 29 || got[second] != 42 {
		t.Fatalf("got %v", got)
	}
}

func TestWatchInputDir(t *testing.T) {
	dir := t.TempDir()
	changes := make(chan struct{}, 1)

	if err := watchInputDir(dir, changes); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "event0"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("no signal for a new device")
	}
}

func TestDebugLogsOnlyConfiguredKeys(t *testing.T) {
	withLinuxChord(t)

	cfg.Debug = true

	var out bytes.Buffer

	log.SetOutput(&out)
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)

		cfg.Debug = false
	})

	handleKey(30, true)

	if out.Len() != 0 {
		t.Fatalf("other key logged: %q", out.String())
	}

	handleKey(29, true)

	if !strings.Contains(out.String(), "Key 29 down") {
		t.Fatalf("configured key not logged: %q", out.String())
	}
}

func TestSetKeys(t *testing.T) {
	t.Cleanup(func() { cfg = Config{} })

	cases := []struct {
		key1, want string
		direct, ok bool
	}{
		{"", x11Key1Default, false, true},
		{"", linuxKey1Default, true, true},
		{x11Key1Default, linuxKey1Default, true, true},
		{"56", "56", true, true},
		{"ctrl", "", false, false},
		{",", "", false, false},
	}

	for _, tc := range cases {
		cfg = Config{Key1: tc.key1}

		err := setKeys(tc.direct)
		if (err == nil) != tc.ok || (tc.ok && cfg.Key1 != tc.want) {
			t.Errorf("%+v: key1 = %q, err = %v", tc, cfg.Key1, err)
		}
	}
}

func TestHandleKeyChord(t *testing.T) {
	cases := []struct {
		name string
		keys []struct {
			code uint16
			down bool
		}
		wants int
	}{
		{"ctrl+shift released", []struct {
			code uint16
			down bool
		}{{37, true}, {50, true}, {50, false}, {37, false}}, 1},
		{"shift+ctrl, right ctrl", []struct {
			code uint16
			down bool
		}{{62, true}, {105, true}, {105, false}, {62, false}}, 1},
		{"ctrl+shift+T cancels", []struct {
			code uint16
			down bool
		}{{37, true}, {50, true}, {28, true}, {28, false}, {50, false}, {37, false}}, 0},
		{"ctrl alone", []struct {
			code uint16
			down bool
		}{{37, true}, {37, false}}, 0},
		{"both shifts switch once", []struct {
			code uint16
			down bool
		}{{37, true}, {50, true}, {62, true}, {50, false}, {62, false}, {37, false}}, 1},
		{"ctrl held, shift twice", []struct {
			code uint16
			down bool
		}{{37, true}, {50, true}, {50, false}, {50, true}, {50, false}, {37, false}}, 2},
		{"key before chord", []struct {
			code uint16
			down bool
		}{{30, true}, {37, true}, {50, true}, {50, false}, {37, false}, {30, false}}, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			count := withChord(t)

			for _, k := range tc.keys {
				handleKey(k.code, k.down)
			}

			if *count != tc.wants {
				t.Fatalf("switches = %d, want %d", *count, tc.wants)
			}
		})
	}
}

func TestXInputParserFiresChord(t *testing.T) {
	count := withChord(t)
	input := `EVENT type 17 (RawMotion)
    device: 2 (11)
    detail: 0
    valuators:
EVENT type 13 (RawKeyPress)
    device: 3 (3)
    detail: 37
EVENT type 13 (RawKeyPress)
    detail: 50
EVENT type 17 (RawMotion)
    detail: 0
EVENT type 14 (RawKeyRelease)
    detail: 50
EVENT RawKeyRelease detail: 37
`
	parseXInputEvents(strings.NewReader(input), processEvent)

	if *count != 1 {
		t.Fatalf("switches = %d, want 1", *count)
	}
}

func TestXInputParserIgnoresNonKeyEvents(t *testing.T) {
	input := "EVENT type 17 (RawMotion)\n    detail: 0\nEVENTX RawKeyPress detail: 1\nEVENT\ndetail: 5\n"
	if got := parseXInputEventsForTest(input); len(got) != 0 {
		t.Fatalf("got %+v, want no events", got)
	}
}

func TestDecodeInputEvent(t *testing.T) {
	var buf bytes.Buffer

	want := InputEvent{Sec: 1, Usec: 2, Type: EvTypeKey, Code: 29, Value: EvValueKeyDown}
	if err := binary.Write(&buf, binary.LittleEndian, want); err != nil {
		t.Fatal(err)
	}

	if got := decodeInputEvent(buf.Bytes()); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseKeySet(t *testing.T) {
	set, err := parseKeySet(" 37, 105,,")
	if err != nil || len(set) != 2 {
		t.Fatalf("got %v, %v, want {37,105}", set, err)
	}

	for _, bad := range []string{"", "37,x", "70000", "-1"} {
		if set, err := parseKeySet(bad); err == nil {
			t.Errorf("parseKeySet(%q) = %v, want an error", bad, set)
		}
	}

	for _, k := range []uint16{37, 105} {
		if _, ok := set[k]; !ok {
			t.Fatalf("missing %d in %v", k, set)
		}
	}
}

func TestConfigure(t *testing.T) {
	t.Cleanup(func() { cfg = Config{} })

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	if err := os.WriteFile(path, []byte(`{"key1":"29","key2":"42","device":"AT"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// A flag overrides the file; other values stay.
	if _, err := configure(options{configPath: path, key2: "56"}); err != nil {
		t.Fatal(err)
	}

	if want := (Config{Key1: "29", Key2: "56", Device: "AT"}); cfg != want {
		t.Fatalf("cfg = %+v, want %+v", cfg, want)
	}

	missing := filepath.Join(dir, "none.json")
	if _, err := configure(options{configPath: missing}); err == nil {
		t.Error("missing -config file: want an error")
	}

	if _, err := configure(options{configPath: missing, saveConfig: true}); err != nil {
		t.Errorf("missing file with -save-config: %v", err)
	}

	if err := os.WriteFile(path, []byte(`{"key1":"64",}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := configure(options{configPath: path}); err == nil {
		t.Error("invalid JSON: want an error")
	}
}

func TestServiceArgs(t *testing.T) {
	t.Cleanup(func() { cfg = Config{} })

	cfg = Config{Key1: x11Key1Default, Key2: "56,100", Device: "AT Translated"}

	want := []string{"/bin/x", "--auto-input", "--device", "AT Translated", "--key2", "56,100"}
	if got := serviceArgs("/bin/x", true); !slices.Equal(got, want) {
		t.Errorf("Wayland: got %q, want %q", got, want)
	}

	cfg = Config{Key1: x11Key1Default, Key2: x11Key2Default}

	if got := serviceArgs("/bin/x", false); !slices.Equal(got, []string{"/bin/x"}) {
		t.Errorf("X11: got %q", got)
	}
}

func TestSystemdQuote(t *testing.T) {
	cases := map[string]string{
		"/home/u/.local/bin/gnome-layout-switch": "/home/u/.local/bin/gnome-layout-switch",
		"AT Translated Set 2 keyboard":           `"AT Translated Set 2 keyboard"`,
		`a"b`:                                    `"a\"b"`,
		"50%":                                    "50%%",
		"$HOME":                                  "$$HOME",
	}

	for in, want := range cases {
		if got := systemdQuote(in); got != want {
			t.Errorf("systemdQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
