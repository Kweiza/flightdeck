package window

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestHostRelation(t *testing.T) {
	cur := Host{ID: "i", Boot: "b1", PidNS: "n1"}
	for _, c := range []struct {
		name string
		h    Host
		cur  Host
		want HostRelation
	}{
		{"판별자 없음", Host{}, cur, HostUnmarked},
		{"판별자 없음 · 지금도 못 읽음", Host{}, Host{}, HostUnmarked},
		{"ID 만 있음은 판별자가 아니다", Host{ID: "i"}, cur, HostUnmarked},
		{"이 부팅 · 이 이름공간", Host{ID: "i", Boot: "b1", PidNS: "n1"}, cur, HostThisBoot},
		{"이 부팅 · ID 가 바뀜(호스트 이름)", Host{ID: "j", Boot: "b1", PidNS: "n1"}, cur, HostThisBoot},
		{"이 부팅 · 다른 이름공간", Host{ID: "i", Boot: "b1", PidNS: "n2"}, cur, HostElsewhere},
		{"앞 부팅", Host{ID: "i", Boot: "b0", PidNS: "n1"}, cur, HostPastBoot},
		{"앞 부팅 · 이름공간 달라도", Host{ID: "i", Boot: "b0", PidNS: "n9"}, cur, HostPastBoot},
		{"다른 호스트", Host{ID: "k", Boot: "b0", PidNS: "n1"}, cur, HostElsewhere},
		{"다른 부팅 · 파일 ID 모름", Host{Boot: "b0", PidNS: "n1"}, cur, HostElsewhere},
		{"다른 부팅 · 지금 ID 모름", Host{ID: "i", Boot: "b0"}, Host{Boot: "b1", PidNS: "n1"}, HostElsewhere},
		{"다른 부팅 · 둘 다 ID 모름", Host{Boot: "b0", PidNS: "n1"}, Host{Boot: "b1", PidNS: "n1"}, HostElsewhere},
		{"지금 판별자 못 읽음", Host{ID: "i", Boot: "b1", PidNS: "n1"}, Host{}, HostElsewhere},
	} {
		if got := c.h.Relation(c.cur); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// 판별자 없는 비콘은 옛 판과 같은 바이트다(칸이 안 붙는다) - 옛 판 fd 가 읽고 쓰는 꼴이 그대로다.
func TestUnmarkedBeaconKeepsTheOldShape(t *testing.T) {
	raw, _ := json.Marshal(ConvBeaconOf(Key{MachineID: "m", ClaudePID: 1, Started: "1"}, Host{}, "cc"))
	if string(raw) != `{"v":1,"machine_id":"m","claude_pid":1,"claude_started":"1","cc":"cc"}` {
		t.Errorf("판별자 없는 비콘 = %s", raw)
	}
	raw, _ = json.Marshal(ConvBeaconOf(Key{MachineID: "m", ClaudePID: 1, Started: "1"}, Host{Boot: "b"}, "cc"))
	var back ConvBeacon
	if json.Unmarshal(raw, &back) != nil || back.Host != (Host{Boot: "b"}) {
		t.Errorf("판별자 왕복 = %s", raw)
	}
}

// 이 플랫폼의 판별자는 부팅 · (linux 는) 이름공간을 싣고, 같은 프로세스에서 두 번 읽어도 같다. 못 읽는 플랫폼은 오류다.
func TestHostOfThisProcess(t *testing.T) {
	h, err := HostOf()
	switch runtime.GOOS {
	case "linux", "darwin":
	default:
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("지원 안 하는 플랫폼의 판별자 = %+v, %v", h, err)
		}
		return
	}
	if err != nil {
		t.Skipf("이 환경은 판별자를 못 읽는다: %v", err)
	}
	if !h.Marked() || (runtime.GOOS == "linux" && h.PidNS == "") {
		t.Fatalf("판별자 = %+v", h)
	}
	again, err := HostOf()
	if err != nil || again != h || h.Relation(again) != HostThisBoot {
		t.Fatalf("두 번째 판별자 = %+v, %v", again, err)
	}
	boot, err := BootOf()
	if err != nil || boot.ID != "" || boot.Boot != h.Boot || boot.PidNS != h.PidNS || boot.Space() != h.Space() {
		t.Fatalf("부팅 판별자 = %+v, %v (전부 %+v)", boot, err, h)
	}
	// ID 는 접두 붙은 해시 꼴만이다(원값을 싣지 않는다).
	if h.ID != "" && !hostIDShape.MatchString(h.ID) {
		t.Fatalf("ID 꼴 = %q", h.ID)
	}
}

var hostIDShape = regexp.MustCompile(`^(darwin-hw|linux-mid):[0-9a-f]{32}$`)

// pid 표(Space)는 부팅 · pid 이름공간마다 다르고 ID 와는 무관하며, 판별자가 없으면 빈 글이다.
func TestHostSpace(t *testing.T) {
	a := Host{ID: "i", Boot: "b1", PidNS: "n1"}
	if a.Space() == "" || len(a.Space()) != 16 {
		t.Fatalf("pid 표 = %q", a.Space())
	}
	for _, c := range []struct {
		name string
		h    Host
		same bool
	}{
		{"ID 만 다름", Host{ID: "j", Boot: "b1", PidNS: "n1"}, true},
		{"다른 부팅", Host{ID: "i", Boot: "b2", PidNS: "n1"}, false},
		{"다른 이름공간", Host{ID: "i", Boot: "b1", PidNS: "n2"}, false},
		{"이음 자리 섞기", Host{ID: "i", Boot: "b1n", PidNS: "1"}, false},
	} {
		if got := c.h.Space() == a.Space(); got != c.same {
			t.Errorf("%s: 같음 %v, want %v", c.name, got, c.same)
		}
	}
	if (Host{ID: "i"}).Space() != "" || (Host{}).Space() != "" {
		t.Error("판별자 없는 pid 표가 빈 글이 아니다")
	}
}

// 창 좌표의 넷째 축(Space)은 파일 이름의 넷째 조각이다 - 빈 값이면 옛 판 이름 그대로, 있으면 다른 pid 표의 같은 pid · 시작 시각과 갈린다.
func TestKeyFileNameCarriesTheSpace(t *testing.T) {
	old := Key{MachineID: "m", ClaudePID: 7, Started: "1.5"}
	if old.FileName() != "m-7-1_2e5.json" {
		t.Fatalf("옛 판 이름 = %q", old.FileName())
	}
	a, b := old, old
	a.Space, b.Space = Host{Boot: "b1", PidNS: "n1"}.Space(), Host{Boot: "b1", PidNS: "n2"}.Space()
	if a.FileName() == b.FileName() || a.FileName() == old.FileName() || a.FileName() != "m-7-1_2e5-"+a.Space+".json" {
		t.Fatalf("이름 = %q %q", a.FileName(), b.FileName())
	}
	if !strings.HasPrefix(a.FileName(), MachineFilePrefix("m")) {
		t.Fatalf("기계 머리가 빠졌다: %q", a.FileName())
	}
	// 비콘 내용의 좌표는 판별자에서 넷째 축을 얻는다.
	h := Host{ID: "i", Boot: "b1", PidNS: "n1"}
	if ConvBeaconOf(a, h, "cc").Key() != a || ConvBeaconOf(old, Host{}, "cc").Key() != old || ConvBeaconOf(a, Host{Boot: "b1", PidNS: "n2"}, "cc").Key() == a {
		t.Fatal("비콘 좌표의 넷째 축이 판별자를 안 따른다")
	}
}

// ID 는 종류 접두 + 응용 몫 해시다 - 원값이 안 남고, 종류 · 원값마다 다르며, 빈 원값은 빈 글이다.
func TestHostIDHash(t *testing.T) {
	raw := "0A1B2C3D-0000-4000-8000-000000000001"
	id := HostIDHash("darwin-hw", raw)
	if !hostIDShape.MatchString(id) || strings.Contains(strings.ToLower(id), strings.ToLower(raw[:8])) {
		t.Fatalf("ID = %q", id)
	}
	if HostIDHash("linux-mid", raw) == id || HostIDHash("darwin-hw", raw+"0") == id || HostIDHash("darwin-hw", " "+raw+"\n") != id {
		t.Fatal("ID 가 종류 · 원값을 안 가르거나 공백에 흔들린다")
	}
	if HostIDHash("darwin-hw", "  ") != "" {
		t.Fatal("빈 원값의 ID 가 빈 글이 아니다")
	}
}

func TestParseIOPlatformUUID(t *testing.T) {
	out := []byte(`+-o ExampleAP  <class IOPlatformExpertDevice, id 0x100000213, registered>
    {
      "IOPlatformSerialNumber" = "XXXX"
      "IOPlatformUUID" = "0A1B2C3D-1234-5678-9ABC-DEF012345678"
      "IOPlatformArchitecture" = "x"
    }`)
	if got := ParseIOPlatformUUID(out); got != "0A1B2C3D-1234-5678-9ABC-DEF012345678" {
		t.Fatalf("UUID = %q", got)
	}
	if got := ParseIOPlatformUUID([]byte(`"IOPlatformSerialNumber" = "XXXX"`)); got != "" {
		t.Fatalf("UUID 없는 출력 = %q", got)
	}
}

// linux 의 ID 는 첫 machine-id 자리가 없거나 비면 D-Bus 자리로 물러나고, 두 자리의 같은 값은 같은 ID 다(같은 종류로 해시). 둘 다 없으면 빈 글.
func TestMachineIDFallsBackToTheDBusPlace(t *testing.T) {
	dir := t.TempDir()
	etc, dbus, empty := filepath.Join(dir, "etc"), filepath.Join(dir, "dbus"), filepath.Join(dir, "empty")
	for p, v := range map[string]string{etc: "abc123\n", dbus: "abc123\n", empty: "  \n"} {
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(dir, "missing")
	want := HostIDHash("linux-mid", "abc123")
	for _, c := range []struct {
		name  string
		paths []string
		want  string
	}{
		{"첫 자리", []string{etc, missing}, want},
		{"첫 자리 없음", []string{missing, dbus}, want},
		{"첫 자리 빔", []string{empty, dbus}, want},
		{"둘 다 없음", []string{missing, empty}, ""},
	} {
		if got := MachineIDFrom(c.paths...); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if len(LinuxMachineIDPaths) != 2 || LinuxMachineIDPaths[0] != "/etc/machine-id" || LinuxMachineIDPaths[1] != "/var/lib/dbus/machine-id" {
		t.Fatalf("자리 = %v", LinuxMachineIDPaths)
	}
}

// 파일 이름의 넷째 조각이 그 pid 표인 창만 고른다(옛 판 이름 · 다른 pid 표 · 빈 pid 표는 아니다).
func TestFileNameInSpace(t *testing.T) {
	h, o := Host{Boot: "b1", PidNS: "n1"}, Host{Boot: "b2", PidNS: "n1"}
	k := Key{MachineID: "m", ClaudePID: 7, Started: "1.5"}
	old := k.FileName()
	k.Space = h.Space()
	mine := k.FileName()
	k.Space = o.Space()
	other := k.FileName()
	for _, c := range []struct {
		name, file, space string
		want              bool
	}{
		{"이 pid 표", mine, h.Space(), true},
		{"다른 pid 표", other, h.Space(), false},
		{"옛 판 이름", old, h.Space(), false},
		{"빈 pid 표", old, "", false},
		{"json 아님", strings.TrimSuffix(mine, ".json"), h.Space(), false},
		{"셋째 조각이 pid 표와 같은 옛 이름", "m-7-" + h.Space() + ".json", h.Space(), false},
	} {
		if got := FileNameInSpace(c.file, c.space); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
