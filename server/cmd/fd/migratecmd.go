package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// backupDirEnv 는 Postgres 원장의 판올림 전 덤프 자리를 주는 환경 변수다(--backup-dir 가 비었을 때).
const backupDirEnv = "FD_BACKUP_DIR"

// defaultBackupDir 는 배치(compose)가 덤프 볼륨을 붙이는 자리다. 있을 때만 쓴다.
const defaultBackupDir = "/backups"

// resolveBackupDir 는 덤프 자리를 고른다: 플래그 → FD_BACKUP_DIR → 있으면 /backups. 다 없으면 빈 값이고, 그러면
// 덤프가 필요한 판올림은 거절된다(임시 디렉토리로 물러서지 않는다 - 컨테이너가 다시 뜨면 사라지는 덤프는 백업이 아니다).
func resolveBackupDir(env func(string) (string, bool), flag string) string {
	if strings.TrimSpace(flag) != "" {
		return flag
	}
	if v, ok := env(backupDirEnv); ok && strings.TrimSpace(v) != "" {
		return v
	}
	if fi, err := os.Stat(defaultBackupDir); err == nil && fi.IsDir() {
		return defaultBackupDir
	}
	return ""
}

// dumpTimeoutEnv 는 Postgres 원장의 판올림 전 덤프 기한을 주는 환경 변수다(Go 시간 표기, 예: 45m · 2h).
const dumpTimeoutEnv = "FD_DUMP_TIMEOUT"

// resolveDumpTimeout 은 덤프 기한을 읽고 범위를 잰다. 비었으면 0 이고 store 가 기본값(store.DefaultDumpTimeout)을 쓴다.
//
// ★ 못 읽는 값과 0 이하는 거절한다. 기본값으로 물러서면 늘렸다고 믿은 기한이 기본값에서 끊기고, 0 은 「기한 없음」이 아니다 -
// 기한 없는 덤프가 멈추면 업무 쓰기가 끝없이 막힌다.
//
// ★ 범위도 여기서 잰다 - store 의 판정 하나(store.CheckDumpTimeout)를 부른다. 판이 맞는 날 runMigrate 는 실행기를 열지 않고
// 끝나므로, 범위를 실행기에만 맡기면 30ms 같은 값이 그날은 지나고 다음 판올림 날에야 거절된다.
func resolveDumpTimeout(env func(string) (string, bool)) (time.Duration, error) {
	v, ok := env(dumpTimeoutEnv)
	if !ok || strings.TrimSpace(v) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s 를 읽지 못했다(%q) - 45m · 2h 같은 Go 시간 표기의 양수여야 한다(비우면 %s)",
			dumpTimeoutEnv, clip(v, 40), store.DefaultDumpTimeout)
	}
	if err := store.CheckDumpTimeout(d); err != nil {
		return 0, err
	}
	return d, nil
}

// migrateSubcommands 는 `fd migrate` 아래 하위 동사다. 첫 인자가 이 이름이면 판올림 대신 그 동사를 돈다.
var migrateSubcommands = map[string]func(a *App, ctx context.Context, args []string, out io.Writer) int{
	"import-sqlite":    (*App).runImportSQLite,
	"verify":           (*App).runVerifySQLite,
	"backfill-parents": (*App).runBackfillParents,
	"lock-actors":      (*App).runLockActors,
}

