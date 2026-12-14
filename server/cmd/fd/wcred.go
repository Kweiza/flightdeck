package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 창 증표 파일 - 서버가 이 창(하네스 프로세스)의 첫 띄움에 발급한 증표(fdw_)와 그 증표로 증명한 이 창의 방문 순번(DESIGN 「창 증표와 방문」).
// <상태>/wcred/<기계>-<하네스 pid>-<시작 시각>-<pid 표>.json   wcredFile - 대화 비콘(convs/)과 같은 좌표 · 같은 이름 규칙(window.Key.FileName)
//
// ★ 증표 · 방문은 대화 비콘 파일에 칸을 더하지 않는다. 옛 판 훅이 그 파일을 다시 쓰면 모르는 칸이 사라진다 - 판정 재료는 옛 판이 안 쓰는
//   별도 파일이다. 호스트 판별자(window.Host)만은 두 파일 모두에 싣는다: 그 pid 표(Host.Space)가 좌표의 넷째 축이라 파일 이름에 붙고, 옛 판
//   fd 는 넷째 조각이 붙은 이름을 내용의 좌표와 안 맞는 파일로 보아 읽지도 다시 쓰지도 않는다. 판별자의 부팅 · 이름공간은 파일을 처음 쓸 때
//   정하고 그 뒤 바꾸지 않으며(nextWcred), 빈 ID 만 뒤에 채운다(hostWithID - 좌표 그대로, ID 가 빈 동안은 바뀐 것 없는 응답에서도). 이름이 같은 파일의 판별자가 이 창과 다르면
//   그 파일의 증표를 싣지 않고, 남의 것(foreignWindowFile)은 덮어쓰지 않는다. 손상 파일을 새로 짓는 것은 대화 비콘에서만 실제로 닿는다 - 증표
//   파일이 손상이면 세션 열기가 창 식별 · 증표를 둘 다 빼고(windowProof) 서버는 증명 안 된 띄움에 증표를 다시 내지 않으니, 새로 지을 증표가
//   오지 않는다. 원값을 잃은 창은 어차피 다시 증명할 길이 없어 그 창은 증명을 잃는다(창 수명 동안 손상 파일이 남는다).
// ★ 쓰는 곳은 SessionStart 훅 하나이고 서버에서 **새로 받은** 응답으로만 쓴다(캐시 갈래는 안 쓴다). 응답 캐시에는 증표를 지운 뒤 넣는다
//   (sessionCacheBody) - 원값은 이 파일 밖 어디에도(캐시 · 로그 · 오류 · 아웃박스 · 파일 이름) 남지 않는다.
// ★ 읽는 것은 이 창 좌표의 파일 하나다. 내용의 좌표 · 창 식별이 이 창과 다르면(남의 창 · 손상) 안 읽은 것으로 본다. 증표는 발급한 서버
//   (scope - 경로 접두까지 포함한 기준 URL)가 같을 때만 싣는다 - 다른 서버의 요청에 이 비밀을 실어 보내지 않는다. 토큰은 범위에 넣지 않는다:
//   같은 서버에서의 재로그인 · 재승인(같은 기계의 토큰 교체)이 그 기기의 산 창을 모두 폐기하지 않게 하려는 것이다(다른 기계의 토큰이면 서버에
//   그 (기계, 창) 행이 없어 새로 발급한다 - 보낸 증표는 대조조차 안 된다).
// ★ 판(v)이 2 다: 판 1 파일의 범위는 토큰을 섞은 지문이라 판 2 의 범위와 맞지 않는다. 판이 다른 파일은 「못 읽음 → 둘 다 뺌」이라(폐기 안 함)
//   올린 순간 산 창이 폐기되지 않고, 옛 판 fd 는 판 2 파일을 같은 이유로 안 읽고 안 고친다.
// ★ 끝난 창의 이 파일과 대화 비콘은 한 함수(retireConvWindowAt)가 함께 지운다. 두 파일에는 적은 프로세스의 호스트 판별자(window.Host)를 싣고,
//   끝난 창 훑기는 그것이 이 호스트의 이 부팅 · 이 pid 이름공간일 때만 pid 로 끝을 잰다(scanConvWindows).

