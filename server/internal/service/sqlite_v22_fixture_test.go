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
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/ledger"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// SQLite 원장 판 22 고정본(storetest.SQLiteV22)으로 Postgres 이관 · 원장 바이트 · 검색 · 멱등 재생을 잰다.
//
// ★ 고정본은 SQLite 쓰기 길이 있던 마지막 판(SQLite 쓰기 길이 태그 sqlite-last 와 같은 커밋)이 **실물 쓰기 길**로 만들었다: 실물 HTTP(api 게이트 사슬, 멱등 기록
// 포함) → service → store. 기대값(export/* · search.json · replay.json)도 그 판이 고정본에서 낸 그대로다. 이 판부터 SQLite 쓰기 길이
// 없으므로 고정본과 기대값은 다시 만들지 않는다. 저장소 · 워크트리 자리는 이 기기와 무관한 고정 문자열이다.

// v22ExportedAt 은 기대값 원장 파일의 내보낸 시각이다(ledger.Encode 는 같은 입력에 같은 바이트를 낸다).
const v22ExportedAt = "2026-12-01T00:00:00.000000Z"

// v22SchemaVersion 은 고정본의 판이다. SQLite 판은 여기서 다시 안 오른다 - store.SchemaVersion 을 따라가지 않는다.
const v22SchemaVersion = 22

// v22Repo · v22Worktrees 는 고정본 시나리오의 자리다. 이 기기와 무관한 고정 문자열이다.
const v22Repo = "/srv/fd-fixture/repo"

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

// v22Bench 는 원장 st 위에 고정본 시나리오의 서버를 세운다.
func v22Bench(tb testing.TB, st *store.Store) *restBench {
	tb.Helper()
	return newRESTBenchAt(tb, st, v22Repo, v22Worktrees)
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

// TestSQLiteV22FixtureOnPostgres 는 SQLite 판 22 고정본을 Postgres 로 이관한 원장을 잰다.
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
	// 이관 표 목록(pg.Tables)에서 센다 - 손으로 쓴 목록은 새 표를 놓친다. job 만 비었다: 쓰는 길이 없다(고정본을 만든 시나리오).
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
		if rep, err := store.VerifySQLite(ctx, src, dsn, log); err != nil || !rep.Matched() {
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
