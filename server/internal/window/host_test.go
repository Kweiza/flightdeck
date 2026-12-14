package window

import (
	"encoding/json"
	"errors"
	"runtime"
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
}