const (
	wcredDirName = "wcred"
	wcredV       = 2
	wcredFileMax = 4 << 10
	// wcredVisitsMax 는 파일에 두는 이 창의 방문 수 상한이다(최근 것만).
	wcredVisitsMax = 8
	// wcredLockBudget 은 증표 파일의 읽고-고쳐-쓰기가 폴더 잠금을 기다리는 상한이다.
	wcredLockBudget = 500 * time.Millisecond
	// wcredTempAge 는 쓰다 죽은 임시 파일(증표 원값이 든 .<이름>.tmp-*)을 지우는 나이다 - 쓰는 중인 파일과 겹치지 않게 넉넉히 잡는다.
	wcredTempAge = time.Hour
	// sessionRetryBudget 은 창 식별을 실은 세션 열기의 결과를 모를 때(보낸 뒤 응답을 잃음) 같은 키로 한 번 더 묻는 기한의 상한이다.
	// 훅의 남은 몫이 더 짧으면 그것이다(hookBudgetAt).
	sessionRetryBudget = 2 * time.Second
	// legacyProofSlack 은 옛 이름 증표 파일의 수정 시각을 창이 뜬 시각과 맞댈 때의 여유다(windowProofReadAt): linux 의 벽시계 시작 시각은
	// 초 단위 부팅 시각 + 틱이고 시계 조정에 함께 밀린다. 앞 부팅 파일이 이 여유로 들어오려면 이번 부팅 + 그 틱의 1분 안쪽 직전에 쓰였어야 한다.
	legacyProofSlack = time.Minute
)

// wcredFile 은 창 증표 파일 하나다. 좌표 칸은 파일 이름과 같은 값이어야 읽힌 것이다.
type wcredFile struct {
	V             int    `json:"v"`
	MachineID     string `json:"machine_id"`
	ClaudePID     int    `json:"claude_pid"`
	ClaudeStarted string `json:"claude_started"`
	Window        string `json:"window"`
	// Scope 는 증표를 발급한 서버의 기준 URL 지문이다(credScope).
	Scope  string       `json:"scope"`
	Cred   string       `json:"cred"`
	Visits []wcredVisit `json:"visits,omitempty"`
	// Host 는 이 파일을 처음 적은 프로세스의 호스트 판별자다(window.Host - 없으면 옛 판). 그 pid 표(Space)가 좌표의 넷째 축이고(Key), 끝난 창
	// 훑기(scanConvWindows)가 남의 호스트 · 이름공간 창을 pid 로 재지 않게 하는 재료다.
	Host window.Host `json:"host,omitzero"`
}

// wcredVisit 는 이 창에서 증명한 방문 하나다(대화 cc 와 서버의 방문 순번).
type wcredVisit struct {
	CC    string `json:"cc"`
	Visit int64  `json:"visit"`
}

// Key 는 이 파일이 주장하는 창 좌표다(넷째 축은 판별자의 Space).
func (f wcredFile) Key() window.Key {
	return window.Key{MachineID: f.MachineID, ClaudePID: f.ClaudePID, Started: f.ClaudeStarted, Space: f.Host.Space()}
}

