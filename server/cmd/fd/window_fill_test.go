//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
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

// 가지치기는 기억이 없어 시작 자리를 무작위로 받는다(convPruneStart) - 읽기 상한 너머 자리에서 시작하면 그 자리의 끝난 창을 걷는다. 시작이
// 늘 0 이면 이름 순 앞의 남의 창 4096 개가 상한을 다 먹어 그 창은 영영 안 걷힌다.
func TestPruneStartsWhereItIsTold(t *testing.T) {
	onHost(t, hostA, nil)
	env, state := newGoneState(t)
	foreign := window.Host{ID: "host-b", Boot: "boot-9", PidNS: "ns-1"}
	old := time.Now().Add(-convRetireAge - time.Hour)
	n := convScanReadMax + 5
	for i := range n {
		k := keyOn(window.Key{MachineID: "m-local", ClaudePID: 1, Started: fmt.Sprintf("1.%06d", i)}, foreign)
		plantWcred(t, state, k, "https://x.example", nil, foreign)
		if err := os.Chtimes(filepath.Join(state, wcredDirName, k.FileName()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	past := window.Host{ID: hostA.ID, Boot: "boot-old", PidNS: hostA.PidNS}
	gone := keyOn(window.Key{MachineID: "m-local", ClaudePID: 9, Started: "9.000001"}, past)
	plantWindow(t, state, gone, "https://x.example", "cc-g", nil, past)
	for _, d := range []string{wcredDirName, convsDirName} {
		if err := os.Chtimes(filepath.Join(state, d, gone.FileName()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	app := newApp(envOf(env), quietLogger(), t.TempDir(), nil)
	prev := convPruneStart
	t.Cleanup(func() { convPruneStart = prev })
	convPruneStart = func() int { return 0 }
	app.pruneConvBeacons()
	if be, ce := windowFiles(state, gone); !be || !ce {
		t.Fatalf("시작 0 의 가지치기가 상한 너머 창을 걷었다(시험 전제가 틀림): 비콘 %v 증표 %v", be, ce)
	}
	convPruneStart = func() int { return n } // 이름 순 마지막(앞 부팅 창) 자리
	app.pruneConvBeacons()
	if be, ce := windowFiles(state, gone); be || ce {
		t.Fatalf("그 자리에서 시작한 가지치기가 앞 부팅 창을 안 걷었다(비콘 %v · 증표 %v)", be, ce)
	}
}

// 나이 재기(want 에 묻기)는 훑기 한 번에 convScanLookMax 개로 묶인다 - 받지 않는 창(젊은 창 · 정리한 창)이 쌓여도 비용이 묶인다.
func TestScanAsksAtMostTheLookCap(t *testing.T) {
	_, state := newGoneState(t)
	foreign := window.Host{ID: "host-b", Boot: "boot-9", PidNS: "ns-1"}
	for i := range convScanLookMax + 3 {
		k := keyOn(window.Key{MachineID: "m-local", ClaudePID: 1, Started: fmt.Sprintf("1.%06d", i)}, foreign)
		if err := os.WriteFile(filepath.Join(state, wcredDirName, k.FileName()), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	asked := 0
	sc := scanConvWindows(state, "m-local", &hostProbe{cur: hostA, idRead: true},
		func(string, func() time.Time) bool { asked++; return false }, convPruneMax, 0)
	if !sc.ok || asked != convScanLookMax {
		t.Fatalf("want 에 물은 수 %d, 상한 %d (ok %v)", asked, convScanLookMax, sc.ok)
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

// ★ 턴마다 하네스가 기다리는 훅(UserPromptSubmit · Stop)은 비콘의 빈 ID 를 채우려고 ID 를 읽지 않는다 - 부하로 ioreg 가 늦는 동안 사람이
// 프롬프트를 칠 때마다 · 턴이 끝날 때마다 기한만큼 늦어지지 않게. 채움은 SessionStart(세션마다 한 번)만, 짧은 기한(hostIDFillBudget)으로
// 한다 - 대화 하나로 쭉 쓰이는 창도 다음 세션 열기(compact · 재개)에서 ID 가 찬다. 비콘을 처음 짓는 쓰기는 기본 기한으로 한 번 읽는다(창마다
// 한 번). ID 가 찬 비콘에서는 어느 훅도 다시 읽지 않는다. 못 읽은 동안은 쓰지 않는다.
func TestBeaconFillsAnEmptyIDOnlyAtSessionStart(t *testing.T) {
	r := newPastRig(t)
	onHost(t, window.Host{Boot: hostA.Boot, PidNS: hostA.PidNS}, nil)
	var budgets []time.Duration
	answer := ""
	convHostIDOf = func(d time.Duration) string {
		budgets = append(budgets, d)
		return answer
	}
	reads := func(want ...time.Duration) {
		t.Helper()
		if !slices.Equal(budgets, want) {
			t.Fatalf("ID 읽기(기한) = %v, want %v", budgets, want)
		}
	}
	r.hook("user-prompt", "UserPromptSubmit", "cc-a", "") // 첫 쓰기 - 기본 기한으로 한 번, 못 읽음
	reads(window.HostIDBudget)
	ents, err := os.ReadDir(filepath.Join(r.state, convsDirName))
	if err != nil || len(ents) != 1 {
		t.Fatalf("비콘 폴더 %v %v", ents, err)
	}
	bPath := filepath.Join(r.state, convsDirName, ents[0].Name())
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(bPath, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	untouched := func(what string) {
		t.Helper()
		if fi, err := os.Stat(bPath); err != nil || !fi.ModTime().Equal(stamp) {
			t.Fatalf("%s: 비콘을 다시 썼다(%v %v)", what, fi.ModTime(), err)
		}
	}
	answer = hostA.ID // 이제 읽히는 기계라도 턴마다의 훅은 읽지 않는다
	r.hook("stop", "Stop", "cc-a", "")
	r.hook("user-prompt", "UserPromptSubmit", "cc-a", "")
	reads(window.HostIDBudget)
	untouched("턴마다의 훅")
	answer = ""
	r.hook("session-start", "SessionStart", "cc-a", "resume") // 채움 - 짧은 기한, 못 읽어 쓰지 않는다
	reads(window.HostIDBudget, hostIDFillBudget)
	untouched("못 읽은 채움")
	answer = hostA.ID
	r.hook("session-start", "SessionStart", "cc-a", "resume") // 채움 - 짧은 기한, 읽혀 채운다
	reads(window.HostIDBudget, hostIDFillBudget, hostIDFillBudget)
	bs := r.beacons()
	if len(bs) != 1 {
		t.Fatalf("비콘 %d개", len(bs))
	}
	for _, b := range bs {
		if b.Host != hostA || b.CC != "cc-a" {
			t.Fatalf("채운 비콘 = %+v", b)
		}
	}
	r.hook("stop", "Stop", "cc-a", "")
	r.hook("user-prompt", "UserPromptSubmit", "cc-a", "")
	r.hook("session-start", "SessionStart", "cc-a", "resume")
	reads(window.HostIDBudget, hostIDFillBudget, hostIDFillBudget)
}

// 한 프로세스의 ID 읽기는 읽히면 다시 읽지 않고, 못 읽었으면 더 긴 기한의 요청만 다시 읽는다 - 채우기만 하는 짧은 읽기가 못 읽어도 새로 짓는
// 쓰기는 기본 기한으로 한 번 더 읽고, 기본 기한으로 못 읽은 뒤의 짧은 읽기는 외부 명령을 띄우지 않는다.
func TestHostIDReadsOncePerBudget(t *testing.T) {
	prev := convHostIDOf
	t.Cleanup(func() { convHostIDOf = prev })
	var budgets []time.Duration
	answer := ""
	convHostIDOf = func(d time.Duration) string {
		budgets = append(budgets, d)
		return answer
	}
	a := &App{}
	a.fillHostID()
	a.fillHostID()
	a.hostID()
	a.hostID()
	a.fillHostID()
	if want := []time.Duration{hostIDFillBudget, window.HostIDBudget}; !slices.Equal(budgets, want) {
		t.Fatalf("못 읽는 기계의 읽기(기한) = %v, want %v", budgets, want)
	}
	budgets, answer = nil, hostA.ID
	b := &App{}
	if b.fillHostID() != hostA.ID || b.hostID() != hostA.ID || b.knownHostID() != hostA.ID {
		t.Fatal("읽힌 ID 를 내지 않았다")
	}
	if want := []time.Duration{hostIDFillBudget}; !slices.Equal(budgets, want) {
		t.Fatalf("읽힌 뒤의 읽기(기한) = %v, want %v", budgets, want)
	}
}

// 증표 파일도 바뀐 것이 없는 응답(같은 방문 - compact · 같은 대화 재개)에서 ID 가 비었으면 채운다. ID 읽기는 폴더 잠금 밖에서 한다 - 잠금을 쥔
// 채 외부 명령(darwin ioreg)을 기다리면 같은 때 다른 창의 증표 쓰기가 잠금 기한을 넘긴다.
func TestWindowCredFillsTheIDOutsideTheLock(t *testing.T) {
	r := newPastRig(t)
	noID := window.Host{Boot: hostA.Boot, PidNS: hostA.PidNS}
	onHost(t, noID, nil)
	app := newApp(envOf(r.env("cc-a")), quietLogger(), t.TempDir(), nil)
	k := app.harnessWindow()
	if !k.Valid() {
		t.Fatalf("창 좌표 = %+v", k)
	}
	var budgets []time.Duration
	convHostIDOf = func(d time.Duration) string { budgets = append(budgets, d); return "" }
	cred := newCred(t)
	app.keepWindowCred(k, app.credScope(), "cc-a", service.SessionResult{WindowCred: cred, Visit: 5})
	if f, _, ok := readWcredIn(r.state, k); !ok || f.Host != noID {
		t.Fatalf("첫 쓰기 = %+v %v", f.Host, ok)
	}
	if want := []time.Duration{window.HostIDBudget}; !slices.Equal(budgets, want) {
		t.Fatalf("새로 짓는 쓰기의 ID 읽기(기한) = %v, want %v", budgets, want)
	}
	reads, inLock := 0, 0
	convHostIDOf = func(budget time.Duration) string {
		reads++
		budgets = append(budgets, budget)
		d, err := openPrivDirExisting(r.state, wcredDirName)
		if err != nil {
			t.Fatal(err)
		}
		defer d.close()
		if withDirLock(d, 0, func() error { return nil }) != nil {
			inLock++
		}
		return hostA.ID
	}
	fresh := newApp(envOf(r.env("cc-a")), quietLogger(), t.TempDir(), nil)
	fresh.keepWindowCred(k, fresh.credScope(), "cc-a", service.SessionResult{Visit: 5})
	f, _, ok := readWcredIn(r.state, k)
	if !ok || f.Host != hostA || f.Cred != cred || f.visitOf("cc-a") != 5 || len(f.Visits) != 1 {
		t.Fatalf("같은 방문의 응답 뒤 = %+v %v", f, ok)
	}
	if reads != 1 || inLock != 0 || budgets[len(budgets)-1] != hostIDFillBudget {
		t.Fatalf("ID 읽기 %d번 · 잠금 안에서 %d번 · 기한 %v", reads, inLock, budgets)
	}
	// ID 가 찬 파일에서는 읽지 않는다.
	again := newApp(envOf(r.env("cc-a")), quietLogger(), t.TempDir(), nil)
	again.keepWindowCred(k, again.credScope(), "cc-a", service.SessionResult{Visit: 5})
	if reads != 1 {
		t.Fatalf("ID 가 찬 파일에서 ID 를 읽었다(%d번)", reads)
	}
}

// 이름에 이 창의 pid 표가 든 손상 파일(꼴이 깨짐 · 좌표가 안 맞음)은 덮어쓴다 - 같은 프로세스의 것이라 남의 것일 수 없다. 새 판의 꼴(판이 더
// 높음)과 다른 pid 표의 판별자는 남의 것이라 두고, 열지 못하는 파일도 둔다.
//
// 증표 파일 쪽은 이 시험처럼 새 증표가 와야 닿는다 - 실제 흐름에서는 손상 파일이면 세션 열기가 창 식별 · 증표를 둘 다 빼고 서버가 증표를
// 내지 않으니 덮어쓰기에 닿지 않는다(그 창은 증명을 잃는다, wcred.go 머리 ★). 비콘 쪽은 실제로 닿는다.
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
			fresh.touchConvBeacon("cc-a", true)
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
