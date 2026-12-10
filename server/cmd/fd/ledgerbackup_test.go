package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/ledger"
	"github.com/kweiza/flightdeck/internal/ledgermark"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// 산출물 자리는 DB 와 **다른 볼륨**이어야 한다(설계 §7).
func TestLedgerOutDir(t *testing.T) {
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	cases := []struct {
		name      string
		vars      map[string]string
		home      string
		inDataDir bool
		want      ledger.Spot
	}{
		// 정한 자리(FD_LEDGER)만 Named 다 - 표지 없는 옛 백업은 그 자리에서만 이어받는다.
		{"FD_LEDGER 가 이긴다", map[string]string{"FD_LEDGER": "/mnt/backup"}, "/home/u", true, ledger.Spot{Dir: "/mnt/backup", Named: true}},
		{"컨테이너면 /ledger", nil, "/home/u", true, ledger.Spot{Dir: "/ledger"}},
		{"호스트면 홈 아래", nil, "/home/u", false, ledger.Spot{Dir: "/home/u/.flightdeck-ledger"}},
		{"공백은 없는 것으로 본다", map[string]string{"FD_LEDGER": "   "}, "/home/u", false, ledger.Spot{Dir: "/home/u/.flightdeck-ledger"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := LedgerOutDir(env(c.vars), c.home, c.inDataDir); got != c.want {
				t.Errorf("자리가 %+v 다 — %+v 를 기대한다", got, c.want)
			}
		})
	}
	// ★ DB 자리와 같으면 분리가 통째로 무의미하다. 기본값끼리 겹치지 않는 것을 못박는다.
	db := DefaultDBPath(env(nil), "/home/u", true)
	out := LedgerOutDir(env(nil), "/home/u", true)
	if filepath.Dir(db) == out.Dir {
		t.Errorf("원장 자리가 DB 디렉토리와 같다(%s) — 볼륨 하나가 죽으면 둘 다 잃는다", out.Dir)
	}
}

// 안 바뀐 회차는 안 쓴다 — **매니페스트만 다른 것은 '바뀐 것'이 아니다.**
func TestLedgerDataUnchangedIgnoresManifest(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		"judgments.jsonl":   []byte("{\"id\":\"a\"}\n"),
		"machines.jsonl":    []byte("{\"id\":\"m\"}\n"),
		ledger.ManifestName: []byte(`{"exported_at":"1"}`),
	}
	if ledgerDataUnchanged(files, dir) {
		t.Error("빈 자리를 '이미 최신'으로 봤다 — 첫 회차가 통째로 안 돈다")
	}
	if _, err := ledger.Write(files, dir); err != nil {
		t.Fatalf("Write 실패: %v", err)
	}

	// 매니페스트만 다른 회차 — exported_at 은 회차마다 새로 찍힌다.
	next := map[string][]byte{}
	for k, v := range files {
		next[k] = v
	}
	next[ledger.ManifestName] = []byte(`{"exported_at":"2"}`)
	if !ledgerDataUnchanged(next, dir) {
		t.Error("매니페스트만 다른데 '바뀌었다'로 봤다 — 안 바뀐 원장을 매시간 다시 쓰게 된다")
	}

	// 데이터가 다르면 바뀐 것이다.
	next["judgments.jsonl"] = []byte("{\"id\":\"b\"}\n")
	if ledgerDataUnchanged(next, dir) {
		t.Error("데이터가 다른데 '안 바뀌었다'로 봤다 — 새 판단이 백업에 영영 안 들어간다")
	}

	// 파일 하나가 사라지면 바뀐 것이다(반쯤 덮인 자리가 그 모양이다).
	next["judgments.jsonl"] = files["judgments.jsonl"]
	if err := os.Remove(filepath.Join(dir, "machines.jsonl")); err != nil {
		t.Fatalf("파일 제거 실패: %v", err)
	}
	if ledgerDataUnchanged(next, dir) {
		t.Error("파일이 빠진 자리를 '이미 최신'으로 봤다")
	}
}