// `fd migrate` — 설계 §7 처방 ①·③(적용을 기동에서 분리 · 롤백 명령).
//
// ★ 이 명령이 생기기 전까지 §7 의 처방 셋 중 ②(기동 전 백업)만 구현돼 있었다. 적용이
// store.Open() 안에 있었고 그것이 `fd serve` 기동 경로라, 나쁜 증분은 "서버가 안 뜬다" 로
// 나타났으며 고칠 수단도 같은 바이너리를 다시 띄우는 것뿐이었다.
//
// ★ **판정도 백업도 여기서 다시 하지 않는다.** 전부 store 의 PlanMigration·migrateTo 가 진다.
// 이 파일이 더하는 것은 "누가 언제 부르는가" 와 그 결과를 사람에게 말하는 것뿐이다 —
// 판정을 여기 복제하면 두 벌이 되고, 두 벌은 반드시 표류한다.
//
// 첫 인자가 하위 동사(migrateSubcommands - import-sqlite · verify · backfill-parents · lock-actors)면 판올림 대신 그 동사를 돈다. 플래그 뒤에 남은 위치
// 인자(모르는 동사 · 오타)는 판을 재기 전에 종료 2 로 거절한다 - 남은 인자를 안 보면 `fd migrate backfil-parents` 같은 오타가 판올림을
// 돈다(이 동사를 모르는 옛 판이 그렇게 받는다).
func (a *App) runMigrate(ctx context.Context, args []string, out io.Writer) int {
	if len(args) > 0 {
		if sub, ok := migrateSubcommands[args[0]]; ok {
			return sub(a, ctx, args[1:], out)
		}
	}
	fs := newFlagSet("migrate")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 FD_DB)")
	to := fs.Int("to", 0, "이 판으로 맞춘다: 지금보다 높으면 거기까지만 올리고, 낮으면 인덱스만 더한 판을 기록을 잃지 않고 내린다(0 이면 이 바이너리가 아는 최신)")
	rollback := fs.Bool("rollback", false, "판올림 전 덤프 중 최신 것을 골라 복원 절차를 낸다(살아 있는 원장은 덮지 않는다)")
	backupDir := fs.String("backup-dir", "", "Postgres 판올림 전 덤프 자리(비면 "+backupDirEnv+", 그것도 비면 "+defaultBackupDir+" 가 있을 때 그곳)")
	requireEmpty := fs.Bool("require-empty", false, "원장 행 · 번호를 낸 순번이 하나라도 있으면(빈 원장이 아니면) 판을 바꾸기 전에 선다 - 이관 대상을 깔 때")
	dryRun := fs.Bool("dry-run", false, "--require-empty 와 함께: 빈 원장인지만 같은 판정으로 재고 판을 바꾸지 않는다(잠금도 잡지 않는다) - "+
		"이관이 켜기 전에 섰을 때 앞 실행이 커밋했는지 사본 없이 잰다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		// ★ 원문을 싣지 않는다 - 그 자리에 접속 URL 을 붙여 넣으면 비밀번호가 출력된다. 수와 길이만 낸다.
		fmt.Fprintf(out, "모르는 migrate 하위 동사나 남은 인자(%d 개, 첫 것 %d 바이트) - 아무것도 하지 않는다(하위 동사: %s)\n", fs.NArg(),
			len(fs.Arg(0)), strings.Join(migrateSubcommandNames(), " · "))
		return 2
	}
	if *dryRun && !*requireEmpty {
		fmt.Fprintln(out, "--dry-run 은 --require-empty 와 함께만 쓴다(빈 원장인지 재기) - 아무것도 하지 않는다")
		return 2
	}

	// ★ 둘을 함께 받지 않는다. 어느 쪽인지 알 수 없으므로 아무것도 하지 않는다
	//   (runExport 의 --to-legacy/--judgments 와 같은 규율).
	if *rollback && *to != 0 {
		fmt.Fprintln(out, "--to 와 --rollback 을 함께 줬다 — 어느 쪽인지 알 수 없으므로 아무것도 하지 않는다")
		return 2
	}
	if *rollback && *requireEmpty {
		fmt.Fprintln(out, "--require-empty 와 --rollback 을 함께 줬다 - 되돌리기는 빈 원장을 재지 않는다. 아무것도 하지 않는다")
		return 2
	}

	path := resolveDBPath(a.env, *dbPath)
	shown := store.ParseTarget(path).Shown() // 로그 · 출력에는 이 표시값만 싣는다
	// ★ 원장 관문이 되돌리기 · 판 재기(「이미 맞다」)보다 먼저다(ledgerGate). SQLite 원장은 어느 갈래로도 열지 않는다.
	if err := ledgerGate(a.env, path, strings.TrimSpace(*dbPath) != "", *to); err != nil {
		a.log.Error("적용 거절", "path", shown, "error", err.Error())
		fmt.Fprintf(out, "적용하지 않는다: %s\n", err)
		return 1
	}
	dumps := resolveBackupDir(a.env, *backupDir)

	if *rollback {
		got, err := store.Rollback(ctx, path, dumps)
		if err != nil {
			a.log.Error("되돌리기 실패", "path", shown, "error", err.Error())
			fmt.Fprintf(out, "되돌리기 실패: %s\n", err)
			return 1
		}
		// ★ 살아 있는 DB 를 덮지 않는다. 덤프를 고르고 머리를 잰 것까지가 이 명령이고, 복원은 사람이 서버를
		//   멈추고 스크립트를 돈다 - 그래서 「되돌렸다」라고 쓰지 않는다. 스크립트는 출력의 마지막이다(#!/bin/sh 부터 끝까지
		//   파일로 옮겨 그대로 돌린다).
		fmt.Fprintf(out, "fd migrate --rollback · %s\n\n  덤프: %s\n  아직 되돌리지 않았다. %s\n\n%s\n", shown, got.Backup, got.Steps, got.Script)
		return 0
	}

	// ★ 이 환경의 SQLite 원장 자리에 이관 표지 없는 원장이 남았는지는 위 원장 관문이 이미 쟀다(store.UnmovedSQLiteRefusal) - 판이 맞아
	//   아무것도 안 하는 날에도 잰다(그날 서버가 뜬다).

	target := store.SchemaVersion
	if *to != 0 {
		target = *to
	}
	// ★ 빈 원장 재기는 실행기와 **같은 판정**(store.ProbeEmptyTarget → requireEmptyTarget)을 읽기만 해서 돈다 - 판 · 스키마 · 덤프 · 잠금이
	//   없다. 빈 DB(판 기록 없음)도 빈 원장이다.
	if *dryRun {
		if err := store.ProbeEmptyTarget(ctx, path, target); err != nil {
			fmt.Fprintf(out, "fd migrate · %s\n\n  빈 원장이 아니거나 재지 못했다(판을 바꾸지 않았다): %s\n", shown, err)
			return 1
		}
		fmt.Fprintf(out, "fd migrate · %s\n\n  빈 원장이다(원장 행 · 번호를 낸 순번이 없다, 판 %d 이하) - 판을 바꾸지 않았다\n", shown, target)
		return 0
	}
	// 판이 맞아 아무것도 안 하는 날에도 잰다 - 설정이 틀린 것을 판올림 날에야 알면 늦다.
	dumpTimeout, err := resolveDumpTimeout(a.env)
	if err != nil {
		fmt.Fprintln(out, err)
		return 2
	}

	// ★ 이미 맞으면 **그렇다고 말하고 아무것도 안 한다.** 침묵하면 운영자가 두 번 돌았는지
	//   아닌지 모르고, 그 모호함이 컨테이너의 one-shot 단계에서 재시작마다 되풀이된다.
	// ★ --require-empty 는 판이 맞아도 실행기(store.MigrateWith)로 간다 - 빈 원장인지는 실행기가 잠금 안에서 잰다.
	if plan, err := store.ProbeMigration(ctx, path); err == nil && !*requireEmpty &&
		plan.Action == store.MigrateNone && target == store.SchemaVersion {
		fmt.Fprintf(out, "fd migrate · %s\n\n  이미 맞다: 스키마 %d판\n", shown, store.SchemaVersion)
		return 0
	}

	opt := store.MigrateOptions{Target: target, BackupDir: dumps, DumpTimeout: dumpTimeout, RequireEmpty: *requireEmpty}
	if err := store.MigrateWith(ctx, path, opt, a.log); err != nil {
		a.log.Error("적용 실패", "path", shown, "target", target, "error", err.Error())
		fmt.Fprintf(out, "적용 실패: %s\n", err)
		return 1
	}
	// --to 가 최신보다 낮으면 올렸는지 내렸는지(store.DownSteps) 이 자리는 모른다 - 판만 말한다.
	verb := "올렸다"
	switch {
	case *requireEmpty:
		verb = "빈 원장을 맞췄다"
	case target != store.SchemaVersion:
		verb = "맞췄다"
	}
	fmt.Fprintf(out, "fd migrate · %s\n\n  %s: 스키마 %d판\n", shown, verb, target)
	return 0
}

// migrateSubcommandNames 는 하위 동사 이름을 정렬해 낸다(거절 문구).
func migrateSubcommandNames() []string {
	return slices.Sorted(maps.Keys(migrateSubcommands))
}