// windowIDOf 는 창 좌표 k 의 창 식별이다("w" + 16진 16자 - 서버의 정규형 judge.WindowIDShape): 하네스 pid · 그 프로세스 시작 시각 · pid 표
// (k.Space - 부팅 · pid 이름공간)의 해시. 채팅 답의 창 식별(turnWindowOf)과 세션 열기의 창 식별이 이 하나로 짓는다. 순수 함수다.
//
// pid 표를 넣는 까닭: 상태 폴더 · 기기 토큰을 함께 쓰는 두 pid 이름공간에서 pid · 시작 틱이 겹치면 두 창이 한 창 식별이 되어, 서버가 뒤
// 창의 띄움을 앞 창의 정상 후계 방문으로 받는다(D1 「같은 창」이 무너진다). pid 표가 빈 좌표(옛 판 파일)는 옛 판과 같은 식별이다 - 옛 판으로
// 뜬 창의 증표 파일을 새 판 agent 가 읽어도 그 창 행과 맞는다.
func windowIDOf(k window.Key) string {
	in := strconv.Itoa(k.ClaudePID) + "\x00" + k.Started
	if k.Space != "" {
		in += "\x00" + k.Space
	}
	sum := sha256.Sum256([]byte(in))
	return "w" + hex.EncodeToString(sum[:])[:16]
}

// credScope 는 증표가 묶인 서버의 지문이다: 정규화한 기준 URL(첨부 허가 목적지와 같은 꼴 - AttachDest: 소문자 origin · 포트 채움 + 끝 / 뗀
// 이스케이프 경로)이다. 같은 origin 에서 경로 접두로 갈린 두 서버를 가르려고 접두를 넣는다(토큰을 빼서 생긴 빈자리). 못 풀면 원문(앞뒤 공백
// 뗌)이다. 순수 함수다.
func credScope(raw string) string {
	sum := sha256.Sum256([]byte(serverBase(raw)))
	return hex.EncodeToString(sum[:])[:16]
}

// serverBase 는 서버 주소 하나의 정규화한 기준 URL 이다(AttachDest 꼴, 못 풀면 앞뒤 공백 뗀 원문). 순수 함수다. 창 증표 범위(credScope)와
// 응답 캐시 범위(CacheScope)가 이 한 규칙으로 서버를 가른다.
func serverBase(raw string) string {
	if base, ok := AttachDest(raw); ok {
		return base
	}
	return strings.TrimSpace(raw)
}

// credScope 는 이 App 의 지금 서버의 증표 범위다.
func (a *App) credScope() string { return credScope(a.cli.URL) }

// readWcred 는 좌표 k 의 증표 파일을 읽는다. found 는 파일이 있었나, ok 는 이 창의 파일로 읽혔나다(판 · 꼴 · 좌표 · 창 식별이 맞음).
// 폴더가 없으면 둘 다 거짓이다.
func (a *App) readWcred(k window.Key) (f wcredFile, found, ok bool) {
	return readWcredIn(agentRoot(a.env, homeDir(a.env)), k)
}

// readWcredIn 은 상태 폴더 root 에서 좌표 k 의 증표 파일을 읽는다(readWcred 의 몸).
func readWcredIn(root string, k window.Key) (f wcredFile, found, ok bool) {
	d, err := openPrivDirExisting(root, wcredDirName)
	if err != nil {
		return wcredFile{}, !errors.Is(err, os.ErrNotExist), false
	}
	defer d.close()
	return readWcredAt(d, k)
}

func readWcredAt(d *privDir, k window.Key) (f wcredFile, found, ok bool) {
	raw, err := d.read(k.FileName(), wcredFileMax)
	if err != nil {
		return wcredFile{}, !errors.Is(err, os.ErrNotExist), false
	}
	if json.Unmarshal(raw, &f) != nil || f.V != wcredV || f.Key() != k || f.Window != windowIDOf(k) || !wcredShape(f.Cred) {
		return wcredFile{}, true, false
	}
	return f, true, true
}

// wcredShape 는 파일의 증표 칸이 창 증표(fdw_) 꼴인가다 - 깨진 값(손 편집)이나 다른 종류의 비밀(기기 토큰 따위)을 window_cred 로 실어 보내지
// 않는다(못 읽은 파일과 같다 - 둘 다 뺌, 서버의 창을 폐기하지 않는다). 빈 증표는 꼴이 틀린 것이다(이 파일은 증표를 받은 뒤에만 쓴다).
func wcredShape(cred string) bool {
	k, ok := auth.KindOf(cred)
	return ok && k == auth.WindowCred
}