// 한 회차가 실제로 원장을 낳고, 안 바뀌면 건너뛰고, 판단이 늘면 다시 쓴다.
func TestLedgerBackupOnceWritesThenSkipsThenWrites(t *testing.T) {
	ctx := context.Background()
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, quietLog()) // 운영과 같은 엔진의 빈 원장
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
		t.Fatalf("프로젝트 등록 실패: %v", err)
	}
	if _, err := st.AddJudgment(ctx, model.Judgment{
		Project: "p", Kind: model.JudgmentDecision, Body: "첫 판단",
	}); err != nil {
		t.Fatalf("판단 저장 실패: %v", err)
	}

	out := filepath.Join(t.TempDir(), "ledger")

	_, wrote, err := ledgerBackupOnce(ctx, st, ledger.Spot{Dir: out}, "2026-08-10T00:00:00.000000Z")
	if err != nil {
		t.Fatalf("첫 회차 실패: %v", err)
	}
	if !wrote {
		t.Fatal("첫 회차가 아무것도 안 썼다 — 빈 자리인데 '이미 최신'으로 봤다")
	}
	if !ledger.IsOurOutput(out) {
		t.Fatal("산출물이 우리 원장으로 안 보인다")
	}

	// 같은 DB · 다른 시각 — 데이터가 그대로이므로 건너뛴다.
	_, wrote, err = ledgerBackupOnce(ctx, st, ledger.Spot{Dir: out}, "2026-08-10T01:00:00.000000Z")
	if err != nil {
		t.Fatalf("둘째 회차 실패: %v", err)
	}
	if wrote {
		t.Error("안 바뀐 회차가 다시 썼다 — exported_at 만 흔들려도 매시간 새 세대가 난다")
	}

	// 판단이 늘면 다시 쓴다.
	if _, err := st.AddJudgment(ctx, model.Judgment{
		Project: "p", Kind: model.JudgmentDecision, Body: "둘째 판단",
	}); err != nil {
		t.Fatalf("판단 저장 실패: %v", err)
	}
	_, wrote, err = ledgerBackupOnce(ctx, st, ledger.Spot{Dir: out}, "2026-08-10T02:00:00.000000Z")
	if err != nil {
		t.Fatalf("셋째 회차 실패: %v", err)
	}
	if !wrote {
		t.Fatal("판단이 늘었는데 안 썼다 — 새 판단이 백업에 영영 안 들어간다")
	}
	d, _, err := ledger.Read(out)
	if err != nil {
		t.Fatalf("산출물 되읽기 실패: %v", err)
	}
	if len(d.Judgments) != 2 {
		t.Errorf("산출물의 판단이 %d건 — 2건이어야 한다", len(d.Judgments))
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 잡의 관측이 /healthz 까지 실제로 도착한다
// ─────────────────────────────────────────────────────────────────────────────
//
// ★ 이 시험이 무는 것은 **조립·선 넘기기·화면을 잇는 변환**이다. 앞선 물결이 자동 갱신
// 축에서 정확히 이 자리를 잃었다(2026-08-07 실측): 셋은 각자 잠겨 있었는데 그것들을 잇는
// 변환만 아무 시험에도 안 걸려서, 판정은 살아 있고 값만 안 도착하는 상태가 조용히 났다.

// LastAt 은 "회차 없음"과 "1970년"을 안 접는다.
func TestLedgerBackupStatusOfDoesNotFoldNeverRanIntoEpoch(t *testing.T) {
	got := ledgerBackupStatusOf(ledgerBackupState{route: "/ledger"})
	if !got.Running {
		t.Error("잡이 있는데 Running=false 다 — '배선 안 됨'과 '아직 회차 없음'이 접힌다")
	}
	if got.LastAt != nil {
		t.Errorf("한 회차도 안 돌았는데 시각이 실렸다(%v) — 1970년에 백업한 서버로 보인다", *got.LastAt)
	}
	if got.Route != "/ledger" {
		t.Errorf("산출물 자리가 안 실렸다 — '돌긴 도는데 어디에 쌓이는지 모른다'가 된다: %+v", got)
	}

	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)
	got = ledgerBackupStatusOf(ledgerBackupState{lastAt: at, outcome: "failed", detail: "디스크가 찼다", route: "/ledger"})
	if got.LastAt == nil || !got.LastAt.Equal(at) {
		t.Errorf("회차 시각이 안 실렸다: %+v", got)
	}
	if got.Outcome != "failed" || got.Detail != "디스크가 찼다" {
		t.Errorf("결과와 사유가 안 실렸다: %+v", got)
	}
}

// 회차가 돌면 잡이 그것을 기억하고, 그 값이 API 모양까지 온다.
func TestLedgerBackupJobRemembersItsLastTick(t *testing.T) {
	ctx := context.Background()
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, quietLog()) // 운영과 같은 엔진의 빈 원장
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
		t.Fatalf("프로젝트 등록 실패: %v", err)
	}

	out := filepath.Join(t.TempDir(), "ledger")
	j := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)

	// 아직 안 돌았다.
	if s := ledgerBackupStatusOf(j.State()); s.LastAt != nil || s.Outcome != "" {
		t.Fatalf("한 회차도 안 돌았는데 상태가 차 있다: %+v", s)
	}

	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)
	j.tick(ctx, at)
	s := ledgerBackupStatusOf(j.State())
	if s.Outcome != "wrote" {
		t.Errorf("첫 회차가 %q 다 — 빈 자리라 wrote 여야 한다: %+v", s.Outcome, s)
	}
	if s.LastAt == nil || !s.LastAt.Equal(at) {
		t.Errorf("회차 시각이 안 남았다: %+v", s)
	}

	// 안 바뀐 회차 — unchanged 이고, 그것은 실패가 아니다.
	j.tick(ctx, at.Add(time.Hour))
	if s := ledgerBackupStatusOf(j.State()); s.Outcome != "unchanged" {
		t.Errorf("안 바뀐 회차가 %q 다: %+v", s.Outcome, s)
	}

	// 실패하는 회차 — 자리를 파일로 막으면 MkdirAll 이 죽는다.
	bad := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
		t.Fatalf("픽스처 실패: %v", err)
	}
	j2 := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: bad}, time.Hour)
	j2.tick(ctx, at)
	s2 := ledgerBackupStatusOf(j2.State())
	if s2.Outcome != "failed" {
		t.Errorf("쓰기가 실패했는데 %q 로 남았다 — 조용히 실패하는 자리가 그대로다: %+v", s2.Outcome, s2)
	}
	if strings.TrimSpace(s2.Detail) == "" {
		t.Error("실패인데 사유가 비었다 — 화면이 '무엇이 잘못됐나'를 못 말한다")
	}
}

