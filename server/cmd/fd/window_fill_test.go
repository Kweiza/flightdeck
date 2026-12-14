//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 창 파일의 ID 채움 · 훑기 차례 · 손상 파일 덮어쓰기.

// ★ 읽기 상한(convScanReadMax) 너머: 지금 호스트의 ID 를 모르는 agent(남의 것 창을 실행 동안 묶지 못한다)도 이름의 넷째 조각이 지금 pid 표인
// 창을 먼저 읽어, 이름 순으로 남의 것 창 4096+ 개 뒤에 있는 이 부팅의 끝난 창을 보낸다.
func TestThisBootWindowBeyondTheReadCapIsReported(t *testing.T) {
	f := newFakeEnd(t, http.StatusOK, `{"marked":true}`)
	onHost(t, window.Host{Boot: hostA.Boot, PidNS: hostA.PidNS}, nil)
	env, state := newGoneState(t)
	foreign := window.Host{ID: "host-b", Boot: "boot-9", PidNS: "ns-1"}
	n := convScanReadMax + 10
	for i := range n {
		k := keyOn(window.Key{MachineID: "m-local", ClaudePID: 1, Started: fmt.Sprintf("1.%06d", i)}, foreign)
		plantWcred(t, state, k, f.srv.URL, []wcredVisit{{CC: "cc-f", Visit: 1}}, foreign)
	}
	gone := liveKey(t)
	gone.Started = "9.000001"
	if last := keyOn(window.Key{MachineID: "m-local", ClaudePID: 1, Started: fmt.Sprintf("1.%06d", n-1)}, foreign); last.FileName() > gone.FileName() {
		t.Fatalf("남의 창이 이름 순 앞자리가 아니다: %s > %s", last.FileName(), gone.FileName())
	}
	plantWindow(t, state, gone, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}}, window.Host{Boot: hostA.Boot, PidNS: hostA.PidNS})
	deadWindow(t, gone)
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 1 || f.bodies[0].SessionCC != "cc-x" {
		t.Fatalf("이 부팅 끝난 창 보고 = %d %+v", f.hits(), f.bodies)
	}
	// agent 는 멈춘 자리를 기억한다 - 다음 훑기는 읽기 상한이 끊은 그 뒤부터 읽는다.
	if g.s.convScanFrom != convScanReadMax-1 {
		t.Fatalf("다음 훑기 시작 자리 = %d, want %d", g.s.convScanFrom, convScanReadMax-1)
	}
}

// 지금 pid 표가 아닌 창은 읽기 상한 안에서 시작 자리를 돌려 가며 읽는다 - 앞 훑기가 멈춘 자리(next)부터 읽으면 상한 너머의 창도 읽힌다.
func TestScanRotatesPastTheReadCap(t *testing.T) {
	_, state := newGoneState(t)
	foreign := window.Host{ID: "host-b", Boot: "boot-9", PidNS: "ns-1"}
	n := convScanReadMax + 5
	all := map[string]bool{}
	for i := range n {
		k := keyOn(window.Key{MachineID: "m-local", ClaudePID: 1, Started: fmt.Sprintf("1.%06d", i)}, foreign)
		plantWcred(t, state, k, "https://x.example", nil, foreign)
		all[k.FileName()] = true
	}
	probe := &hostProbe{cur: hostA, idRead: true}
	any := func(string, func() time.Time) bool { return true }
	first := scanConvWindows(state, "m-local", probe, any, convPruneMax, 0)
	if len(first.elsewhere) != convScanReadMax {
		t.Fatalf("첫 훑기가 읽은 남의 창 %d", len(first.elsewhere))
	}
	second := scanConvWindows(state, "m-local", probe, any, convPruneMax, first.next)
	seen := map[string]bool{}
	for _, sc := range []convScan{first, second} {
		for _, e := range sc.elsewhere {
			seen[e.Name] = true
		}
	}
	if len(seen) != len(all) {
		t.Fatalf("두 훑기가 읽은 창 %d, 전부 %d", len(seen), len(all))
	}
}

// ★ 실서버: 첫 쓰기에서 ID 를 못 읽은 창(판별자의 부팅 · 이름공간만 있음)은 그 파일을 다시 쓸 때 ID 를 채운다(좌표 · 이름 그대로). 그래서
// 재부팅 뒤 그 창은 「ID 모름 = 남의 것」이 아니라 앞 부팅으로 읽혀 끝 보고가 나가고 파일이 지워진다.
func TestALaterWriteFillsTheHostID(t *testing.T) {
	noID := window.Host{Boot: hostA.Boot, PidNS: hostA.PidNS}
	onHost(t, noID, nil)
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	f, _, ok := readWcredIn(h.state, k)
	if !ok || f.Host != noID {
		t.Fatalf("첫 쓰기의 판별자 = %+v (읽힘 %v)", f.Host, ok)
	}
	onHost(t, hostA, nil)
	launch(t, h, env, "cc-second", "clear")
	f, _, ok = readWcredIn(h.state, k)
	if !ok || f.Host != hostA || f.visitOf("cc-second") == 0 {
		t.Fatalf("뒤 쓰기의 증표 판별자 = %+v (읽힘 %v)", f.Host, ok)
	}
	var b window.ConvBeacon
	if err := json.Unmarshal(readFileOrNil(t, filepath.Join(h.state, convsDirName, k.FileName())), &b); err != nil || b.Host != hostA {
		t.Fatalf("뒤 쓰기의 비콘 판별자 = %+v %v", b.Host, err)
	}
	// 재부팅: 같은 ID · 다른 부팅. pid 는 살아 있어도(재사용) 앞 부팅의 창은 끝났다.
	onHost(t, window.Host{ID: hostA.ID, Boot: "boot-2", PidNS: hostA.PidNS}, nil)
	g := newGoneRig(t, env, h.srv.URL, env["FD_TOKEN"])
	g.s.k.ConvEndGrace = 0
	g.pass()
	if n := countOf(t, h, `SELECT count(*) FROM conversation_end e JOIN conversation_visit v USING (machine_id, entered_seq)
		WHERE e.how = 'process_gone' AND v.cc_session_id = 'cc-second'`); n != 1 {
		t.Fatalf("앞 부팅 창의 끝 표지 %d 행", n)
	}
	if be, ce := windowFiles(h.state, k); be || ce {
		t.Fatalf("받은 뒤 창 파일이 남았다(비콘 %v · 증표 %v)", be, ce)
	}
}