// pruneWcredTemps 는 증표 폴더에서 이 기계의 쓰다 죽은 임시 파일(.<이름>.tmp-*, 나이 wcredTempAge 넘음)을 지운다 - 쓰기가 rename 전에
// 죽으면(훅 기한의 SIGKILL 따위) 증표 원값이 0600 임시 파일에 남는다. 이 폴더의 쓰기는 모두 폴더 잠금 아래라 잠금을 잡은 뒤 지운다(남이
// 쓰는 중인 임시 파일과 겹치지 않는다). 실패는 조용히 넘어간다(다음 띄움이 다시 한다). SessionStart 의 가지치기(pruneConvBeacons)가 부른다.
func (a *App) pruneWcredTemps(now time.Time) {
	d, err := openPrivDirExisting(agentRoot(a.env, homeDir(a.env)), wcredDirName)
	if err != nil {
		return
	}
	defer d.close()
	head := "." + window.MachineFilePrefix(a.machine)
	_ = withDirLock(d, wcredLockBudget, func() error {
		names, err := d.names()
		if err != nil {
			return err
		}
		for _, name := range names {
			if !strings.HasPrefix(name, head) || !strings.Contains(name, ".json.tmp-") {
				continue
			}
			if fi, err := d.stat(name); err == nil && fi.Mode().IsRegular() && now.Sub(fi.ModTime()) > wcredTempAge {
				_ = d.remove(name)
			}
		}
		return nil
	})
}

// windowProof 는 좌표 k 의 창이 세션 열기에 실을 창 식별과 증표다.
//   - 좌표가 반쪽: 둘 다 빈 글(창을 못 가렸다 - 서버는 증명 안 된 방문으로 적는다).
//   - 증표 파일 없음: 창 식별만(첫 띄움 - 서버는 창 행이 없으면 발급하고, 있으면 그 창을 폐기한다).
//   - 파일은 있는데 못 읽음 · 다른 판 · 이 창의 것이 아님: 둘 다 빈 글. 이 기기의 일시 읽기 실패 · 새 판 파일로 서버의 창을 폐기하지 않는다.
//   - 다른 서버가 발급한 증표: 창 식별만(그 비밀을 이 요청에 싣지 않는다).
//
// ★ 앞 띄움이 증표를 받지 못했어도(응답을 잃음) 다음 띄움은 창 식별을 싣는다(작음 3 검토). 서버가 그 앞 열기를 반영하지 못했으면 이번에
// 새로 발급받고, 반영했으면 이 창이 폐기된다 - 창 식별을 빼도 이 기기가 모르는 증표로는 그 창을 다시 증명할 길이 없어 얻는 것이 없고, 더
// 흔한 앞 갈래(서버에 안 닿음)에서 창을 잃는다. 응답을 잃은 바로 그 열기는 같은 키로 한 번 더 물어(openSession(retry)) 서버의 재생으로 같은
// 증표를 받는다.
func (a *App) windowProof(k window.Key) (win, cred string) {
	win, f := a.windowProofFile(k)
	return win, f.Cred
}

// windowProofFile 은 windowProof 의 몸이다: 창 식별과, 증표를 실을 수 있으면 그 증표 파일(아니면 영값 - Cred 가 빈 글). 넘겨받기 · 일반
// 선점은 같은 한 번의 읽기에서 방문 목록도 쓴다(takeProof - 증표와 방문 번호가 같은 파일 · 같은 세대에서 온다).
func (a *App) windowProofFile(k window.Key) (win string, f wcredFile) {
	return windowProofAt(agentRoot(a.env, homeDir(a.env)), k, a.credScope())
}