// 배선이 실제로 걸린다 — 잡이 nil 이면 콜백을 안 달고, 있으면 그 값이 온다.
func TestServeAPIOptionsWiresLedgerBackup(t *testing.T) {
	if serveAPIOptions("tok", 60, quietLog(), authConfig{}, nil, nil, nil, testBoardMount).LedgerBackup != nil {
		t.Error("잡이 없는데 콜백이 달렸다 — api 가 '배선 안 됨'을 못 말하게 된다")
	}
	j := newLedgerBackupJob(quietLog(), nil, ledger.Spot{Dir: "/ledger"}, time.Hour)
	opt := serveAPIOptions("tok", 60, quietLog(), authConfig{}, nil, j, nil, testBoardMount)
	if opt.LedgerBackup == nil {
		t.Fatal("잡이 있는데 콜백이 안 달렸다 — /healthz 가 이 축을 영영 못 낸다")
	}
	if got := opt.LedgerBackup(); !got.Running || got.Route != "/ledger" {
		t.Errorf("콜백이 잡의 상태를 안 나른다: %+v", got)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 세대가 bare 레포에 쌓인다 — 지금 자리는 마지막 한 장만 산다
// ─────────────────────────────────────────────────────────────────────────────

func gitLog(t *testing.T, repo string) []string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir="+repo, "log", "--format=%s", "refs/heads/main").CombinedOutput()
	if err != nil {
		t.Fatalf("git log 실패: %v\n%s", err, out)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// 커밋은 **실제 변경에만** 쌓인다. 안 바뀐 회차는 트리가 같아 커밋이 안 생긴다.
func TestCommitLedgerGenerationOnlyOnRealChange(t *testing.T) {
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), journalRepoName)
	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)

	src := t.TempDir()
	names := []string{"judgments.jsonl", ledger.ManifestName}
	put := func(judgments, manifest string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(src, "judgments.jsonl"), []byte(judgments), 0o600); err != nil {
			t.Fatalf("픽스처 실패: %v", err)
		}
		if err := os.WriteFile(filepath.Join(src, ledger.ManifestName), []byte(manifest), 0o600); err != nil {
			t.Fatalf("픽스처 실패: %v", err)
		}
	}
	put("{\"id\":\"a\"}\n", `{"exported_at":"1"}`)
	committed, err := commitLedgerGeneration(ctx, repo, src, names, at)
	if err != nil {
		t.Fatalf("첫 커밋 실패: %v", err)
	}
	if !committed {
		t.Fatal("첫 세대인데 커밋이 안 생겼다 — 역사가 통째로 안 쌓인다")
	}
	if got := gitLog(t, repo); len(got) != 1 {
		t.Fatalf("커밋이 %d개다: %v", len(got), got)
	}

	// 같은 내용 · 다른 시각 — 트리가 같으므로 안 쌓인다.
	committed, err = commitLedgerGeneration(ctx, repo, src, names, at.Add(time.Hour))
	if err != nil {
		t.Fatalf("둘째 회차 실패: %v", err)
	}
	if committed {
		t.Error("안 바뀐 회차가 커밋을 만들었다 — 매시간 무의미한 커밋이 쌓인다")
	}
	if got := gitLog(t, repo); len(got) != 1 {
		t.Errorf("커밋이 %d개로 늘었다: %v", len(got), got)
	}

	// 내용이 바뀌면 쌓인다. 그리고 **앞 세대가 그대로 살아 있다.**
	put("{\"id\":\"a\"}\n{\"id\":\"b\"}\n", `{"exported_at":"2"}`)
	committed, err = commitLedgerGeneration(ctx, repo, src, names, at.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("셋째 회차 실패: %v", err)
	}
	if !committed {
		t.Fatal("내용이 바뀌었는데 안 쌓였다")
	}
	got := gitLog(t, repo)
	if len(got) != 2 {
		t.Fatalf("커밋이 %d개다 — 2개여야 한다: %v", len(got), got)
	}
	// 앞 세대의 내용을 실제로 다시 꺼낼 수 있다 — 그것이 이 항목의 존재 이유다.
	old, err := exec.Command("git", "--git-dir="+repo, "show", "refs/heads/main~1:judgments.jsonl").Output()
	if err != nil {
		t.Fatalf("앞 세대를 못 꺼냈다: %v", err)
	}
	if string(old) != "{\"id\":\"a\"}\n" {
		t.Errorf("앞 세대의 내용이 다르다: %q", old)
	}
}

