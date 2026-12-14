//go:build linux

// ★ 이 파일이 리눅스 전용인 이유. 여기 시험들은 **비콘이 실제로 심긴 것**을 단정하는데,
// 심기는 window.StartedOf 로 부모의 시작 시각을 읽어야 성립하고 그 함수는 리눅스 밖에서
// ErrUnsupported 를 낸다(proc_other.go). 즉 이 기능 자체가 리눅스에서만 도는 것이라,
// 다른 플랫폼에서 t.Skip 으로 초록을 내는 대신 **빌드 대상에서 뺀다** — 스킵은
// "돌았는데 통과했다"와 구분이 안 가서 초록의 뜻을 흐린다
// (cmd/fd/hook_beacon_test.go 가 같은 판단을 같은 이유로 한다).
//
// ★ 비콘이 **없을 때**를 재는 시험(심기 가드·폴백·WithBeaconDir 격리)은 이식 가능하므로
// beacon_test.go 에 그대로 둔다 — 그쪽은 모든 플랫폼에서 돌아야 하는 단정이다.
package mcpsrv

import (
	"os"
	"strings"
	"testing"
)

func TestPlantsWhenIdentityIsWhole(t *testing.T) {
	dir := t.TempDir()
	s := newServerWithBeacon(t, dir, "cc-1")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(ents) != 1 {
		t.Fatalf("비콘 파일이 %d개다, 1개여야 한다", len(ents))
	}
	_ = s
}

// ★ 사유를 두 번 말하지 않는다. window.Load 의 오류는 이미 "비콘을 못 읽었다(파일명)" 로
// 시작한다 — 그 앞에 같은 말을 또 붙이면 화면에 그 구절이 겹쳐서 뜨고, 겹친 문구는
// 사람이 진짜 원인(파일명·errno)에 닿기 전에 읽기를 멈추게 한다.
func TestBeaconMissDoesNotSayTheSameThingTwice(t *testing.T) {
	dir := t.TempDir()
	s := newServerWithBeacon(t, dir, "cc-1")
	if _, ok := s.BeaconKey(); !ok {
		t.Fatal("비콘 좌표가 없다")
	}
	if err := os.RemoveAll(dir); err != nil { // 심어 둔 비콘을 없앤다 — 읽기가 실패하는 갈래
		t.Fatalf("비콘 디렉토리를 못 지웠다: %v", err)
	}
	got := s.beaconMiss()
	if got == "" {
		t.Fatal("비콘이 없는데 사유가 비었다 — why 가 그 자리에서 침묵하면 폴백 문구가 할 말이 없다")
	}
	if n := strings.Count(got, "비콘을 못 읽었다"); n != 1 {
		t.Errorf("같은 말이 %d번 겹쳤다: %q", n, got)
	}
}
