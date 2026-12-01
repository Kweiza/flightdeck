package service_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/ledger"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// SQLite 원장 판 22 고정본(storetest.SQLiteV22)을 만들고, 그것으로 Postgres 이관 · 원장 바이트 · 검색 · 멱등 재생을 잰다.
//
// ★ 고정본은 SQLite 쓰기 길이 있을 때 **실물 쓰기 길**로 만든다: 실물 HTTP(api 게이트 사슬, 멱등 기록 포함) → service → store.
// 손으로 쓴 INSERT 는 서버가 실제로 남기는 행 모양(멱등 기록의 지문 · 응답 본문, 지운 프로젝트가 남긴 발번 최고 번호, 이벤트)을
// 흉내만 낸다. 저장소 · 워크트리 자리는 이 기기와 무관한 고정 문자열이다(디렉토리를 만들지 않는다 - git 자리는 stillGit 이다).
//
// 만들기: FD_REGEN_SQLITE_V22=1 go test ./internal/service -run TestSQLiteV22FixtureMatchesTheWritePath
// 그 밖의 실행은 고정본이 지금 쓰기 길 · 판올림 실행기와 같은 모양인지(스키마 · 표마다 행 수)와, 기대값이 고정본에서 SQLite 가 낸
// 그대로인지를 잰다.

// v22ExportedAt 은 기대값 원장 파일의 내보낸 시각이다(ledger.Encode 는 같은 입력에 같은 바이트를 낸다).
const v22ExportedAt = "2026-12-01T00:00:00.000000Z"

// v22SchemaVersion 은 고정본의 판이다. SQLite 판은 여기서 다시 안 오른다 - store.SchemaVersion 을 따라가지 않는다.
const v22SchemaVersion = 22

// v22Repo · v22Worktrees · v22GoneRepo 는 고정본 시나리오의 자리다. 이 기기와 무관한 고정 문자열이다.
const (
	v22Repo     = "/srv/fd-fixture/repo"
	v22GoneRepo = "/srv/fd-fixture/gone"
)

var v22Worktrees = []string{"/srv/fd-fixture/wt-00", "/srv/fd-fixture/wt-01"}

// v22Queries 는 검색 기대값의 질의다. 한글 · 영문 · 섞인 낱말과 접두를 고루 둔다.
var v22Queries = []string{"고정본", "검색", "lane", "mixed", "레인", "판단", "followup", "마무리"}

// v22Post 는 고정본 요청 하나를 보낸다. 쓰기는 모두 Idempotency-Key 를 단다(restBench.send - 발번 순서가 곧 키다).
func v22Post(tb testing.TB, r *restBench, path string, body, out any) {
	tb.Helper()
	if _, err := r.post(context.Background(), path, body, out); err != nil {
		tb.Fatalf("고정본 시나리오: %v", err)
	}
}

// v22Open 은 세션 하나를 열고 그 id 를 낸다.
func v22Open(tb testing.TB, r *restBench, project, repo, worktree, cc string) string {
	tb.Helper()
	var res struct{ Session struct{ ID string } }
	v22Post(tb, r, "/api/v1/sessions", map[string]any{
		"project": project, "project_path": repo, "machine_id": "fixture-m", "hostname": "fixture",
		"worktree": worktree, "cc_session_id": cc, "label": filepath.Base(worktree),
	}, &res)
	if res.Session.ID == "" {
		tb.Fatal("고정본 시나리오: 세션 id 가 안 왔다")
	}
	return res.Session.ID
}

// v22Acquire 는 빈 랜딩 레인에 줄을 서 차례를 받는다(랜딩 줄 · 자원 점유 행이 하나씩 생긴다).
func v22Acquire(tb testing.TB, r *restBench, project, sess string) {
	tb.Helper()
	var res struct {
		State string `json:"state"`
	}
	v22Post(tb, r, "/api/v1/landing", map[string]any{"project": project, "session_id": sess, "mode": api.LandModeAcquire}, &res)
	if res.State != "turn" {
		tb.Fatalf("고정본 시나리오: 빈 레인인데 차례가 아니다(%q)", res.State)
	}
}