// 잡의 회차가 저널까지 민다 — 파일을 안 써도 저널은 시도한다.
func TestLedgerBackupJobPushesToJournalEvenWhenFilesUnchanged(t *testing.T) {
	ctx := context.Background()
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, quietLog()) // 운영과 같은 엔진의 빈 원장
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
		t.Fatalf("프로젝트 등록 실패: %v", err)
	}

	out := filepath.Join(t.TempDir(), "ledger")
	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)

	// ① 먼저 파일만 만들어 둔다 — 이 기능이 붙기 전 판이 정확히 이 모양이다.
	if _, _, err := ledgerBackupOnce(ctx, st, ledger.Spot{Dir: out}, "2026-08-10T04:00:00.000000Z"); err != nil {
		t.Fatalf("사전 회차 실패: %v", err)
	}
	repo := filepath.Join(out, journalRepoName)
	if _, err := os.Stat(repo); !os.IsNotExist(err) {
		t.Fatalf("사전 조건이 깨졌다 — 저널이 이미 있다")
	}

	// ② 잡의 회차 — 파일은 안 바뀌지만(unchanged) 저널은 첫 세대를 쌓아야 한다.
	j := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)
	j.tick(ctx, at)
	s := ledgerBackupStatusOf(j.State())
	if s.Outcome != "unchanged" {
		t.Errorf("파일이 바뀌었다고 봤다: %+v", s)
	}
	if s.Journal != "committed" {
		t.Fatalf("파일이 이미 있는 판에서 저널이 안 쌓였다(%q) — 그 판은 영영 역사를 못 갖는다: %+v",
			s.Journal, s)
	}
	if got := gitLog(t, repo); len(got) != 1 {
		t.Errorf("커밋이 %d개다: %v", len(got), got)
	}

	// ③ 다시 돌면 저널도 unchanged 다.
	j.tick(ctx, at.Add(time.Hour))
	if s := ledgerBackupStatusOf(j.State()); s.Journal != "unchanged" {
		t.Errorf("안 바뀐 회차의 저널이 %q 다: %+v", s.Journal, s)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 원장 백업이 원본을 인코딩한 것과 같은 바이트다
// ─────────────────────────────────────────────────────────────────────────────

// ledgerParityFixture 는 원장 엔진의 정렬 · 글 칸 처리가 드러날 값만 모은 원장이다. 정렬 축(id · (judgment_id, target_kind, target_id) ·
// (project, key))마다 대소문자 · 밑줄 · 공백 · 발음 구별 기호 · 한글을 섞었다 - 언어 규칙 정렬(en_US 등)이면 그 순서가
// 코드포인트 순서와 갈린다. 글 칸에는 NULL 과 빈 글, 이모지 · 줄바꿈 · 탭 · 따옴표 · 역슬래시 · <>& 를 넣었다.
// NUL 은 없다(Postgres text 가 거절하고, 이관 사전 검사가 막는 값이다). 넣는 순서는 일부러 정렬 순서가 아니다.
func ledgerParityFixture() store.LedgerDump {
	s := func(v string) *string { return &v }
	const at = "2026-11-27T01:02:03.000004Z"
	return store.LedgerDump{
		Machines: []store.LedgerMachine{
			{ID: "m-lower", Hostname: "호스트", FirstSeen: at, LastSeen: at},
			{ID: "M-Upper", Hostname: "h\tq\"", FirstSeen: at, LastSeen: at},
		},
		Projects: []store.LedgerProject{
			{ID: "proj-가", Path: "/repo/가", RemoteURL: s(""), DefaultBranch: "main", Config: s(`{"a":"<b>&\"\\n","가":[1,2]}`),
				CreatedAt: at, PinnedAt: s(at)},
			{ID: "Proj", Path: "/repo/P", DefaultBranch: "trunk", ConfigFromSHA: s("abc"), CreatedAt: at, ArchivedAt: s(at)},
		},
		Sessions: []store.LedgerSession{
			{ID: "s_b", Project: "Proj", MachineID: "M-Upper", Worktree: "/w/b", CCSessionID: "cc", Label: s(""),
				State: "blocked", BlockedWhy: s("막힘 🙂\n둘째 줄"), OpenedAt: at, Harness: s("codex")},
			{ID: "S-a", Project: "proj-가", MachineID: "m-lower", Worktree: "/w/a", CCSessionID: "cc", State: "active", OpenedAt: at},
		},
		Judgments: []store.LedgerJudgment{
			{ID: "가", Project: s("proj-가"), SessionID: s("S-a"), At: at, Kind: "decision", Title: s(""), Body: "한글 본문 🙂"},
			{ID: "alpha", At: at, Kind: "now", Body: "프로젝트 없는 판단\r\n\t\"인용\" \\ <>&", Supersedes: s("Zeta")},
			{ID: "ä", Project: s("Proj"), At: at, Kind: "ask", Title: s("ä 제목"), Body: "u+2028   u+2029  "},
			{ID: "_x", Project: s("Proj"), SessionID: s("s_b"), At: at, Kind: "blocked", Body: "밑줄"},
			{ID: "Zeta", Project: s("Proj"), At: at, Kind: "handoff", Title: s("대문자"), Body: "Z"},
			{ID: "a b", Project: s("proj-가"), At: at, Kind: "verified", Body: "공백 id"},
		},
		Links: []store.LedgerLink{
			{JudgmentID: "가", TargetKind: "item", TargetID: "i-b"},
			{JudgmentID: "가", TargetKind: "item", TargetID: "I-a", TargetProject: s("Proj")},
			{JudgmentID: "가", TargetKind: "commit", TargetID: "abc"},
			{JudgmentID: "_x", TargetKind: "session", TargetID: "s_b", TargetProject: s("")},
			{JudgmentID: "Zeta", TargetKind: "job", TargetID: "j"},
		},
		Snapshots: []store.LedgerSnapshot{
			{Project: "proj-가", Key: "키", Value: "값", Method: "command", ComputedAt: at},
			{Project: "Proj", Key: "k", Value: "1", Method: "manual", Evidence: s("근거 \"따옴표\""), InputDigest: s(""), ComputedAt: at},
			{Project: "Proj", Key: "K", Value: "2", Method: "command", InputDigest: s("d"), ComputedAt: at},
			{Project: "Proj", Key: "_k", Value: "3", Method: "command", ComputedAt: at},
		},
	}
}

// sortedLedger 는 원장을 ReadLedger 의 ORDER BY 축으로, 바이트(코드포인트) 순서로 정렬한 사본이다. Go 의 문자열 비교가
// 바이트 비교이고, UTF-8 의 바이트 순서는 코드포인트 순서다.
func sortedLedger(d store.LedgerDump) store.LedgerDump {
	out := store.LedgerDump{
		Machines: slices.Clone(d.Machines), Projects: slices.Clone(d.Projects), Sessions: slices.Clone(d.Sessions),
		Judgments: slices.Clone(d.Judgments), Links: slices.Clone(d.Links), Snapshots: slices.Clone(d.Snapshots),
	}
	slices.SortFunc(out.Machines, func(a, b store.LedgerMachine) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(out.Projects, func(a, b store.LedgerProject) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(out.Sessions, func(a, b store.LedgerSession) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(out.Judgments, func(a, b store.LedgerJudgment) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(out.Links, func(a, b store.LedgerLink) int {
		return cmp.Or(strings.Compare(a.JudgmentID, b.JudgmentID), strings.Compare(a.TargetKind, b.TargetKind),
			strings.Compare(a.TargetID, b.TargetID))
	})
	slices.SortFunc(out.Snapshots, func(a, b store.LedgerSnapshot) int {
		return cmp.Or(strings.Compare(a.Project, b.Project), strings.Compare(a.Key, b.Key))
	})
	return out
}

// TestLedgerBackupBytesMatchTheEncodedSource 는 매시간 원장 백업의 산출물이 원본(정렬한 픽스처)을 직접 인코딩한 것과 같은 바이트인지
// 잰다(재설계 스펙의 U-PG 성공 기준 「판단 원장 JSONL 내보내기 바이트가 SQLite 판과 같다」 - SQLite 판의 인코딩이 이 인코딩이다).
// 원장을 Postgres 에 되쓰고 고정 시각으로 한 회차 돌려, 매니페스트까지 파일마다 바이트를 맞댄다.
//
// ★ 정렬은 코드포인트 순서여야 한다 - Postgres 원장이 언어 규칙 정렬로 만들어지면 정렬 축에서 줄 순서가 갈린다(로케일 관문이
// 기동에서 막는 그 축이다).
func TestLedgerBackupBytesMatchTheEncodedSource(t *testing.T) {
	ctx := context.Background()
	const at = "2026-11-27T05:00:00.000000Z"
	fixture := ledgerParityFixture()
	want, _, err := ledger.Encode(sortedLedger(fixture), store.SchemaVersion, at)
	if err != nil {
		t.Fatalf("원본 인코딩: %v", err)
	}
	if len(want) < 8 {
		t.Fatalf("원장 파일이 %d개다 - 일곱 표 + 매니페스트여야 한다: %v", len(want), slices.Sorted(maps.Keys(want)))
	}

	st, _ := freshstore.OpenOn(t, freshstore.Postgres, quietLog()) // 운영과 같은 엔진의 빈 원장
	if err := st.WriteLedger(ctx, fixture); err != nil {
		t.Fatalf("되쓰기: %v", err)
	}
	dir := t.TempDir()
	if _, wrote, err := ledgerBackupOnce(ctx, st, ledger.Spot{Dir: dir}, at); err != nil || !wrote {
		t.Fatalf("회차: wrote=%v err=%v", wrote, err)
	}
	for _, f := range slices.Sorted(maps.Keys(want)) {
		got, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("산출물 %s 읽기: %v", f, err)
		}
		if !bytes.Equal(got, want[f]) {
			t.Errorf("%s 가 원본을 인코딩한 것과 다르다(원장이 무엇을 잃었거나 정렬이 코드포인트 순서가 아니다).\n"+
				"  산출물: %q\n  원본:   %q", f, got, want[f])
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 컨테이너 밖 serve 가 남의 원장 백업 자리를 덮지 않는다
// ─────────────────────────────────────────────────────────────────────────────

// journalCommits 는 저널 커밋 수다(저널이 없으면 0).
func journalCommits(t *testing.T, out string) int {
	t.Helper()
	repo := filepath.Join(out, journalRepoName)
	if _, err := os.Stat(repo); os.IsNotExist(err) {
		return 0
	}
	return len(gitLog(t, repo))
}

// snapshotDir 는 dir 의 원장 파일 바이트다(저널 · 표지 밖).
func snapshotDir(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = b
	}
	return out
}

// 호스트의 기본 자리(홈 아래)를 운영 원장이 정한 자리(FD_LEDGER=/ledger 를 묶은 그 호스트 자리)로 쓰고 있으면, 다른 원장으로 뜬 serve 의
// 회차는 거기에 한 바이트도 안 쓰고 저널에도 안 쌓으며 회차 실패로 남는다. 운영 원장의 회차는 그대로 돈다. 표지 없는 앞선 백업(이
// 표지가 생기기 전 판)은 정한 자리의 그 원장만 이어받는다 - 기본 자리로 뜬 serve 는 운영보다 먼저 떠도 못 잡는다.
//
// ★ 홈은 스크래치다(HOME · USERPROFILE) - 실제 홈 아래 백업 자리를 읽지도 쓰지도 않는다.
func TestLedgerBackupRefusesAnotherLedgersHomeDir(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	h, err := os.UserHomeDir()
	if err != nil || h != home {
		t.Fatalf("홈이 스크래치가 아니다(%q, %v) - 실제 홈을 건드릴 수 있어 멈춘다", h, err)
	}
	implicit := LedgerOutDir(func(string) (string, bool) { return "", false }, h, false)
	if implicit.Named || !strings.HasPrefix(implicit.Dir, home+string(filepath.Separator)) {
		t.Fatalf("기본 자리 %+v 가 스크래치 홈 밖이거나 정한 자리로 읽혔다", implicit)
	}
	out := implicit.Dir
	named := ledger.Spot{Dir: out, Named: true} // 운영 컨테이너가 FD_LEDGER=/ledger 로 묶은 바로 그 호스트 자리

	open := func(body string) (*store.Store, string) {
		st, url := freshstore.OpenOn(t, freshstore.Postgres, quietLog())
		if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.AddJudgment(ctx, model.Judgment{Project: "p", Kind: model.JudgmentDecision, Body: body}); err != nil {
			t.Fatal(err)
		}
		return st, url
	}
	prod, _ := open("운영 판단")
	other, otherURL := open("시험 판단")
	prodID, _ := prod.LedgerID(ctx)
	otherID, _ := other.LedgerID(ctx)
	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)

	// 표지가 생기기 전 판의 운영 자리: 파일과 저널은 있는데 표지가 없다.
	prodJob := newLedgerBackupJob(quietLog(), prod, named, time.Hour)
	prodJob.tick(ctx, at)
	if s := prodJob.State(); s.outcome != "wrote" || s.journal != "committed" {
		t.Fatalf("운영 첫 회차: %+v", s)
	}
	if err := os.Remove(filepath.Join(out, ledgermark.File)); err != nil {
		t.Fatalf("표지 없는 옛 자리를 만들지 못했다: %v", err)
	}

	refused := func(when string, spot ledger.Spot, want error) {
		t.Helper()
		before, commits := snapshotDir(t, out), journalCommits(t, out)
		j := newLedgerBackupJob(quietLog(), other, spot, time.Hour)
		j.tick(ctx, at.Add(time.Hour))
		s := j.State()
		if s.outcome != "failed" || !strings.Contains(s.detail, want.Error()) {
			t.Errorf("%s: 다른 원장의 회차가 %q(%q) 다 - %q 거절이어야 한다", when, s.outcome, s.detail, want)
		}
		// 처방 문구에 원장 식별 · 접속 URL · DB 이름이 실리지 않는다(/healthz 의 detail 로 나간다).
		dbName := otherURL[strings.LastIndex(otherURL, "/")+1:]
		if i := strings.IndexByte(dbName, '?'); i >= 0 {
			dbName = dbName[:i]
		}
		for _, secret := range []string{prodID, otherID, otherURL, dbName} {
			if secret != "" && strings.Contains(s.detail, secret) {
				t.Errorf("%s: 문구에 %q 가 실렸다: %q", when, secret, s.detail)
			}
		}
		if s.journal != "" {
			t.Errorf("%s: 거절한 회차가 저널을 밀었다(%q)", when, s.journal)
		}
		after := snapshotDir(t, out)
		if !maps.EqualFunc(before, after, bytes.Equal) {
			t.Errorf("%s: 거절한 회차가 자리 파일을 바꿨다: 앞 %v · 뒤 %v", when,
				slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
		}
		if got := journalCommits(t, out); got != commits {
			t.Errorf("%s: 저널 커밋이 %d → %d", when, commits, got)
		}
	}
	refused("표지 없는 운영 자리 · 기본 자리로 뜬 serve", implicit, ledger.ErrImplicit)
	refused("표지 없는 운영 자리 · FD_LEDGER 로 그 자리를 겨눈 serve", named, ledger.ErrForeign)

	// 운영 원장은 제 앞선 백업을 이어받는다(표지를 적고 그대로 돈다).
	prodJob.tick(ctx, at.Add(2*time.Hour))
	if s := prodJob.State(); s.outcome != "unchanged" {
		t.Fatalf("운영이 제 옛 자리를 못 이어받았다: %+v", s)
	}
	mark, err := os.ReadFile(filepath.Join(out, ledgermark.File))
	if err != nil || strings.TrimSpace(string(mark)) != prodID {
		t.Fatalf("이어받은 자리의 표지가 운영 원장 것이 아니다(%q, %v)", mark, err)
	}

	refused("운영 표지가 선 자리 · 기본 자리", implicit, ledger.ErrForeign)
	refused("운영 표지가 선 자리 · 정한 자리", named, ledger.ErrForeign)

	// 운영의 다음 회차는 그대로 쓴다.
	if _, err := prod.AddJudgment(ctx, model.Judgment{Project: "p", Kind: model.JudgmentDecision, Body: "운영 둘째"}); err != nil {
		t.Fatal(err)
	}
	prodJob.tick(ctx, at.Add(3*time.Hour))
	if s := prodJob.State(); s.outcome != "wrote" || s.journal != "committed" {
		t.Fatalf("운영 회차가 막혔다: %+v", s)
	}
}

// spotEntries 는 자리의 항목 이름이다(잠금 파일 밖).
func spotEntries(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		if e.Name() != ledger.LockName {
			names = append(names, e.Name())
		}
	}
	return names
}

// ledgerFixture 는 판단 하나가 든 원장과 빈 백업 자리다.
func ledgerFixture(t *testing.T) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, quietLog())
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddJudgment(ctx, model.Judgment{Project: "p", Kind: model.JudgmentDecision, Body: "판단"}); err != nil {
		t.Fatal(err)
	}
	return st, filepath.Join(t.TempDir(), "ledger")
}

// pauseWith 는 바쁜 자리 앞의 물러나기를 시험의 것으로 바꾼다 - 시간에 기대지 않는다.
func pauseWith(t *testing.T, fn func(context.Context) bool) {
	t.Helper()
	old := ledgerBusyPause
	ledgerBusyPause = fn
	t.Cleanup(func() { ledgerBusyPause = old })
}

// 다른 쓰기(다른 서버의 회차)가 자리의 잠금을 끝내 쥐고 있으면 이 서버의 회차는 정해진 횟수만 물러났다 다시 잰 뒤 건너뛴다 - 자리에
// 한 바이트도 안 쓰고 저널도 안 밀며, 마지막 완료 결과는 그대로 두고 경합 시각 · 연속 건너뜀만 올린다. 잠금이 풀리면 다음 회차가
// 쓰고 연속 건너뜀이 0 으로 돌아간다(마지막 경합 시각은 남는다).
//
// ★ 잠금을 쥔 쪽을 시험이 쥔다 - 시간에 기대지 않는다.
func TestLedgerBackupSkipsWhileSpotLocked(t *testing.T) {
	ctx := context.Background()
	st, out := ledgerFixture(t)
	j := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)
	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)
	pauses := 0
	pauseWith(t, func(context.Context) bool { pauses++; return true })

	release, err := ledger.LockSpot(out)
	if err != nil {
		t.Fatalf("시험이 자리 잠금을 못 잡았다: %v", err)
	}
	j.tick(ctx, at)
	j.tick(ctx, at.Add(time.Hour))
	s := j.State()
	if !s.lastAt.IsZero() || s.outcome != "" || s.journal != "" {
		t.Errorf("잠금을 남이 쥐었는데 회차가 돌았다: %+v", s)
	}
	if !s.contendedAt.Equal(at.Add(time.Hour)) || s.skipped != 2 {
		t.Errorf("경합이 안 남았다(마지막 %v · 연속 %d) - %v · 2 여야 한다", s.contendedAt, s.skipped, at.Add(time.Hour))
	}
	if pauses != 2*ledgerBusyRetries {
		t.Errorf("물러난 수가 %d 다 - 회차마다 %d 번이어야 한다(영원히 기다리지도, 바로 포기하지도 않는다)", pauses, ledgerBusyRetries)
	}
	if got := spotEntries(t, out); len(got) != 0 {
		t.Errorf("잠금을 남이 쥐었는데 자리에 썼다: %v", got)
	}
	api := ledgerBackupStatusOf(s)
	if api.ContendedAt == nil || !api.ContendedAt.Equal(at.Add(time.Hour)) || api.Skipped != 2 || api.LastAt != nil {
		t.Errorf("경합이 API 모양까지 안 왔다: %+v", api)
	}
	release()

	j.tick(ctx, at.Add(2*time.Hour))
	s = j.State()
	if s.outcome != "wrote" || s.journal != "committed" {
		t.Errorf("잠금이 풀린 뒤 회차가 안 썼다: %+v", s)
	}
	if s.skipped != 0 || !s.contendedAt.Equal(at.Add(time.Hour)) {
		t.Errorf("잠금을 잡은 회차 뒤 경합 칸이 %v · %d 다 - 마지막 경합은 남고 연속 건너뜀은 0 이어야 한다", s.contendedAt, s.skipped)
	}
	if journalCommits(t, out) != 1 {
		t.Errorf("저널 커밋이 %d 다 - 1 이어야 한다", journalCommits(t, out))
	}
	// 회차가 끝나면 잠금을 놓는다 - 다음 쓰기(다른 서버)가 잡을 수 있다.
	again, err := ledger.LockSpot(out)
	if err != nil {
		t.Fatalf("회차가 끝났는데 잠금이 안 풀렸다: %v", err)
	}
	again()
}

// 남의 회차가 짧게 겹친 것이면 물러난 사이에 풀리고, 이 회차가 그 안에서 잠금을 잡아 쓴다 - 건너뜀으로 안 센다.
func TestLedgerBackupRetriesBusySpotWithinTheRound(t *testing.T) {
	ctx := context.Background()
	st, out := ledgerFixture(t)
	j := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)
	release, err := ledger.LockSpot(out)
	if err != nil {
		t.Fatal(err)
	}
	pauseWith(t, func(context.Context) bool { release(); return true }) // 물러난 사이에 남의 회차가 끝난다
	j.tick(ctx, time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC))
	if s := j.State(); s.outcome != "wrote" || s.skipped != 0 || !s.contendedAt.IsZero() {
		t.Errorf("물러난 뒤 다시 잰 잠금으로 안 썼다: %+v", s)
	}
}