// windowProofAt 은 windowProofFile 의 몸이다: 상태 폴더 root 의 좌표 k 증표 파일을 범위 scope(그 서버의 credScope)로 읽는다. 상주 프로세스(fd
// agent - 서버 항목마다 범위가 다르다)도 이것으로 읽는다.
func windowProofAt(root string, k window.Key, scope string) (win string, f wcredFile) {
	if !k.Valid() {
		return "", wcredFile{}
	}
	win = windowIDOf(k)
	f, found, ok := readWcredIn(root, k)
	switch {
	case !found:
		return win, wcredFile{}
	case !ok:
		return "", wcredFile{}
	case f.Scope != scope:
		return win, wcredFile{}
	}
	return win, f
}

// windowProofReadAt 은 창 파일을 **읽기만** 하는 증명(넘겨받기 · 일반 선점의 표시용 증명 - takeProof)의 몸이다: 좌표 k 의 이름 파일이 있으면
// 그것뿐이고(windowProofAt), 없으면 넷째 조각 없는 옛 이름(옛 판 훅이 적은 파일)을 옛 식별로 읽는다 - 판별자 없는 파일일 때만이다.
//
// ★ 배포 때 열려 있던 창은 훅 · MCP 가 그 창이 뜬 판(옛 판)으로 돌고 Bash 의 fd 는 새 판이라, 새 판 CLI 가 찾는 넷째 조각 이름의 파일이 없다.
// 옛 판 훅은 옛 이름 · 옛 식별(pid 표 없는 windowIDOf)로 서버의 창 행을 세웠으니 그 파일을 옛 식별로 실어야 그 창이 증명된다.
// ★ 쓰는 쪽(훅의 세션 열기 · 종료 훅 · agent)은 물러서지 않는다 - 옛 이름 파일을 새 판이 쓰거나 지우는 길은 없다(지우기는 retireConvWindowAt
// 한 자리, 가지치기 규칙 그대로). 같은 pid · 시작 시각의 다른 pid 이름공간 창이 옛 이름을 함께 쓰는 위험은 옛 판 파일에만 있고 옛 판에도
// 있던 것이다 - 옛 판 창이 사라지고 30일 가지치기가 돌면 끝난다.
// ★ 새 이름 파일이 있으면(못 읽어도) 옛 이름으로 물러나지 않는다 - 새 판 훅이 이 창을 맡은 뒤에는 그 파일만이 이 창의 증표다.
// ★ 옛 이름 파일은 수정 시각이 이 창(하네스 프로세스)이 뜬 시각 launched 뒤일 때만 받는다(legacyProofSlack 여유) - 그 프로세스가 산 동안 쓰인
// 파일만이다. linux 의 시작 시각은 부팅 뒤 틱이라 앞 부팅의 옛 판 창(가지치기 30일까지 남음)이 같은 pid · 틱이면 이름이 겹치는데, 그 파일은
// 이번 부팅 전에 쓰였으니 빠진다. launched 가 영값(시작 시각을 벽시계로 못 옮김)이면 물러서지 않는다.
func windowProofReadAt(root string, k window.Key, scope string, launched time.Time) (win string, f wcredFile) {
	if !k.Valid() || k.Space == "" {
		return windowProofAt(root, k, scope)
	}
	if _, found, _ := readWcredIn(root, k); found {
		return windowProofAt(root, k, scope)
	}
	old := k
	old.Space = ""
	if launched.IsZero() || !wcredWrittenSince(root, old, launched.Add(-legacyProofSlack)) {
		return windowIDOf(k), wcredFile{}
	}
	// 옛 이름 파일은 판별자가 없어야 읽힌다(readWcredAt 의 좌표 대조 - 판별자가 있으면 그 pid 표가 좌표에 붙어 옛 좌표와 안 맞는다).
	if ow, of := windowProofAt(root, old, scope); of.Cred != "" {
		return ow, of
	}
	return windowIDOf(k), wcredFile{}
}