// v22Recommend 는 세션 sess 에 추천을 하나 묻는다(GET items/next - 추천 평가 기록을 남기는 읽기다). 멱등 키가 없는 읽기라
// restBench.send 를 안 거친다 - 키 발번 순서(재생할 요청의 키)를 바꾸지 않는다.
func v22Recommend(tb testing.TB, r *restBench, project, sess string) {
	tb.Helper()
	resp, err := r.http.Get(r.url + "/api/v1/items/next?" + url.Values{"project": {project}, "session_id": {sess}}.Encode())
	if err != nil {
		tb.Fatalf("고정본 시나리오: 추천: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		tb.Fatalf("고정본 시나리오: 추천 → %d: %.300s (%v)", resp.StatusCode, raw, err)
	}
}

// v22Scenario 는 고정본을 만드는 요청들이다. 그중 멱등 기록을 원장에 남기는 쓰기(api.JudgePersistIdempotency)는 만드는 시험이
// 키 · 본문 바이트째 replay.json 에 적어 두고, 재생 시험이 이관한 원장에 그대로 다시 보낸다. 나머지 쓰기(세션 열기 · 선점 · 랜딩)는
// 메모리 표만 쓰므로 재생 대상이 아니다.
func v22Scenario(tb testing.TB, r *restBench) {
	tb.Helper()
	ctx := context.Background()
	post := func(path string, body, out any) {
		tb.Helper()
		v22Post(tb, r, path, body, out)
	}
	open := func(project, repo, worktree, cc string) string {
		tb.Helper()
		return v22Open(tb, r, project, repo, worktree, cc)
	}
	land := func(project, sess, detail string) {
		tb.Helper()
		v22Acquire(tb, r, project, sess)
		post("/api/v1/landing", map[string]any{"project": project, "session_id": sess, "mode": api.LandModeReport,
			"kind": string(model.LandingLeftOK), "detail": detail}, nil)
	}
	p := benchProject

	s0 := open(p, v22Repo, v22Worktrees[0], "cc-fixture-00")
	s1 := open(p, v22Repo, v22Worktrees[1], "cc-fixture-01")
	for _, it := range []map[string]any{
		{"id": "fx-alpha", "title": "고정본 첫 항목", "body": "검색 고정본 본문 - 레인을 탄다", "paths": []string{"server/alpha/"}, "labels": []string{"area:store"}},
		{"id": "fx-beta", "title": "lane mixed 항목", "body": "English body with lane token", "paths": []string{"server/beta.go"}},
		{"id": "fx-gamma", "title": "뒤따르는 항목", "body": "알파 뒤에 온다", "paths": []string{"docs/"}, "after": []map[string]any{{"item": "fx-alpha"}}},
	} {
		it["project"], it["session_id"] = p, s0
		post("/api/v1/items", it, nil)
	}
	v22Recommend(tb, r, p, s1) // 추천 평가 기록(pick_eval) 한 행 - 선점 전이라 후보가 있다
	post("/api/v1/items/fx-alpha/claim", map[string]any{"project": p, "session_id": s0}, nil)
	post("/api/v1/judgments", map[string]any{"project": p, "session_id": s0, "kind": string(model.JudgmentDecision),
		"title": "고정본 판단 하나", "body": "검색 낱말: 고정본 · 판단 · lane", "item_id": "fx-alpha"}, nil)
	post("/api/v1/judgments", map[string]any{"project": p, "session_id": s1, "kind": string(model.JudgmentAsk),
		"title": "mixed 낱말 판단", "body": "혼합 mixed 본문, 레인 대기"}, nil)
	land(p, s0, "고정본 랜딩")
	post("/api/v1/items/fx-alpha/finish", map[string]any{"project": p, "session_id": s0, "outcome": string(model.ItemDone),
		"title": "알파 마무리", "body": "마무리 본문 - followup 하나를 남긴다",
		"followups": []map[string]any{{"id": "fx-delta", "title": "followup 항목", "body": "후속 본문", "paths": []string{"server/delta/"}}},
		"links":     []map[string]any{{"target_kind": "item", "target_id": "fx-gamma"}}}, nil)
	post("/api/v1/items/fx-beta/claim", map[string]any{"project": p, "session_id": s1}, nil)
	post("/api/v1/items/fx-beta/finish", map[string]any{"project": p, "session_id": s1, "outcome": string(model.ItemDropped),
		"title": "베타 접음", "body": "접은 까닭 본문", "close_reason": "고정본에서 접는 갈래"}, nil)
	post("/api/v1/items/fx-gamma/label", map[string]any{"project": p, "session_id": s0, "add": []string{"area:docs"}}, nil)
	post("/api/v1/items/fx-gamma/amend", map[string]any{"project": p, "session_id": s0,
		"title": "뒤따르는 항목(고침)", "reason": "제목을 고친다"}, nil)
	if _, err := r.send(ctx, http.MethodPut, "/api/v1/snapshots/fixture-progress", map[string]any{"project": p,
		"value": "3/5", "method": "manual", "evidence": "고정본 손 판정 근거"}, nil); err != nil {
		tb.Fatalf("고정본 시나리오: %v", err)
	}
	for range 2 { // 발번 두 번 - 재생은 저장된 첫 값(1)을 내야 하고, 다시 처리하면 3 이 나온다
		post("/api/v1/counters/fixture-seq/next", map[string]any{"project": p}, nil)
	}
	if err := r.closeSession(ctx, s1); err != nil {
		tb.Fatalf("고정본 시나리오: %v", err)
	}

	// 지울 프로젝트 - 발번 표(자원 점유 · 랜딩 줄)의 최고 번호를 이 프로젝트가 쥔 채 지운다. 지운 최고 번호는 원장에 행이 없고
	// sqlite_sequence 에만 남는다 - 이관이 그 번호를 다시 내주지 않는지가 여기서 잰다. 항목 · 판단이 있는 프로젝트는 못 지우므로
	// (store.JudgeProjectRemoval) 세션과 랜딩만 둔다.
	g := open("gone", v22GoneRepo, v22GoneRepo, "cc-fixture-gone")
	land("gone", g, "지울 랜딩")
	var removal struct {
		Removed bool   `json:"removed"`
		Refusal string `json:"refusal"`
	}
	post("/api/v1/projects/gone/remove", map[string]any{"reason": "고정본: 지운 발번을 남긴다", "confirm": true}, &removal)
	if !removal.Removed {
		tb.Fatalf("고정본 시나리오: 프로젝트를 못 지웠다(%s)", removal.Refusal)
	}
	v22Accounts(tb, r.st, s0)
}

// v22AccountsAt 은 v22Accounts 가 쓰는 고정 시각이다(만료 · 발급 시각이 고정본에 그대로 남는다).
var v22AccountsAt = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

// v22Accounts 는 공용 토큰 시나리오가 안 타는 표(계정 · 웹 세션 · 초대 · 기기 코드 · 비밀번호 재설정 · 받은편지함 · 신호 · 워크스페이스
// 멤버)를 서버 핸들러가 부르는 그 store 쓰기로 채운다 - 행 모양(해시 칸 · 만료 · 귀속)은 그 함수들이 정한다. 비밀 원값(로그인 코드 ·
// 쿠키 · 초대 · 기기 코드 · 재설정 토큰)은 원장에 해시로만 남고, 기기 이름 · 주소 · 사용자 에이전트는 이 기기와 무관한 고정 문자열이다
// (주소는 문서용 192.0.2.0/24). job 표는 쓰는 길이 없어(schema.sql 의 Tier B) 비어 있다.
func v22Accounts(tb testing.TB, st *store.Store, sess string) {
	tb.Helper()
	ctx := context.Background()
	at := store.At(v22AccountsAt)
	must := func(what string, err error) {
		tb.Helper()
		if err != nil {
			tb.Fatalf("고정본 시나리오: %s: %v", what, err)
		}
	}
	admin, err := st.BootstrapAdmin(ctx, "fx-admin", "고정본 관리자", "", v22AccountsAt)
	must("첫 관리자", err)
	_, err = st.ExchangeLoginCode(ctx, admin.Code, "fixture-agent", at)
	must("로그인 코드 교환(웹 세션)", err)
	by := store.AccountActor(admin.AccountID)
	inv, err := st.CreateInvite(ctx, by, "member", "", at)
	must("초대", err)
	dc, err := st.CreateDeviceCode(ctx, store.DeviceCodeRequest{Name: "fixture-device", IP: "192.0.2.0", Invite: inv.Token}, at)
	must("초대에 묶인 기기 코드", err)
	hash, err := auth.HashPassword("fixture-password")
	must("비밀번호 해시", err)
	member, err := st.AcceptInvite(ctx, store.SignupRequest{Token: inv.Token, Login: "fx-member", DisplayName: "고정본 회원",
		PasswordHash: hash, UserCode: dc.UserCode, UserAgent: "fixture-agent"}, at)
	must("초대 수락(가입 · 기기 승인)", err)
	if !member.Device.Approved {
		tb.Fatalf("고정본 시나리오: 가입이 기기를 승인하지 않았다(%s)", member.DeviceRefusal)
	}
	_, err = st.CreateInvite(ctx, by, "admin", "", at) // 쓰지 않은 초대 하나
	must("남는 초대", err)
	_, err = st.CreateDeviceCode(ctx, store.DeviceCodeRequest{Name: "fixture-pending", IP: "192.0.2.1"}, at) // 승인 안 된 코드
	must("기다리는 기기 코드", err)
	_, err = st.IssueResetLink(ctx, member.AccountID, by, at)
	must("비밀번호 재설정 링크", err)
	must("받은편지함", func() error { _, err := st.PutInbox(ctx, sess, "fixture.sock", "default", v22AccountsAt); return err }())
	must("신호", st.Beat(ctx, sess, model.SignalPrompt, v22AccountsAt))
	must("워크스페이스 멤버", st.ReplaceWorkspaceMembers(ctx, benchProject,
		[]model.WorkspaceMember{{Project: "fx-member-repo", Path: "libs/member"}}, v22AccountsAt))
}

// v22Bench 는 원장 st 위에 고정본 시나리오의 서버를 세운다.
func v22Bench(tb testing.TB, st *store.Store) *restBench {
	tb.Helper()
	return newRESTBenchAt(tb, st, v22Repo, v22Worktrees)
}

// TestSQLiteV22FixtureMatchesTheWritePath 는 고정본이 지금 SQLite 쓰기 길 · 판올림 실행기와 같은 모양인지, 기대값이 고정본에서
// SQLite 판이 낸 그대로인지를 잰다. FD_REGEN_SQLITE_V22=1 이면 고정본과 기대값을 새로 쓴다.
//
// ★ SQLite 쓰기 길이 빠지면 이 시험도 빠진다(그 뒤로 고정본은 바뀌지 않는다). 남는 쪽은 TestSQLiteV22FixtureOnPostgres 다.
func TestSQLiteV22FixtureMatchesTheWritePath(t *testing.T) {
	ctx := context.Background()
	st, path := freshstore.OpenOn(t, freshstore.SQLite, nil)
	r := v22Bench(t, st)
	sent := recordV22(r)
	v22Scenario(t, r)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	fresh := dumpSQLite(t, path)

	// 덤프가 원장을 그대로 옮기는가: 깐 파일을 다시 뜨면 같은 글이어야 한다.
	if again := dumpSQLite(t, storetest.LoadSQLiteDump(t, fresh)); again != fresh {
		t.Fatalf("덤프를 깐 원장을 다시 뜨니 다르다 - 덤프 · 깔기가 무엇을 잃는다:\n%s", firstDiff(fresh, again))
	}

	if os.Getenv("FD_REGEN_SQLITE_V22") == "1" {
		writeV22Fixture(t, fresh, *sent)
	}
	committed := string(storetest.SQLiteV22File(t, "ledger.sql"))
	if got, want := dumpShape(fresh), dumpShape(committed); got != want {
		t.Fatalf("고정본의 모양(스키마 · 표마다 행 수)이 지금 쓰기 길과 다르다 - FD_REGEN_SQLITE_V22=1 로 다시 만들어라:\n%s", firstDiff(want, got))
	}
	// 재생할 요청도 같은 갈래다(본문은 세션 id 가 매번 달라 대조하지 않는다).
	route := func(ss []v22Sent) []string {
		var out []string
		for _, x := range ss {
			out = append(out, x.Key+" "+x.Method+" "+x.Path)
		}
		return out
	}
	if got, want := route(*sent), route(v22Replay(t)); !slices.Equal(got, want) {
		t.Fatalf("재생할 요청(멱등 기록을 남기는 쓰기)의 갈래가 지금 쓰기 길과 다르다 - FD_REGEN_SQLITE_V22=1 로 다시 만들어라:\n고정본 %v\n지금 %v", want, got)
	}

	// 기대값은 고정본에서 SQLite 판이 낸 그대로다.
	src := storetest.SQLiteV22(t)
	files, hits := v22SQLiteOutputs(t, ctx, src)
	for name, b := range files {
		if want := storetest.SQLiteV22File(t, "export/"+name); !bytes.Equal(b, want) {
			t.Errorf("원장 파일 %s 가 기대값과 다르다:\n%s", name, firstDiff(string(want), string(b)))
		}
	}
	if names := storetest.SQLiteV22Names(t, "export"); len(names) != len(files) {
		t.Errorf("기대값 원장 파일이 %d 개다(내보낸 것 %d 개): %v", len(names), len(files), names)
	}
	var want map[string][]string
	if err := json.Unmarshal(storetest.SQLiteV22File(t, "search.json"), &want); err != nil {
		t.Fatal(err)
	}
	for _, q := range v22Queries {
		if !slices.Equal(hits[q], want[q]) {
			t.Errorf("SQLite 검색 %q = %v, 기대값 %v", q, hits[q], want[q])
		}
	}
}

// v22SQLiteOutputs 는 SQLite 원장 src 를 SQLite 판 fd 가 읽은 결과다: 내보낸 원장 파일(이름 → 바이트)과 검색 결과(질의 → 판단 id).
func v22SQLiteOutputs(t *testing.T, ctx context.Context, src string) (map[string][]byte, map[string][]string) {
	t.Helper()
	st, err := store.OpenLedger(ctx, src, quietLogV22())
	if err != nil {
		t.Fatalf("SQLite 원장 읽기 열기: %v", err)
	}
	defer st.Close()
	return v22Outputs(t, ctx, st)
}

// v22Outputs 는 원장 st 에서 내보낸 원장 파일과 검색 결과를 낸다. 엔진과 무관한 같은 길(ReadLedger → Encode, SearchJudgments)이다.
func v22Outputs(t *testing.T, ctx context.Context, st *store.Store) (map[string][]byte, map[string][]string) {
	t.Helper()
	dump, err := st.ReadLedger(ctx)
	if err != nil {
		t.Fatalf("원장 읽기: %v", err)
	}
	files, _, err := ledger.Encode(dump, v22SchemaVersion, v22ExportedAt)
	if err != nil {
		t.Fatalf("원장 인코딩: %v", err)
	}
	hits := map[string][]string{}
	for _, q := range v22Queries {
		js, err := st.SearchJudgments(ctx, benchProject, q, 100)
		if err != nil {
			t.Fatalf("검색 %q: %v", q, err)
		}
		ids := []string{}
		for _, j := range js {
			ids = append(ids, j.ID)
		}
		hits[q] = ids
	}
	return files, hits
}

// writeV22Fixture 는 고정본(덤프)과 기대값(덤프를 깐 원장에서 SQLite 판이 낸 원장 파일 · 검색 결과), 재생할 요청을 storetest 의
// 자리에 쓴다.
func writeV22Fixture(t *testing.T, dump string, sent []v22Sent) {
	t.Helper()
	dir := filepath.Join("..", "store", "storetest", filepath.FromSlash(storetest.SQLiteV22Dir))
	if err := os.RemoveAll(filepath.Join(dir, "export")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "export"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(name)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("ledger.sql", []byte(dump))
	files, hits := v22SQLiteOutputs(t, context.Background(), storetest.LoadSQLiteDump(t, dump))
	for name, b := range files {
		write("export/"+name, b)
	}
	b, err := json.MarshalIndent(hits, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	write("search.json", append(b, '\n'))
	if b, err = json.MarshalIndent(sent, "", "  "); err != nil {
		t.Fatal(err)
	}
	write("replay.json", append(b, '\n'))
	t.Skipf("고정본을 새로 썼다(%s) - 이 실행은 판정하지 않는다(대조는 컴파일된 고정본을 읽는다). FD_REGEN_SQLITE_V22 없이 한 번 더 돌려라", dir)
}

// TestSQLiteV22FixtureOnPostgres 는 SQLite 판 22 고정본을 Postgres 로 이관한 원장을 잰다. SQLite 쓰기 길이 빠져도 남는 시험이다.
//   - 이관 · 대조: 표마다 행 수 · 전 칸 지문이 같다(VerifySQLite), 비지 않은 표가 고정본의 그 표들이다
//   - 지운 최고 번호: 발번 바닥이 고정본의 sqlite_sequence(item_after 는 rowid 최대)와 같고, 그 위로만 새 번호가 난다
//   - 원장 바이트: 내보낸 원장 파일이 SQLite 판이 낸 기대값과 바이트째 같다
//   - 검색: Postgres 검색 결과가 SQLite 전문 검색의 기대값을 다 품는다(낱말 가르기가 달라 더 잡을 수는 있다)
//   - 멱등 재생: 멱등 기록을 남긴 요청들을 같은 키 · 같은 본문으로 다시 보내면 SQLite 가 저장한 응답이 바이트째 돌아오고 원장이 한
//     칸도 안 바뀐다, 같은 키에 바꾼 본문은 409(idempotency_conflict)다
//   - 새 번호: 이관 뒤 새 이벤트 · 랜딩 줄 · 자원 점유 번호가 고정본의 발번 바닥 위다(지운 최고 번호를 다시 안 낸다)
//
// 이관은 시험 PG 의 관리자 접속으로 하고(운영의 import-sqlite 처럼 소유 역할 몫이다), 이관 뒤 읽기 · 재생 · 새 쓰기는 서버처럼 앱 역할
// (pg.AppRole)로 한다 - 관리자 접속은 권한 검사를 건너뛰므로 앱 역할의 권한을 대신 재지 못한다.
func TestSQLiteV22FixtureOnPostgres(t *testing.T) {
	ctx := context.Background()
	log := quietLogV22()
	src := storetest.SQLiteV22(t)
	floors, rows := v22SourceFacts(t, src)

	dsn := freshstore.NewPostgres(t)
	storetest.SettleClients(t, dsn, 0)
	rep, err := store.ImportSQLite(ctx, src, dsn, store.TransferOptions{}, log)
	if err != nil {
		t.Fatalf("고정본 이관 실패: %v", err)
	}
	if !rep.Matched() {
		t.Fatalf("이관 대조가 어긋났다: %+v", rep.Tables)
	}
	for _, c := range rep.Tables {
		if c.Source != rows[c.Table] || c.Target != c.Source {
			t.Errorf("표 %s: 원본 %d 행 · 대상 %d 행, 고정본 %d 행", c.Table, c.Source, c.Target, rows[c.Table])
		}
	}
	// 이관 표 목록(pg.Tables)에서 센다 - 손으로 쓴 목록은 새 표를 놓친다. job 만 비었다: 쓰는 길이 없다(v22Accounts).
	for _, tab := range pg.Tables() {
		if empty := rows[tab.Name] == 0; empty != (tab.Name == "job") {
			t.Errorf("전제가 깨졌다 - 고정본의 %s 가 %d 행이다(job 만 비어야 한다 - 빈 표는 이 시험이 안 본다)", tab.Name, rows[tab.Name])
		}
	}

	t.Run("지운 최고 번호", func(t *testing.T) {
		got := map[string]int64{}
		for _, c := range rep.Sequences {
			got[c.Table] = c.Floor
		}
		deleted := 0
		for table, floor := range floors {
			if got[table] != floor.seq {
				t.Errorf("%s 의 발번 바닥 %d, 고정본 %d", table, got[table], floor.seq)
			}
			if floor.seq > floor.max {
				deleted++
			}
		}
		if deleted == 0 {
			t.Fatalf("전제가 깨졌다 - 고정본에 지운 최고 번호가 하나도 없다: %+v", floors)
		}
	})

	// 이관 뒤의 읽기 · 쓰기는 서버처럼 앱 역할로 한다. 관리자 접속은 권한 검사를 건너뛰어 앱 역할의 빈 권한(표 · 발번 시퀀스)을 못 본다.
	st, err := store.OpenWithLogger(v22AsAppRole(t, dsn), log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var who string
	if err := st.DB().QueryRowContext(ctx, `SELECT current_user`).Scan(&who); err != nil || who != pg.AppRole {
		t.Fatalf("전제가 깨졌다 - 이관 뒤 원장을 %q 로 연다(%v), %s 여야 한다", who, err, pg.AppRole)
	}

	t.Run("원장 바이트와 검색", func(t *testing.T) {
		files, hits := v22Outputs(t, ctx, st)
		names := storetest.SQLiteV22Names(t, "export")
		if len(names) != len(files) {
			t.Errorf("기대값 원장 파일 %d 개, 내보낸 것 %d 개", len(names), len(files))
		}
		for _, name := range names {
			if want := storetest.SQLiteV22File(t, "export/"+name); !bytes.Equal(files[name], want) {
				t.Errorf("Postgres 원장의 %s 가 SQLite 판 바이트와 다르다:\n%s", name, firstDiff(string(want), string(files[name])))
			}
		}
		var want map[string][]string
		if err := json.Unmarshal(storetest.SQLiteV22File(t, "search.json"), &want); err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, q := range v22Queries {
			for _, id := range want[q] {
				found++
				if !slices.Contains(hits[q], id) {
					t.Errorf("검색 %q: SQLite 가 찾은 %s 를 Postgres 가 못 찾는다(Postgres %v)", q, id, hits[q])
				}
			}
		}
		if found == 0 {
			t.Fatal("전제가 깨졌다 - 검색 기대값이 비었다")
		}
	})

	t.Run("멱등 재생", func(t *testing.T) {
		sent := v22Replay(t)
		stored := v22IdemRecords(t, src)
		if len(sent) == 0 || len(sent) != len(stored) {
			t.Fatalf("전제가 깨졌다 - 재생할 요청 %d 개, 고정본의 멱등 기록 %d 개", len(sent), len(stored))
		}
		before := v22TableRows(t, st)
		r := v22Bench(t, st)
		for _, x := range sent {
			want, ok := stored[x.Key]
			if !ok || want.fingerprint != api.Fingerprint(x.Method, x.Path, []byte(x.Body)) {
				t.Fatalf("전제가 깨졌다 - 재생할 요청 %s 가 고정본의 멱등 기록과 짝이 아니다(기록 있음 %v)", x.Key, ok)
			}
			status, body := v22Send(t, r, x.Method, x.Path, x.Key, []byte(x.Body))
			if status != want.status || !bytes.Equal(body, want.body) {
				t.Errorf("%s %s(%s) 재생 = %d %.200s\nSQLite 가 저장한 응답 = %d %.200s", x.Method, x.Path, x.Key,
					status, body, want.status, want.body)
			}
		}

		// 같은 키에 바꾼 본문은 처리하지도 재생하지도 않는다.
		first := sent[0]
		var changed map[string]any
		if err := json.Unmarshal([]byte(first.Body), &changed); err != nil {
			t.Fatal(err)
		}
		changed["title"] = "재생 시험이 바꾼 제목"
		b, err := json.Marshal(changed)
		if err != nil {
			t.Fatal(err)
		}
		if status, body := v22Send(t, r, first.Method, first.Path, first.Key, b); status != http.StatusConflict ||
			!strings.Contains(string(body), `"idempotency_conflict"`) {
			t.Fatalf("같은 키(%s)에 바꾼 본문 = %d %.200s, 409 idempotency_conflict 여야 한다", first.Key, status, body)
		}

		if after := v22TableRows(t, st); !mapsEqual(before, after) {
			t.Fatalf("재생이 원장을 바꿨다 - 저장된 응답 대신 다시 처리했다:\n전 %v\n뒤 %v", before, after)
		}
		storetest.SettleClients(t, dsn, 1) // 열어 둔 st 의 연결만 남긴다
		if rep, err := store.VerifySQLite(ctx, src, dsn, store.VerifyOptions{}, log); err != nil || !rep.Matched() {
			t.Fatalf("재생 뒤 원장이 고정본과 어긋난다: %v %+v", err, rep.Tables)
		}
	})

	t.Run("새 번호는 바닥 위", func(t *testing.T) {
		r := v22Bench(t, st)
		r.keys.Store(1_000_000) // 고정본에 없는 키
		v22Acquire(t, r, benchProject, v22Open(t, r, benchProject, v22Repo, v22Worktrees[1], "cc-after-import"))
		deleted := 0
		for _, table := range []string{"event", "landing_queue", "resource_hold"} {
			var top int64
			if err := st.DB().QueryRowContext(ctx, `SELECT max(id) FROM `+table).Scan(&top); err != nil {
				t.Fatal(err)
			}
			if top <= floors[table].seq {
				t.Errorf("이관 뒤 새 %s 번호 %d 가 고정본의 발번 바닥 %d 위가 아니다", table, top, floors[table].seq)
			}
			if floors[table].seq > floors[table].max {
				deleted++
			}
		}
		if deleted == 0 {
			t.Fatalf("전제가 깨졌다 - 잰 표 중 지운 최고 번호를 가진 것이 없다: %+v", floors)
		}
	})
}

// v22AsAppRole 은 접속 URL dsn 의 세션을 앱 역할(pg.AppRole)로 바꿔 여는 URL 이다(시작 인자 options 의 --role). 시험 PG 관리자는
// 모든 역할의 구성원이라 바꿀 수 있고, 바꾼 뒤의 권한 검사는 앱 역할로 한다. `-c role=…` 꼴은 쓰지 않는다 - 드라이버가 질의 문자열의
// + 를 빈칸으로 풀지 않아 서버가 「+role」을 모르는 설정으로 거절한다.
func v22AsAppRole(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("options", "--role="+pg.AppRole)
	u.RawQuery = q.Encode()
	return u.String()
}

// v22Sent 는 고정본 시나리오가 보낸 쓰기 중 멱등 기록을 원장에 남기는 것 하나다(api.JudgePersistIdempotency). 본문은 보낸 바이트
// 그대로다 - 멱등 지문이 본문 바이트에 걸린다.
type v22Sent struct {
	Key    string `json:"key"`
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body"`
}

// v22Recorder 는 벤치 클라이언트가 보내는 요청 중 멱등 기록을 남기는 쓰기를 적는다. 요청은 바꾸지 않는다(본문은 GetBody 로 읽는다).
type v22Recorder struct {
	base http.RoundTripper
	sent []v22Sent
}

func (rec *v22Recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if api.JudgePersistIdempotency(req.Method, req.URL.Path).Persist {
		if req.GetBody == nil {
			return nil, fmt.Errorf("%s: 본문을 다시 읽을 수 없다", req.URL.Path)
		}
		rc, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		rec.sent = append(rec.sent, v22Sent{Key: req.Header.Get("Idempotency-Key"), Method: req.Method,
			Path: req.URL.Path, Body: string(body)})
	}
	return rec.base.RoundTrip(req)
}

// recordV22 는 벤치 r 의 클라이언트에 v22Recorder 를 끼우고, 적힌 요청 목록을 가리키는 포인터를 낸다. 시나리오는 한 고루틴에서 돈다.
func recordV22(r *restBench) *[]v22Sent {
	c := *r.http
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	rec := &v22Recorder{base: base}
	c.Transport = rec
	r.http = &c
	return &rec.sent
}

// v22Replay 는 고정본의 재생할 요청(replay.json)이다.
func v22Replay(t *testing.T) []v22Sent {
	t.Helper()
	var sent []v22Sent
	if err := json.Unmarshal(storetest.SQLiteV22File(t, "replay.json"), &sent); err != nil {
		t.Fatalf("고정본 replay.json: %v", err)
	}
	return sent
}

// v22IdemRecord 는 SQLite 원장에 저장된 멱등 기록 하나다.
type v22IdemRecord struct {
	fingerprint string
	status      int
	body        []byte
}

// v22IdemRecords 는 SQLite 원장 src 의 멱등 기록을 키별로 직접 읽는다(이관 코드를 거치지 않는다).
func v22IdemRecords(t *testing.T, src string) map[string]v22IdemRecord {
	t.Helper()
	rs, err := openLite(t, src).Query(`SELECT key, fingerprint, status, body FROM idempotency`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[string]v22IdemRecord{}
	for rs.Next() {
		var k string
		var r v22IdemRecord
		if err := rs.Scan(&k, &r.fingerprint, &r.status, &r.body); err != nil {
			t.Fatal(err)
		}
		out[k] = r
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// v22Send 는 키 · 본문 바이트를 정해 요청 하나를 보내고 상태와 응답 본문을 낸다(restBench.send 는 키를 스스로 발번한다).
func v22Send(t *testing.T, r *restBench, method, path, key string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, r.url+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	resp, err := r.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// v22Floor 는 SQLite 원장의 표 하나의 발번 바닥(sqlite_sequence · rowid 최대)과 남은 행의 최대 번호다.
type v22Floor struct{ seq, max int64 }

// v22SourceFacts 는 SQLite 원장 src 에서 발번 바닥과 표마다 행 수를 직접 읽는다(이관 코드를 거치지 않는다).
func v22SourceFacts(t *testing.T, src string) (map[string]v22Floor, map[string]int) {
	t.Helper()
	db := openLite(t, src)
	floors := map[string]v22Floor{}
	seqs := map[string]int64{}
	rs, err := db.Query(`SELECT name, seq FROM sqlite_sequence`)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var n string
		var v int64
		if err := rs.Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		seqs[n] = v
	}
	rs.Close()
	for n, v := range seqs {
		var m sql.NullInt64
		if err := db.QueryRow(`SELECT max(rowid) FROM "` + n + `"`).Scan(&m); err != nil {
			t.Fatal(err)
		}
		floors[n] = v22Floor{seq: v, max: m.Int64}
	}
	var after int64
	if err := db.QueryRow(`SELECT coalesce(max(rowid), 0) FROM item_after`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	floors["item_after"] = v22Floor{seq: after, max: after}
	rows := map[string]int{}
	for _, n := range liteTables(t, db) {
		var c int
		if err := db.QueryRow(`SELECT count(*) FROM "` + n + `"`).Scan(&c); err != nil {
			t.Fatal(err)
		}
		rows[n] = c
	}
	return floors, rows
}

// v22TableRows 는 Postgres 원장의 표마다 행 수다.
func v22TableRows(t *testing.T, st *store.Store) map[string]int {
	t.Helper()
	ctx := context.Background()
	rs, err := st.DB().QueryContext(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rs.Next() {
		var n string
		if err := rs.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	rs.Close()
	out := map[string]int{}
	for _, n := range names {
		var c int
		if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM "`+n+`"`).Scan(&c); err != nil {
			t.Fatal(err)
		}
		out[n] = c
	}
	return out
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func quietLogV22() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// openLite 는 SQLite 파일을 읽기 전용으로 연다.
func openLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// liteTables 는 SQLite 원장의 보통 표 이름이다(sqlite_ 내부 표 · 가상 표 · 가상 표의 그림자 표는 뺀다). 이름순이다.
func liteTables(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rs, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var all []string
	var virtual []string
	for rs.Next() {
		var n, q string
		if err := rs.Scan(&n, &q); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(q, "CREATE VIRTUAL TABLE") {
			virtual = append(virtual, n)
			continue
		}
		all = append(all, n)
	}
	return slices.DeleteFunc(all, func(n string) bool {
		for _, v := range virtual {
			if strings.HasPrefix(n, v+"_") {
				return true
			}
		}
		return false
	})
}

// dumpSQLite 는 SQLite 원장 path 를 다시 깔 수 있는 SQL 글로 뜬다. 같은 원장은 같은 글을 낸다(이름순 · rowid 순).
//
// 순서: 보통 표(CREATE + 행, rowid 를 그대로) → 가상 표(FTS5 외부 내용 - rebuild 로 다시 짓는다) → sqlite_sequence(지운 최고 번호는
// 여기에만 있다) → 색인 · 트리거 · 뷰. 트리거를 행 뒤에 거는 것은 행을 넣을 때 트리거가 다시 돌지 않게 하려는 것이다.
func dumpSQLite(t *testing.T, path string) string {
	t.Helper()
	db := openLite(t, path)
	var b strings.Builder
	b.WriteString("-- flightdeck SQLite 원장 판 22 고정본. 손으로 고치지 마라 - 만든 시험: internal/service/sqlite_v22_fixture_test.go\n")
	b.WriteString("PRAGMA foreign_keys=OFF;\nBEGIN;\n")
	for _, n := range liteTables(t, db) {
		var ddl string
		if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, n).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		b.WriteString(ddl + ";\n")
		dumpRows(t, db, &b, n)
	}
	vs, err := db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'table' AND sql LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for vs.Next() {
		var n, q string
		if err := vs.Scan(&n, &q); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(q, "fts5") || !strings.Contains(q, "content=") {
			t.Fatalf("모르는 가상 표 %s - 외부 내용 FTS5 만 다시 지을 줄 안다: %s", n, q)
		}
		fmt.Fprintf(&b, "%s;\nINSERT INTO \"%s\"(\"%s\") VALUES('rebuild');\n", q, n, n)
	}
	vs.Close()
	b.WriteString("DELETE FROM sqlite_sequence;\n")
	ss, err := db.Query(`SELECT quote(name), seq FROM sqlite_sequence ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for ss.Next() {
		var n string
		var v int64
		if err := ss.Scan(&n, &v); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "INSERT INTO sqlite_sequence(name, seq) VALUES(%s, %d);\n", n, v)
	}
	ss.Close()
	objs, err := db.Query(`SELECT sql FROM sqlite_master WHERE type IN ('index', 'trigger', 'view') AND sql IS NOT NULL ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	for objs.Next() {
		var q string
		if err := objs.Scan(&q); err != nil {
			t.Fatal(err)
		}
		b.WriteString(q + ";\n")
	}
	objs.Close()
	b.WriteString("COMMIT;\n")
	return b.String()
}

// dumpRows 는 표 n 의 행을 INSERT 로 쓴다. 값은 SQLite 의 quote() 가 낸 그대로다. rowid 별칭(INTEGER PRIMARY KEY)이 없는 표는
// rowid 를 함께 적는다 - item_after 의 순서처럼 rowid 가 뜻을 갖는 표가 있다.
func dumpRows(t *testing.T, db *sql.DB, b *strings.Builder, n string) {
	t.Helper()
	rs, err := db.Query(`SELECT name, type, pk FROM pragma_table_info(?) ORDER BY cid`, n)
	if err != nil {
		t.Fatal(err)
	}
	var cols, quoted []string
	pks, alias := 0, false
	for rs.Next() {
		var c, typ string
		var pk int
		if err := rs.Scan(&c, &typ, &pk); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, `"`+c+`"`)
		quoted = append(quoted, `quote("`+c+`")`)
		if pk > 0 {
			pks++
			alias = strings.EqualFold(typ, "INTEGER")
		}
	}
	rs.Close()
	alias = alias && pks == 1
	sel := strings.Join(quoted, ` || ',' || `)
	head := `INSERT INTO "` + n + `"(` + strings.Join(cols, ",") + `) VALUES(`
	if !alias {
		sel = `rowid || ',' || ` + sel
		head = `INSERT INTO "` + n + `"(rowid,` + strings.Join(cols, ",") + `) VALUES(`
	}
	rows, err := db.Query(`SELECT ` + sel + ` FROM "` + n + `" ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		b.WriteString(head + v + ");\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// dumpShape 는 덤프에서 스키마 줄(CREATE)과 표마다 행 수만 남긴다. 값(시각 · ULID)은 실행마다 다르므로 모양만 맞댄다.
func dumpShape(dump string) string {
	counts := map[string]int{}
	var ddl []string
	for _, line := range strings.Split(dump, "\n") {
		switch {
		case strings.HasPrefix(line, "INSERT INTO sqlite_sequence"):
			counts["sqlite_sequence"]++
		case strings.HasPrefix(line, `INSERT INTO "`):
			name := strings.SplitN(strings.TrimPrefix(line, `INSERT INTO "`), `"`, 2)[0]
			counts[name]++
		case strings.HasPrefix(line, "CREATE "):
			ddl = append(ddl, line)
		}
	}
	slices.Sort(ddl)
	var b strings.Builder
	for _, l := range ddl {
		b.WriteString(l + "\n")
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(&b, "rows %s %d\n", n, counts[n])
	}
	return b.String()
}

// firstDiff 는 두 글의 첫 다른 줄을 보인다.
func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			return fmt.Sprintf("%d 번째 줄\n  기대: %.300s\n  실제: %.300s", i+1, a, b)
		}
	}
	return "(줄은 같고 끝 개행만 다르다)"
}