// 경합 칸은 완료 결과와 따로 화면에 온다 - 연속 건너뜀이 있으면 「지금 자리를 못 잡고 있다」를, 없으면 마지막 경합 시각만 낸다.
func TestLedgerBackupLinesShowContentionApart(t *testing.T) {
	var h healthzResponse
	h.LedgerBackup.Running = true
	h.LedgerBackup.LastAt = "2026-08-10T04:00:00Z"
	h.LedgerBackup.Outcome = "wrote"
	if got := strings.Join(ledgerBackupLines(h), "\n"); strings.Contains(got, "자리 경합") {
		t.Errorf("경합이 없는데 경합 줄이 났다: %s", got)
	}
	h.LedgerBackup.ContendedAt = "2026-08-10T06:00:00Z"
	h.LedgerBackup.Skipped = 2
	got := strings.Join(ledgerBackupLines(h), "\n")
	for _, want := range []string{"떴다", "2026-08-10T04:00:00Z", "자리 경합", "연속 2회 건너뜀", "2026-08-10T06:00:00Z"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q 가 없다: %s", want, got)
		}
	}
	h.LedgerBackup.Skipped = 0
	if got := strings.Join(ledgerBackupLines(h), "\n"); !strings.Contains(got, "자리 경합: 마지막 2026-08-10T06:00:00Z") || strings.Contains(got, "건너뜀") {
		t.Errorf("지난 경합 줄이 틀렸다: %s", got)
	}
	// 첫 회차가 끝나기 전에 건너뛰었어도 보인다.
	h.LedgerBackup.LastAt, h.LedgerBackup.Outcome, h.LedgerBackup.Skipped = "", "", 1
	if got := strings.Join(ledgerBackupLines(h), "\n"); !strings.Contains(got, "첫 회차가 안 끝났다") || !strings.Contains(got, "연속 1회 건너뜀") {
		t.Errorf("첫 회차 전 경합이 안 보인다: %s", got)
	}
}