// wcredWrittenSince 는 상태 폴더 root 의 좌표 k 증표 파일이 있고 그 수정 시각이 since 뒤(같음 포함)인가다. 못 읽으면 거짓이다.
func wcredWrittenSince(root string, k window.Key, since time.Time) bool {
	d, err := openPrivDirExisting(root, wcredDirName)
	if err != nil {
		return false
	}
	defer d.close()
	fi, err := d.stat(k.FileName())
	return err == nil && !fi.ModTime().Before(since)
}

// visitOf 는 파일의 방문 목록에서 대화 cc 의 마지막 방문 순번이다(없으면 0). 순수 함수다. 목록은 그 증표 아래의 것뿐이다(증표가 바뀌면
// nextWcred 가 비운다) - 번호는 그 증표와 함께만 뜻이 있다.
func (f wcredFile) visitOf(cc string) int64 {
	if cc == "" {
		return 0
	}
	for i := len(f.Visits) - 1; i >= 0; i-- {
		if f.Visits[i].CC == cc {
			return f.Visits[i].Visit
		}
	}
	return 0
}

// nextWcred 는 앞 파일 prev(ok 가 거짓이면 없음 · 못 읽음)에 세션 열기 응답의 증표 cred · 방문 visit(대화 cc)을 얹은 새 파일과 쓸 것이
// 있나다. h 는 파일을 새로 지을 때 적을 호스트 판별자다(그 pid 표가 좌표 k 의 것이어야 한다). 순수 함수다.
//   - 새 증표: 그것으로 바꾼다. 앞 증표와 다르면(그 창 행이 서버에서 새로 섰다 - 내림 왕복 · 정리) 방문 목록을 비운다. 옛 방문 번호가
//     새 창의 번호와 섞이지 않는다(순번 바닥과 겹치는 두 번째 겹).
//   - 증표 없는 응답: 이 범위의 증표를 이미 들고 있을 때만 방문을 더한다(모르는 증표의 방문은 쓸 데가 없다).
//   - 방문: 마지막 것과 같으면(compact · 같은 대화 재개) 그대로, 아니면 더하고 최근 wcredVisitsMax 개만 둔다.
//   - 판별자: 처음 지을 때 정하고 바꾸지 않는다 - 앞 파일이 있으면(좌표가 같다 = 같은 pid 표) 그 판별자, 없으면 h. 지을 판별자의 pid 표가
//     좌표 k 의 것이 아니면(판별자를 못 읽음 · 다른 이름공간) 쓰지 않는다 - 그 이름의 파일이 다른 창의 증표를 담게 되지 않는다.
func nextWcred(prev wcredFile, ok bool, k window.Key, h window.Host, scope, cred, cc string, visit int64) (wcredFile, bool) {
	next := prev
	switch {
	case cred != "":
		if !ok || prev.Cred != cred || prev.Scope != scope {
			host := h
			if ok {
				host = prev.Host
			}
			if k.Space == "" || host.Space() != k.Space {
				return prev, false
			}
			next = wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started,
				Window: windowIDOf(k), Scope: scope, Cred: cred, Host: host}
		}
	case !ok || prev.Cred == "" || prev.Scope != scope:
		return prev, false
	}
	if visit > 0 && cc != "" {
		v := wcredVisit{CC: cc, Visit: visit}
		if n := len(next.Visits); n == 0 || next.Visits[n-1] != v {
			next.Visits = append(slices.Clone(next.Visits), v)
			if len(next.Visits) > wcredVisitsMax {
				next.Visits = next.Visits[len(next.Visits)-wcredVisitsMax:]
			}
		}
	}
	if ok && next.Cred == prev.Cred && next.Scope == prev.Scope && slices.Equal(next.Visits, prev.Visits) {
		return prev, false
	}
	return next, true
}