// 비콘은 쓸 일이 있을 때만 ID 를 채운다 - 값이 같아 안 쓰는 훅은 ID 를 다시 읽지 않는다(비용이 늘지 않는다).
func TestBeaconFillsTheIDOnlyWhenItWrites(t *testing.T) {
	r := newPastRig(t)
	onHost(t, window.Host{Boot: hostA.Boot, PidNS: hostA.PidNS}, nil)
	idReads := 0
	convHostIDOf = func() string {
		idReads++
		if idReads == 1 {
			return ""
		}
		return hostA.ID
	}
	r.hook("user-prompt", "UserPromptSubmit", "cc-a", "")
	r.hook("stop", "Stop", "cc-a", "")
	if idReads != 1 {
		t.Fatalf("쓰지 않는 훅이 ID 를 읽었다(%d번)", idReads)
	}
	r.hook("user-prompt", "UserPromptSubmit", "cc-b", "")
	bs := r.beacons()
	if len(bs) != 1 || idReads != 2 {
		t.Fatalf("비콘 %d개 · ID 읽기 %d번", len(bs), idReads)
	}
	for _, b := range bs {
		if b.Host != hostA || b.CC != "cc-b" {
			t.Fatalf("채운 비콘 = %+v", b)
		}
	}
}

// 이름에 이 창의 pid 표가 든 손상 파일(꼴이 깨짐 · 좌표가 안 맞음)은 덮어쓴다 - 같은 프로세스의 것이라 남의 것일 수 없다. 새 판의 꼴(판이 더
// 높음)과 다른 pid 표의 판별자는 남의 것이라 두고, 열지 못하는 파일도 둔다.
func TestACorruptWindowFileIsRewritten(t *testing.T) {
	r := newPastRig(t)
	onHost(t, hostA, nil)
	app := newApp(envOf(r.env("cc-a")), quietLogger(), t.TempDir(), nil)
	k := app.harnessWindow()
	if !k.Valid() || k.Space != hostA.Space() {
		t.Fatalf("창 좌표 = %+v", k)
	}
	for _, d := range []string{wcredDirName, convsDirName} {
		if err := os.MkdirAll(filepath.Join(r.state, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	wPath, bPath := filepath.Join(r.state, wcredDirName, k.FileName()), filepath.Join(r.state, convsDirName, k.FileName())
	wrongPID := k
	wrongPID.ClaudePID++
	badBeacon, _ := json.Marshal(window.ConvBeaconOf(wrongPID, hostA, "cc-z"))
	newer, _ := json.Marshal(map[string]any{"v": window.ConvBeaconV + 1, "machine_id": k.MachineID})
	newerW, _ := json.Marshal(map[string]any{"v": wcredV + 1, "machine_id": k.MachineID})
	other := window.Host{ID: hostA.ID, Boot: hostA.Boot, PidNS: "ns-2"}
	otherB, _ := json.Marshal(window.ConvBeaconOf(keyOn(k, other), other, "cc-z"))
	for _, c := range []struct {
		name      string
		raw       []byte
		rewritten bool
	}{
		{"꼴이 깨짐", []byte("{깨짐"), true},
		{"좌표가 안 맞음", badBeacon, true},
		{"판별자 없음", []byte(`{"v":1,"machine_id":"x"}`), true},
		{"새 판의 꼴", nil, false},
		{"다른 pid 표", otherB, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			braw, wraw := c.raw, c.raw
			if c.raw == nil {
				braw, wraw = newer, newerW
			}
			for p, raw := range map[string][]byte{bPath: braw, wPath: wraw} {
				if err := os.WriteFile(p, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cred := newCred(t)
			fresh := newApp(envOf(r.env("cc-a")), quietLogger(), t.TempDir(), nil)
			fresh.keepWindowCred(k, fresh.credScope(), "cc-a", service.SessionResult{WindowCred: cred, Visit: 5})
			fresh.touchConvBeacon("cc-a")
			f, _, ok := readWcredIn(r.state, k)
			if gotW := ok && f.Cred == cred && f.Host == hostA; gotW != c.rewritten {
				t.Fatalf("증표 파일 고침 %v, want %v (%+v)", gotW, c.rewritten, f)
			}
			cc, ok := readConvBeaconIn(r.state, k)
			if gotB := ok && cc == "cc-a"; gotB != c.rewritten {
				t.Fatalf("비콘 고침 %v, want %v", gotB, c.rewritten)
			}
			if !c.rewritten && (string(readFileOrNil(t, bPath)) != string(braw) || string(readFileOrNil(t, wPath)) != string(wraw)) {
				t.Fatal("남의 파일을 고쳤다")
			}
		})
	}
}