// 첫 서버의 회차를 쓰기 직전과 저널 ref 갱신 직전에 각각 멈춰 둔 동안, 같은 자리를 쓰는 두 번째 서버의 회차는 건너뛴다. 멈춘 회차를
// 놓으면 그것은 끝까지 쓴다.
func TestLedgerBackupSecondRoundSkipsWhileFirstIsMidRound(t *testing.T) {
	for _, stop := range []struct {
		name string
		hook *func()
	}{
		{"쓰기 직전", &beforeLedgerWrite},
		{"저널 ref 갱신 직전", &beforeJournalRef},
	} {
		t.Run(stop.name, func(t *testing.T) {
			ctx := context.Background()
			st, out := ledgerFixture(t)
			one := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)
			second := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)
			pauseWith(t, func(context.Context) bool { return true })

			// 첫 호출(첫 회차)만 멈춘다. 뒤 호출은 그냥 지난다 - 잠금이 빠진 판에서 두 번째 회차가 갈고리에 같이 막혀 시험이
			// 빨개지지 않고 멈추는 일이 없다.
			reached, resume := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			*stop.hook = func() {
				if first.CompareAndSwap(false, true) {
					close(reached)
					<-resume
				}
			}
			t.Cleanup(func() { *stop.hook = nil })

			done := make(chan struct{})
			at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)
			go func() { defer close(done); one.tick(ctx, at) }()
			<-reached

			second.tick(ctx, at)
			if s := second.State(); s.skipped != 1 || !s.lastAt.IsZero() {
				t.Errorf("첫 회차가 자리를 쥔 동안 두 번째 회차가 건너뛰지 않았다: %+v", s)
			}
			close(resume)
			<-done
			if s := one.State(); s.outcome != "wrote" || s.journal != "committed" {
				t.Errorf("멈췄던 첫 회차가 끝까지 못 썼다: %+v", s)
			}
			if n := journalCommits(t, out); n != 1 {
				t.Errorf("저널 커밋이 %d 다 - 1 이어야 한다", n)
			}
		})
	}
}

