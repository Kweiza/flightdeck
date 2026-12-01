package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/store"
)

// probeUpgrade 는 --migrate-first 가 판올림 대기에 거는 migrate 의 사전 판정이다(store.ProbeUpgrade). 시험이 받은 ctx 를 잰다.
var probeUpgrade = store.ProbeUpgrade

// dbEnv 는 원장 자리를 주는 환경 변수다. serve(DefaultDBPath)와 selfcheck 가 같은 이름을 쓴다.
const dbEnv = "FD_DB"

// runSelfcheck 는 `fd selfcheck [--db <경로>] [--migrate-first]` 다. --db 가 비면 FD_DB 를 본다(감시기가 자식에게 그것으로 넘긴다).
//
// **재기동해도 되는가**에만 답한다. 이 명령이 0 을 내면 감시기가 syscall.Exec 로 넘어간다.
// 그래서 여기서 하는 일은 최소여야 한다 — 무엇을 더 볼수록 이 명령 자체가 실패 원인이 된다.
//
// 보는 것 셋:
//  1. 이 바이너리가 실행된다(이 프로세스가 떴다는 것 자체)
//  2. 자기 빌드 좌표를 낸다
//  3. DB 증분 계획이 none 이다(이 판이 그 DB 로 바로 뜬다) - **적용하지 않는다**
//
// ★ 3번의 판정과 문구는 기동 검사(OpenWithLogger)의 것 그대로다(store.OpenRefusal): 기동은 none 이 아닌 계획을 다
// 거절한다. apply(빈 DB) · upgrade(낮은 판)를 통과로 내면 감시기가 새 판으로 넘어간 뒤 그 기동이 「fd migrate 를 먼저
// 돌려라」로 죽는다 - 증분 적용이 기동에서 분리된 뒤로(설계 §7 ①) 그 두 갈래는 「다시 떠도 되는가」에 아니다.
//
// ★ 3번이 강등도 막는다. 옛 바이너리로 되돌리면 DB 버전이 그 바이너리의 SchemaVersion
// 보다 높고, PlanMigration 이 이미 그 경우를 거절로 낸다. 규칙을 새로 만들지 않는다.
//
// ★ 원장 자리는 store 가 가른다(ParseTarget, serve · export 와 같은 함수). Postgres 원장에 붙어서 기동과 같은 판
// 재기(판 + DB 로케일)를 하고, 출력에는 표시값과 store 가 걸러 낸 사유만 싣는다 - 이 출력은 감시기의 거절 사유로
// 로그 · 화면에 그대로 간다. SQLite 원장은 원장 관문이 판 재기 전에 거절한다(기동과 같은 판정).
func runSelfcheck(args []string, env func(string) (string, bool), out io.Writer) int {
	fs := newFlagSet("selfcheck")
	dbPath := fs.String("db", "", "검사할 원장: Postgres 접속 URL(비면 "+dbEnv+", 그것도 비면 기동과 같은 기본 자리)")
	migrateFirst := fs.Bool("migrate-first", false, "up 의 migrate 가 먼저 올릴 판(판올림 대기 - upgrade 계획)도 migrate 와 같은 "+
		"사전 판정(증분 경로 · 키 상한)을 지나면 통과로 낸다. 갱신 스킬이 새 판 자리에서 묻는 자리다 - 자기 갱신(감시기)은 쓰지 않는다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// ★ 원장 자리는 기동(serve)과 같은 함수로 고른다 - --db · FD_DB 가 비면 기본 자리(SQLite)다. 빈 값을 따로 거절하면 기본 자리에
	//   옛 SQLite 원장이 있을 때 기동과 달리 이관 안내가 안 나온다.
	raw := resolveDBPath(env, *dbPath)
	// ★ 판 재기보다 먼저 원장 관문이다(ledgerGate) - 기동이 거절할 원장을 「ok」로 내면 감시기가 그 판으로 넘어간 뒤 기동이 선다.
	if err := ledgerGate(env, raw, strings.TrimSpace(*dbPath) != "", 0); err != nil {
		fmt.Fprintf(out, "selfcheck: 이 판은 이 원장으로 뜨지 않는다 - %s\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	plan, err := store.ProbeMigration(ctx, raw)
	if err != nil {
		fmt.Fprintf(out, "selfcheck: DB 증분 계획을 읽지 못했다: %v\n", err)
		return 1
	}
	// ★ --migrate-first 는 판올림 대기(upgrade)만 더 받는다 - compose 의 up 은 서버보다 migrate 를 먼저 돌려 그 판을 올린다. 빈 DB
	//   (apply) · 거절(reject)은 그대로 선다. 감시기는 이 플래그 없이 부른다: 제자리 재기동에는 migrate 가 앞서지 않는다.
	// ★ 판올림 대기는 실제 migrate 가 원장을 바꾸기 전에 거는 판정(증분 경로 · 로케일 · 인덱스 키 상한)을 같은 함수로 지나야 받는다
	//   (store.ProbeUpgrade) - 「upgrade 라서」 받으면 migrate 가 키 상한에서 설 원장을 통과로 내고, 갱신 사슬이 그 사이 옛 서버를
	//   내린다.
	// ★ 그 판정에는 위 10초 제한을 물려주지 않는다(context.Background) - 실제 migrate(main 의 ctx)에 제한이 없으므로 같은 판정이다.
	//   키 상한 검사는 큰 event 표를 훑으므로, 제한을 물려주면 migrate 가 지날 원장을 이것만 계속 거절한다.
	switch err := store.OpenRefusal(plan); {
	case err != nil && *migrateFirst && plan.Action == store.MigrateUpgrade:
		if perr := probeUpgrade(context.Background(), raw); perr != nil {
			fmt.Fprintf(out, "selfcheck: 이 판의 migrate 가 이 원장을 올리지 않는다 - %s\n", perr)
			return 1
		}
	case err != nil:
		fmt.Fprintf(out, "selfcheck: 이 판으로 DB 를 열면 거절된다 - %s\n", err)
		return 1
	}

	// 계약: 첫 줄에서 감시기가 새 판의 좌표를 읽는다.
	fmt.Fprintf(out, "fd selfcheck ok build=%s\n", buildinfo.Short(buildinfo.Self()))
	fmt.Fprintf(out, "  증분 계획: %s - %s\n", plan.Action, plan.Reason)
	return 0
}