// keepWindowCred 는 서버에서 **새로 받은** 세션 열기 응답 res 의 증표 · 방문을 좌표 k 의 증표 파일에 적는다(대화 cc). 폴더 잠금 아래
// 다시 읽고-고쳐-쓴다. 그 이름의 파일이 있는데 이 창의 것으로 안 읽히면 남의 것(foreignWindowFile - 판별자의 pid 표가 다름 · 새 판의 꼴 · 못
// 읽음)은 덮어쓰지 않고, 손상(꼴이 깨짐 · 좌표나 식별이 안 맞음)은 새 증표가 오면 새로 짓는다 - 이름에 이 창의 pid 표가 든 파일은 같은
// 프로세스의 것이라 남의 것일 수 없다. 다만 실제 흐름에서는 새 증표가 오지 않는다(손상 파일이면 windowProof 가 둘 다 빼고 서버는 증명 안 된
// 띄움에 증표를 내지 않는다 - 파일 머리 ★). 적을 때 판별자의 ID 가 비었으면 채운다(hostWithID - 좌표는 그대로, 짧은 기한 fillHostID). ID 읽기(darwin 은 외부 명령)는
// 폴더 잠금 **밖에서** 먼저 하고 잠금 안에서는 읽어 둔 값만 쓴다 - 잠금을 쥔 채 외부 명령을 기다리면 같은 때 다른 창의 증표 쓰기가 잠금
// 기한(wcredLockBudget)을 넘겨 방문을 잃는다. 실패는 로그(Debug)만이다 - 세션을 막지 않는다(그 창은 다음 띄움에서 증명에 실패해 닫힌 쪽이
// 된다). 로그에는 증표를 싣지 않는다.
func (a *App) keepWindowCred(k window.Key, scope, cc string, res service.SessionResult) {
	if !k.Valid() || (res.WindowCred == "" && res.Visit == 0) {
		return
	}
	d, err := openPrivDir(agentRoot(a.env, homeDir(a.env)), wcredDirName)
	if err != nil {
		a.log.Debug("창 증표 폴더를 못 열었다", "reason", "dir_failed")
		return
	}
	defer d.close()
	// 잠금 밖에서 한 번 읽어 둔다: 새로 짓는 판별자는 기본 기한(hostID), 이미 적힌 파일의 빈 ID 채우기는 짧은 기한(fillHostID). ID 가 찬 파일은
	// 읽지 않는다. 이 함수는 SessionStart 만 부른다 - 턴마다의 훅은 ID 를 채우지 않는다(touchConvBeacon).
	switch pre, _, ok := readWcredAt(d, k); {
	case !ok:
		a.hostID()
	case needsHostID(pre.Host):
		a.fillHostID()
	}
	id := a.knownHostID
	err = withDirLock(d, wcredLockBudget, func() error {
		prev, found, ok := readWcredAt(d, k)
		if found && !ok {
			raw, err := d.read(k.FileName(), wcredFileMax)
			if err != nil || foreignWindowFile(raw, wcredV, k) {
				a.log.Debug("이 창 좌표의 증표 파일이 이 창의 것으로 안 읽힌다 - 덮어쓰지 않는다", "reason", "not_this_window")
				return nil
			}
			prev = wcredFile{} // 손상 - 새로 짓는다
		}
		h := prev.Host
		if !ok {
			h = windowHostWith(k, window.Host{}, id)
		}
		next, write := nextWcred(prev, ok, k, h, scope, res.WindowCred, cc, res.Visit)
		// 바뀐 것이 없어도(같은 방문 - compact · 같은 대화 재개) 이 창의 파일에 ID 가 비었고 지금 읽혔으면 채운다(좌표 그대로).
		filled := hostWithID(next.Host, id)
		if !write && (!ok || filled == prev.Host) {
			return nil
		}
		next.Host = filled
		buf, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return d.writeAtomic(k.FileName(), buf)
	})
	if err != nil {
		a.log.Debug("창 증표 파일을 못 적었다", "reason", "write_failed")
	}
}