// 저널 ref 는 읽었던 부모를 옛 값으로 맞대고 옮긴다 - 늦게 착지한 옛 서버의 갱신이 그 사이 쌓인 세대를 되돌리지 않는다. 첫 커밋은
// ref 가 없을 때만 된다.
func TestCommitLedgerGenerationRefusesStaleRef(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC)
	names := []string{"judgments.jsonl", ledger.ManifestName}
	put := func(t *testing.T, src, body string) {
		t.Helper()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(src, n), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	head := func(t *testing.T, repo string) string {
		t.Helper()
		b, err := exec.Command("git", "--git-dir="+repo, "rev-parse", "refs/heads/main").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	// race 는 ref 를 옮기기 직전에 「다른 서버」가 다른 커밋을 쌓게 한다 - 이 회차가 읽은 부모는 이미 낡았다.
	race := func(t *testing.T, repo, src string) string {
		t.Helper()
		var theirs string
		beforeJournalRef = func() {
			beforeJournalRef = nil
			other := t.TempDir()
			put(t, other, "남의 세대")
			if _, err := commitLedgerGeneration(ctx, repo, other, names, at.Add(time.Minute)); err != nil {
				t.Fatalf("다른 서버의 커밋 실패: %v", err)
			}
			theirs = head(t, repo)
		}
		t.Cleanup(func() { beforeJournalRef = nil })
		if committed, err := commitLedgerGeneration(ctx, repo, src, names, at); err == nil || committed {
			t.Fatalf("낡은 부모로 ref 를 옮겼다(committed=%v, err=%v)", committed, err)
		}
		return theirs
	}

	t.Run("첫 커밋 - ref 가 생긴 뒤면 거절", func(t *testing.T) {
		repo, src := filepath.Join(t.TempDir(), journalRepoName), t.TempDir()
		put(t, src, "내 세대")
		theirs := race(t, repo, src)
		if got := head(t, repo); got != theirs {
			t.Errorf("ref 가 %s 다 - 다른 서버의 세대 %s 가 남아야 한다", got, theirs)
		}
	})
	t.Run("다음 커밋 - 부모가 바뀌었으면 거절", func(t *testing.T) {
		repo, src := filepath.Join(t.TempDir(), journalRepoName), t.TempDir()
		put(t, src, "첫 세대")
		if _, err := commitLedgerGeneration(ctx, repo, src, names, at); err != nil {
			t.Fatal(err)
		}
		put(t, src, "내 둘째 세대")
		theirs := race(t, repo, src)
		if got := head(t, repo); got != theirs {
			t.Errorf("ref 가 %s 다 - 다른 서버의 세대 %s 가 남아야 한다", got, theirs)
		}
		if n := len(gitLog(t, repo)); n != 2 {
			t.Errorf("저널 커밋이 %d 다 - 첫 세대 위에 다른 서버의 세대 하나여야 한다", n)
		}
	})
}

// errLockLostForTest 는 문맥을 끊은 사유다 - 회차가 context.Canceled 가 아니라 이 사유를 남겨야 한다.
var errLockLostForTest = errors.New("시험: 서버 잠금을 잃었다")

// 원장을 읽은 뒤 쓰기 전에 문맥이 끊기면(서버 잠금을 잃었다) 회차는 자리를 안 덮고 실패로 남으며, 반쯤 쓴 파일 · 임시 파일 · 저널
// 커밋을 남기지 않는다. 이미 시작한 ledger.Write 는 끝까지 가지만 파일마다 tmp → rename 이다(write_test.go 가 단마다 잰다).
func TestLedgerBackupStopsBeforeWriteWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, quietLog())
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "ledger")
	j := newLedgerBackupJob(quietLog(), st, ledger.Spot{Dir: out}, time.Hour)

	beforeLedgerWrite = func() { cancel(errLockLostForTest) }
	t.Cleanup(func() { beforeLedgerWrite = nil })
	j.tick(ctx, time.Date(2026, 8, 10, 4, 0, 0, 0, time.UTC))

	s := j.State()
	if s.outcome != "failed" || !strings.Contains(s.detail, errLockLostForTest.Error()) {
		t.Errorf("문맥이 끊긴 회차가 %q(%q) 다 - 문맥 끊김 실패여야 한다", s.outcome, s.detail)
	}
	if s.journal != "" {
		t.Errorf("쓰지 않은 회차가 저널을 밀었다(%q)", s.journal)
	}
	for _, n := range spotEntries(t, out) {
		if n != ledgermark.File {
			t.Errorf("문맥이 끊긴 회차가 자리에 %q 를 남겼다", n)
		}
	}
}