// foreignWindowFile 은 이 창 좌표 k 의 이름인데 이 창의 것으로 안 읽힌 창 파일 raw(판 curV 의 꼴)가 덮어쓰면 안 되는 남의 것인가다: 판별자가
// 있고 그 pid 표가 k 의 것이 아니거나(다른 부팅 · 이름공간이 적었다), 판이 이 판보다 새것이다(새 판이 쓴 꼴 - 옛 판이 다시 쓰면 모르는 칸을
// 잃는다). 꼴이 깨진 파일 · 판별자 없는 파일 · 좌표나 식별만 안 맞는 파일은 손상이다 - 이름에 이 창의 pid 표가 든 파일은 같은 부팅 · 같은
// 이름공간 · 같은 pid · 같은 시작 시각, 곧 이 프로세스의 것이라 덮어써도 남의 것을 잃지 않는다. 대화 비콘 · 창 증표가 이 하나로 가른다.
// 순수 함수다.
func foreignWindowFile(raw []byte, curV int, k window.Key) bool {
	var p struct {
		V    int         `json:"v"`
		Host window.Host `json:"host"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	return p.V > curV || (p.Host.Marked() && p.Host.Space() != k.Space)
}

// sessionCacheBody 는 세션 열기 응답 raw 에서 창 증표(window_cred)를 뺀 캐시 본문이다. 증표 칸이 없으면 raw 그대로다. 못 풀면 nil 이다
// (캐시하지 않는다 - 증표가 든 본문을 캐시 파일에 남기지 않는다). 순수 함수다.
func sessionCacheBody(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(`"window_cred"`)) {
		return raw
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	delete(m, "window_cred")
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

// convWindowDirs 는 창 좌표 이름(window.Key.FileName)으로 창마다 파일을 두는 폴더와 그 내용에서 좌표 · 호스트 판별자를 읽는 법이다. 끝난
// 창의 파일은 retireConvWindowAt 이 모두 함께 지운다.
var convWindowDirs = []struct {
	name string
	key  func(raw []byte) (window.Key, window.Host, bool)
}{
	{convsDirName, func(raw []byte) (window.Key, window.Host, bool) {
		var b window.ConvBeacon
		err := json.Unmarshal(raw, &b)
		return b.Key(), b.Host, err == nil
	}},
	{wcredDirName, func(raw []byte) (window.Key, window.Host, bool) {
		var f wcredFile
		err := json.Unmarshal(raw, &f)
		return f.Key(), f.Host, err == nil
	}},
}

// retireConvWindowAt 은 상태 폴더 root 에서 끝난 창 k 의 파일(대화 비콘 · 창 증표)을 지운다 - 창 파일 지우기의 한 자리다. 없는 폴더 · 파일은
// 건너뛴다. 부르는 곳은 둘이다: fd agent 가 이 호스트에서 끝을 잰 창의 하네스 프로세스 사라짐을 서버에 알리고 서버가 받은 뒤
// (agent_conv_end.go)와, SessionStart 의 가지치기가 끝난 지 오래된(convRetireAge) 창을 걷을 때(pruneConvBeacons - agent 가 없는 설치의 상한).
// 끝 보고가 이 파일들(증표 · 그 창의 대화)을 재료로 쓰므로 보고 전에 지우면 그 보고는 영영 못 나간다 - 그래서 가지치기는 오래된 창만 걷는다.
func retireConvWindowAt(root string, k window.Key, log *slog.Logger) {
	if !k.Valid() {
		return
	}
	for _, src := range convWindowDirs {
		d, err := openPrivDirExisting(root, src.name)
		if err != nil {
			continue
		}
		if err := d.remove(k.FileName()); err != nil {
			log.Debug("끝난 창 파일을 못 지웠다", "dir", src.name, "error", err.Error())
		}
		d.close()
	}
}