// `fd export --judgments` 도 서버 백업과 같은 자리 잠금을 거친다 - 잠금을 남이 쥔 동안은 한 줄로 거절하고 자리에 안 쓰며, 풀리면 쓴다.
func TestExportJudgmentsRefusesWhileSpotLocked(t *testing.T) {
	h := newHarness(t)
	h.closeStore()
	defer h.openStore()

	outDir := filepath.Join(t.TempDir(), "ledger-out")
	release, err := ledger.LockSpot(outDir)
	if err != nil {
		t.Fatal(err)
	}
	rc, out := h.run("", "export", "--judgments", "--out", outDir, "--db", h.db)
	if rc == 0 {
		t.Fatalf("잠금을 남이 쥐었는데 내보냈다: %s", out)
	}
	mustContain(t, "바쁜 자리 거절", out, "[busy]")
	if got := spotEntries(t, outDir); len(got) != 0 {
		t.Errorf("잠금을 남이 쥐었는데 자리에 썼다: %v", got)
	}
	release()

	if rc, out := h.run("", "export", "--judgments", "--out", outDir, "--db", h.db); rc != 0 {
		t.Fatalf("잠금이 풀린 뒤 내보내기 실패(rc=%d): %s", rc, out)
	}
	if !ledger.IsOurOutput(outDir) {
		t.Error("잠금이 풀린 뒤 내보낸 자리가 원장 산출물이 아니다")
	}
}

// 자리 표지가 다른 원장의 것이면 --force 로도 안 쓴다 - 그 자리는 다른 원장의 백업이다.
func TestExportJudgmentsRefusesForeignMarkerEvenWithForce(t *testing.T) {
	h := newHarness(t)
	h.closeStore()
	defer h.openStore()

	outDir := filepath.Join(t.TempDir(), "ledger-out")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ledgermark.Create(outDir, "OTHER-LEDGER"); err != nil {
		t.Fatal(err)
	}
	before := snapshotDir(t, outDir)
	rc, out := h.run("", "export", "--judgments", "--force", "--out", outDir, "--db", h.db)
	if rc == 0 {
		t.Fatalf("다른 원장의 표지가 선 자리에 --force 로 내보냈다: %s", out)
	}
	mustContain(t, "다른 원장 거절", out, "[foreign]", ledgermark.File)
	after := snapshotDir(t, outDir)
	delete(after, ledger.LockName)
	if !maps.EqualFunc(before, after, bytes.Equal) {
		t.Errorf("거절했는데 자리 파일이 바뀌었다: 앞 %v · 뒤 %v", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
}
