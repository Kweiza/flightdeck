package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/ledger"
	"github.com/kweiza/flightdeck/internal/ledgermark"
	"github.com/kweiza/flightdeck/internal/legacy"
	"github.com/kweiza/flightdeck/internal/nulesc"
	"github.com/kweiza/flightdeck/internal/store"
)

// `fd import` · `fd export --to-legacy` — 이관과 공존(설계 §9).
//
// ★ 이 둘은 **REST 를 치지 않고 DB 를 직접 연다.** 다른 클라이언트 명령과 다른 이유:
// 이관은 수만 행을 한 트랜잭션에 넣는 일회성 관리 조작이고, 되돌리기가
// "DB 파일 삭제 + 재실행"이라 서버와 같은 파일을 봐야 그 되돌리기가 성립한다.
// HTTP 로 쪼개 보내면 중간에 끊겼을 때 무엇이 들어갔는지가 원본과 DB 어디에도 안 남는다.
//
// ★ **원본에는 한 바이트도 쓰지 않는다.** 두 레포에서 살아 있는 병렬 세션이 일하고 있고,
// 원본을 안 건드리는 것이 위 되돌리기가 성립하는 유일한 근거다.

// resolveDBPath 는 --db 플래그와 환경에서 DB 자리를 정한다. serve 와 같은 규칙이다.
//
// ★ openDB 와 runMigrate 가 나눠 쓴다. 두 벌로 두면 `fd migrate` 가 올린 DB 와 이관이 여는
// DB 가 갈리는데, 그 어긋남은 "적용했다는데 서버가 못 연다" 로만 나타나고 원인이 안 보인다.
//
// ★ 플래그 값은 **다듬지 않고** 낸다. 공백만 있으면 빈 것으로 볼 뿐이다. 접속 URL 의 앞뒤 공백은
// store.ParseTarget 이 가를 때 뺀다. SQLite 파일 이름의 공백(`--db 'fd.db '`)은 이름이라, 여기서 빼면 두 파일이
// 다 있을 때 오류 없이 다른 원장을 연다.
//
// ★ 홈은 env 의 HOME 이다(homeDir). 프로세스 환경(os.UserHomeDir)을 읽으면 가짜 HOME 을 준 시험이 사용자의 진짜 원장 자리를 본다.
func resolveDBPath(env func(string) (string, bool), dbFlag string) string {
	if strings.TrimSpace(dbFlag) != "" {
		return dbFlag
	}
	return DefaultDBPath(env, homeDir(env), dataVolume())
}

// sqliteLedgerPath 는 FD_DB 를 빼고 고른 이 환경의 SQLite 원장 자리다(resolveDBPath 와 같은 홈 · 볼륨). 컨테이너면 /data/fd.db 다.
func sqliteLedgerPath(env func(string) (string, bool)) string {
	return defaultSQLitePath(homeDir(env), dataVolume())
}

// dataVolume 은 컨테이너의 원장 볼륨(/data)이 붙었는가다(DefaultDBPath 의 축).
func dataVolume() bool {
	_, err := os.Stat("/data")
	return err == nil
}

// openDB 는 이관용으로 DB 를 연다. serve 와 같은 자리를 고른다.
//
// ★ migrate 인자로 **적용 여부를 부르는 쪽이 고른다.** 적용이 기동에서 분리된 뒤(설계 §7 ①)
// Open 은 스키마가 안 맞는 DB 를 거절하는데, 이관은 갓 만든 **빈 파일**을 대상으로 하는 일이
// 많아서 그대로 두면 되쓰기가 영영 못 들어간다. 반대로 내보내기는 **읽는 명령**이라 여기서
// 적용하면 읽기가 스키마를 바꾸는 셈이 된다 — 그 둘을 한 값으로 접으면 한쪽이 반드시 틀린다.
//
// 둘째 반환값은 로그 · 출력에 실을 표시값(store.ParseTarget 의 Shown)이다. 원문은 store 에만 넘긴다.
func openDB(env func(string) (string, bool), log *slog.Logger, dbFlag string, migrate bool) (*store.Store, string, error) {
	path := resolveDBPath(env, dbFlag)
	shown := store.ParseTarget(path).Shown()
	if err := ledgerGate(env, path, strings.TrimSpace(dbFlag) != "", 0); err != nil {
		return nil, shown, err
	}
	if migrate {
		if err := store.Migrate(context.Background(), path, log); err != nil {
			return nil, shown, fmt.Errorf("DB 적용에 실패했다(%q): %w", shown, err)
		}
	}
	st, err := store.OpenWithLogger(path, log)
	if err != nil {
		return nil, shown, fmt.Errorf("DB 를 열지 못했다(%q): %w", shown, err)
	}
	return st, shown, nil
}

// runImport 는 `fd import` 다.
//
// **기본값이 예행이다.** `--apply` 가 있어야 실제로 쓴다 —
// 이 레포는 이미 두 번 원문을 영구 소실했고, 되돌릴 수 없는 이관은 착수 자체가 안 된다.
func (a *App) runImport(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("import")
	code := fs.String("from-code", "", "코드 레포 루트(.claude/{sessions,queue,handoffs} 를 품은 곳)")
	docs := fs.String("from-docs", "", "문서 레포 루트(slides/status.html 을 품은 곳)")
	project := fs.String("project", "", "넣을 프로젝트 id(비면 FD_PROJECT 또는 코드 레포 디렉토리 이름)")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 FD_DB)")
	apply := fs.Bool("apply", false, "실제로 쓴다. 없으면 예행이다")
	dryRun := fs.Bool("dry-run", false, "예행(기본값이라 붙일 필요는 없다)")
	fromJudgments := fs.Bool("judgments", false, "판단 원장(JSONL 일곱)을 빈 DB 에 되쓴다")
	fromDir := fs.String("from", "", "판단 원장 디렉토리(--judgments 와 함께 쓴다)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *apply && *dryRun {
		fmt.Fprintln(out, "--apply 와 --dry-run 을 함께 줬다 — 어느 쪽인지 알 수 없으므로 아무것도 하지 않는다")
		return 2
	}
	if *fromJudgments {
		// ★ 두 이관은 원본도 대상도 다르다. 섞어 주면 어느 쪽을 하려는지 알 수 없다.
		if strings.TrimSpace(*code) != "" || strings.TrimSpace(*docs) != "" {
			fmt.Fprintln(out, "--judgments 는 판단 원장을 되쓴다 — "+
				"--from-code/--from-docs(레거시 이관)와 함께 못 준다")
			return 2
		}
		if strings.TrimSpace(*fromDir) == "" {
			fmt.Fprintln(out, "--judgments 인데 --from 이 비었다 — 어느 원장을 되쓸지가 없다")
			return 2
		}
		// 원장은 DB 전량이다. export 쪽과 같은 이유로 --project 를 명시하면 거절한다.
		explicit := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				explicit = true
			}
		})
		if explicit {
			fmt.Fprintln(out, "판단 원장은 DB 전량이다 — --project 를 받지 않는다")
			return 2
		}
		return a.importJudgments(ctx, *dbPath, *fromDir, *apply, out)
	}
	if strings.TrimSpace(*fromDir) != "" {
		fmt.Fprintln(out, "--from 은 --judgments 와 함께만 쓴다 — "+
			"레거시 이관의 원본은 --from-code/--from-docs 다")
		return 2
	}
	if strings.TrimSpace(*code) == "" && strings.TrimSpace(*docs) == "" {
		fmt.Fprintln(out, "원본이 없다 — --from-code 또는 --from-docs 중 하나는 있어야 한다")
		return 2
	}

	proj := strings.TrimSpace(*project)
	if proj == "" {
		proj = envOr(a.env, "FD_PROJECT", "")
	}
	if proj == "" && strings.TrimSpace(*code) != "" {
		proj = filepath.Base(filepath.Clean(*code))
	}
	if proj == "" {
		fmt.Fprintln(out, "프로젝트 id 를 정하지 못했다 — --project 로 줘라")
		return 2
	}
	if err := nulesc.CheckName(proj); err != nil {
		// 프로젝트 id 는 원장의 모든 행이 쓰는 이름이다 - 원장 칸 관문이 적용 트랜잭션 전체를 거절하므로 예행 · 적용 모두 여기서 멈춘다.
		fmt.Fprintf(out, "프로젝트 id %q 를 이름으로 쓸 수 없다(%v) - --project 로 줘라\n", proj, err)
		return 2
	}

	sc, err := legacy.ScanSource(legacy.Source{CodeRoot: *code, DocsRoot: *docs})
	if err != nil {
		a.log.Error("원본을 훑지 못했다", "error", err.Error())
		fmt.Fprintf(out, "원본을 훑지 못했다: %s\n", err)
		return 1
	}
	plan := legacy.PlanImport(sc, legacy.PlanOptions{Project: proj})

	if !*apply {
		// ★ 여기서 **DB 를 열지도 않는다.** 예행이 파일을 만들면(WAL·백업·마이그레이션)
		//   "한 바이트도 안 건드린다"가 거짓이 되고, 그 거짓은 mtime·크기로 곧바로 드러난다.
		legacy.RenderPlan(out, plan, false)
		a.log.Info("이관 예행 완료", "mode", "dry-run", "targets", len(plan.Items),
			"count", len(plan.Handoffs), "skipped", len(plan.Gone), "failed", countFatal(plan))
		return 0
	}

	st, path, err := openDB(a.env, a.log, *dbPath, true)
	if err != nil {
		a.log.Error("이관용 DB 를 열지 못했다", "error", err.Error())
		fmt.Fprintf(out, "%s\n", err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			a.log.Error("DB 닫기 실패", "error", cerr.Error())
		}
	}()

	projectPath := *code
	if projectPath == "" {
		projectPath = *docs
	}
	applied, err := legacy.Apply(ctx, st, plan, projectPath)
	if err != nil {
		// 한 트랜잭션이므로 실패하면 아무것도 안 들어갔다. 그 사실을 같은 줄에 적는다 —
		// 안 적으면 운영자가 반쯤 들어간 DB 를 의심하며 손으로 뒤진다.
		a.log.Error("이관 적용 실패 — 한 트랜잭션이라 아무것도 들어가지 않았다",
			"db_path", path, "error", err.Error())
		fmt.Fprintf(out, "이관 실패(한 트랜잭션이라 DB 는 그대로다): %s\n", err)
		return 1
	}
	legacy.RenderPlan(out, plan, true)
	fmt.Fprintf(out, "\n넣음: 세션 %d · 항목 %d · 판단 %d · 스냅숏 %d (DB %s)\n",
		applied.Sessions, applied.Items, applied.Judgments, applied.Snapshots, path)
	a.log.Info("이관 적용 완료", "mode", "apply", "db_path", path,
		"targets", applied.Items, "count", applied.Judgments,
		"skipped", len(plan.Gone), "failed", countFatal(plan))
	return 0
}

func countFatal(p legacy.ImportPlan) int {
	n := 0
	for _, r := range p.Rejects {
		if r.Fatal {
			n++
		}
	}
	return n
}

// runExport 는 `fd export --to-legacy` 다.
func (a *App) runExport(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("export")
	toLegacy := fs.Bool("to-legacy", false, "옛 형식(.claude/{sessions,queue,handoffs})으로 되쓴다")
	toJudgments := fs.Bool("judgments", false, "판단 원장(judgment·judgment_link·snapshot)을 JSONL 로 낸다 — **DB 전량**이다")
	outDir := fs.String("out", "", "되쓸 디렉토리(반드시 준다 — 원본 위에 쓰지 않기 위해서다)")
	project := fs.String("project", "", "프로젝트 id(비면 FD_PROJECT)")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 FD_DB)")
	force := fs.Bool("force", false, "비어 있지 않은 자리에도 되쓴다(git 작업 트리는 이것으로도 안 된다)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// ★ 형식은 정확히 하나여야 한다. 둘 다 없으면 무엇을 낼지 모르고, 둘 다 있으면
	//   어느 쪽인지 알 수 없으므로 아무것도 하지 않는다(runImport 의 --apply/--dry-run 과 같은 규율).
	switch {
	case !*toLegacy && !*toJudgments:
		fmt.Fprintln(out, "되쓰기 형식을 골라라 — --to-legacy(옛 형식) 또는 --judgments(판단 원장 JSONL)")
		return 2
	case *toLegacy && *toJudgments:
		fmt.Fprintln(out, "--to-legacy 와 --judgments 를 함께 줬다 — 어느 쪽인지 알 수 없으므로 아무것도 하지 않는다")
		return 2
	}
	if strings.TrimSpace(*outDir) == "" {
		// ★ 기본값을 원본 경로로 두지 않는다. 기본값이 원본이면 언젠가 원본 위에 쓴다.
		fmt.Fprintln(out, "--out 이 없다 — 되쓸 디렉토리를 반드시 줘라(원본 위에 쓰지 않기 위해서다)")
		return 2
	}
	// ★ 되쓸 자리를 판정한다. --out 을 필수로 만든 위 가드는 "기본값이 원본이 되는 것"만 막고
	//   **인자로 원본을 주는 것**은 하나도 안 막았다. 오타 한 번이면 살아 있는 세션들의
	//   .claude/ 위에 수백 개 파일이 덮이고, 그 디렉토리는 gitignore 라 되돌릴 수도 없다.
	//   판단 원장은 자리 잠금을 잡은 뒤 한 번 더 판정한다(exportJudgments) - 여기는 잠금 없이 일찍 거절하는 자리다.
	if refusal, rc := a.judgeExportTarget(*outDir, *toJudgments, *force); refusal != "" {
		fmt.Fprintln(out, refusal)
		return rc
	}

	proj := strings.TrimSpace(*project)
	if *toJudgments {
		// ★ 판단 원장은 DB 전량이다. --project 를 **명시**하면 거절한다 —
		//   조용히 무시하면 백업이 반쪽인 걸 아무도 모른다.
		//   환경변수(FD_PROJECT)는 훅이 항상 심으므로 거절 조건에 넣지 않는다.
		explicit := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" {
				explicit = true
			}
		})
		if explicit {
			fmt.Fprintln(out, "판단 원장은 DB 전량이다 — --project 를 받지 않는다(프로젝트가 섞여 있어도 전부 나간다)")
			return 2
		}
	} else {
		if proj == "" {
			proj = envOr(a.env, "FD_PROJECT", "")
		}
		if proj == "" {
			fmt.Fprintln(out, "프로젝트 id 를 정하지 못했다 — --project 로 줘라")
			return 2
		}
	}

	if *toJudgments {
		return a.exportJudgments(ctx, *dbPath, *outDir, *force, out)
	}

	st, path, err := openDB(a.env, a.log, *dbPath, false)
	if err != nil {
		a.log.Error("되쓰기용 DB 를 열지 못했다", "error", err.Error())
		fmt.Fprintf(out, "%s\n", err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			a.log.Error("DB 닫기 실패", "error", cerr.Error())
		}
	}()

	res, err := legacy.ExportLegacy(ctx, st, proj, *outDir)
	if err != nil {
		a.log.Error("되쓰기 실패", "db_path", path, "error", err.Error())
		fmt.Fprintf(out, "되쓰기 실패: %s\n", err)
		return 1
	}
	fmt.Fprintf(out, "fd export --to-legacy · 프로젝트 %s → %s\n\n", proj, *outDir)
	fmt.Fprintf(out, "  세션 카드 %d · 큐 항목 %d · 핸드오프 %d (파일 %d)\n",
		res.Sessions, res.Items, res.Handoffs, len(res.Files))
	fmt.Fprintf(out, "\n── 왕복에서 돌아오지 않는 것 (%d건)\n", len(res.Losses))
	for _, l := range res.Losses {
		fmt.Fprintf(out, "  - %s\n", l)
	}
	a.log.Info("되쓰기 완료", "db_path", path, "mode", "to-legacy",
		"targets", res.Items, "count", len(res.Files))
	return 0
}

// judgeExportTarget 은 되쓸 자리를 판정한다. 거절이면 사람이 읽을 한 줄과 종료 코드를 낸다(빈 값 = 쓴다). --force 로 뒤집으면 그
// 사실을 로그에 남긴다 - 조용히 덮으면 나중에 무엇이 사라졌는지 못 찾는다.
//
// ★ 원장은 같은 자리에 계속 쓰는 것이 정상 사용이다. 자기 산출물이면 갱신으로 본다 — 안 그러면 두 번째 실행부터 매번 --force 를
// 요구받는다. git 작업 트리는 여기서도 안 뚫린다(ForceAllows 가 그것을 허용하지 않는다).
//
// ★ 판단 원장 자리의 잠금 파일(ledger.LockName)은 항목으로 안 센다 - 그 판정은 legacy.InspectOutTarget 에 있다.
func (a *App) judgeExportTarget(outDir string, judgments, force bool) (string, int) {
	outExists, inGit, hasLegacy, outEntries, ierr := legacy.InspectOutTarget(outDir)
	if ierr != nil {
		return ierr.Error(), 2
	}
	v := legacy.JudgeOutTarget(outExists, inGit, hasLegacy, outEntries)
	if v.OK {
		return "", 0
	}
	ours := judgments && v.Code == "not-empty" && ledger.IsOurOutput(outDir)
	if !ours && (!force || !legacy.ForceAllows(v.Code)) {
		return fmt.Sprintf("되쓰기 거절 [%s]: %s", v.Code, v.Reason), 2
	}
	if !ours {
		a.log.Warn("되쓰기 자리가 비어 있지 않은데 --force 로 진행한다", "route", clip(outDir, 200), "reason", v.Code)
	}
	return "", 0
}

// exportJudgments 는 `fd export --judgments` 다.
//
// ★ 원장을 읽기 전에 자리 쓰기 잠금(ledger.LockSpot)을 잡고 쓰기가 끝날 때까지 쥔다 - 같은 자리를 쓰는 서버의 백업 회차와 번갈아
// 덮지 않는다. 바쁘면 기다리지 않고 한 줄로 거절한다. 잠금 안에서 자리를 다시 판정하고(잠금 밖 판정과 쓰기 사이에 자리가 바뀔 수
// 있다), 자리 표지(ledgermark)가 다른 원장의 것이면 --force 로도 쓰지 않는다 - 그 자리는 다른 원장의 백업이다.
//
// ★ 읽는 명령이라 판올림하지 않는다(openDB 의 migrate=false). 판이 다른 원장은 store.OpenWithLogger 가 스키마를 안 바꾸고
// 거절한다 - 원장을 뜨기 전에 스키마를 바꾸지 않는다.
func (a *App) exportJudgments(ctx context.Context, dbFlag, outDir string, force bool, out io.Writer) int {
	st, path, err := openDB(a.env, a.log, dbFlag, false) // path 는 표시값이다 - 로그 · 출력에는 이것만 싣는다
	if err != nil {
		a.log.Error("원장용 DB 를 열지 못했다", "db_path", path, "error", err.Error())
		fmt.Fprintf(out, "%s\n", err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			a.log.Error("DB 닫기 실패", "error", cerr.Error())
		}
	}()

	release, err := ledger.LockSpot(outDir)
	if errors.Is(err, ledger.ErrSpotBusy) {
		fmt.Fprintf(out, "되쓰기 거절 [busy]: %s — 서버의 판단 원장 백업 회차가 이 자리를 쓰는 중일 수 있다. 잠시 뒤 다시 해라\n", err)
		return 1
	}
	if err != nil {
		fmt.Fprintf(out, "%s\n", err)
		return 1
	}
	defer release()
	if refusal, rc := a.judgeExportTarget(outDir, true, force); refusal != "" {
		fmt.Fprintln(out, refusal)
		return rc
	}
	id, err := st.LedgerID(ctx)
	if err != nil {
		fmt.Fprintf(out, "원장 식별을 못 읽었다: %s\n", err)
		return 1
	}
	if _, err := ledgermark.Check(outDir, id); err != nil {
		if mis := (*ledgermark.MismatchError)(nil); errors.As(err, &mis) {
			fmt.Fprintf(out, "되쓰기 거절 [foreign]: 자리 표지(%s)가 다른 원장의 것이다 — 그 자리는 다른 원장의 백업이라 --force 로도 쓰지 않는다\n",
				ledgermark.File)
			return 2
		}
		fmt.Fprintf(out, "자리 표지를 못 읽었다: %s\n", err)
		return 1
	}

	dump, err := st.ReadLedger(ctx)
	if err != nil {
		a.log.Error("원장 읽기 실패", "db_path", path, "error", err.Error())
		fmt.Fprintf(out, "원장 읽기 실패: %s\n", err)
		return 1
	}

	files, m, err := ledger.Encode(dump, store.SchemaVersion, nowStampString())
	if err != nil {
		a.log.Error("원장 인코딩 실패", "error", err.Error())
		fmt.Fprintf(out, "원장 인코딩 실패: %s\n", err)
		return 1
	}
	names, err := ledger.Write(files, outDir)
	if err != nil {
		// ★ 사람이 읽는 줄은 오류 문구가 이미 담고 있다 — ledger.WriteError 가 되쓸 자리의
		//   상태 판정(온전한가, 반쯤 덮였는가)을 실어 온다. 여기서 다시 판정하지 않는다.
		//   로그에는 그 판정을 검색 가능한 필드로 눕힌다.
		fields := []any{"route", clip(outDir, 200), "error", err.Error()}
		var werr *ledger.WriteError
		if errors.As(err, &werr) {
			fields = append(fields, "out_state", werr.Verdict.Code, "out_intact", werr.Verdict.Intact)
		}
		a.log.Error("원장 쓰기 실패", fields...)
		fmt.Fprintf(out, "원장 쓰기 실패: %s\n", err)
		return 1
	}

	losses := ledger.Losses()
	fmt.Fprintf(out, "fd export --judgments · DB 전량 → %s\n\n", outDir)
	// ★ 일곱 표 전부를 낸다. Task 10 이 FK 폐포를 닫으면서 machine·project·session 이 늘었다 —
	//   그 셋이 없으면 세션 걸린 판단(실측 85%)이 복원에서 전부 롤백된다. 증분 020 이 account 를 더했다(판단의 작성자).
	fmt.Fprintf(out, "  판단 %d · 링크 %d · 스냅숏 %d · 세션 %d · 프로젝트 %d · 머신 %d · 계정 %d (파일 %d)\n",
		m.Counts.Judgments, m.Counts.Links, m.Counts.Snapshots,
		m.Counts.Sessions, m.Counts.Projects, m.Counts.Machines, m.Counts.Accounts, len(names))
	fmt.Fprintf(out, "\n── 이 백업이 안 덮는 것 (%d건)\n", len(losses))
	for _, l := range losses {
		fmt.Fprintf(out, "  - %s\n", l)
	}
	a.log.Info("원장 내보내기 완료", "db_path", path, "mode", "judgments",
		"targets", m.Counts.Judgments, "count", len(names))
	return 0
}

// nowStampString 은 매니페스트에 실을 지금 시각이다. DB 의 저장 표기와 같은 폭 고정
// 마이크로초를 쓴다 — 산출물 안에서 시각 표기가 두 벌이 되면 안 된다.
//
// ★ 레이아웃을 상수로 뺀다 — 주기 백업(ledgerbackup.go)도 같은 표기를 쓰는데, 두 자리에
// 문자열을 따로 적으면 그 순간 "산출물 안에서 시각 표기가 한 벌"이라는 계약이 깨진다.
const stampLayout = "2006-01-02T15:04:05.000000Z"

func nowStampString() string {
	return time.Now().UTC().Truncate(time.Microsecond).Format(stampLayout)
}

// importJudgments 는 `fd import --judgments --from <디렉토리>` 다.
//
// ★ **빈 표 전제**다. 폐포 일곱 표가 하나라도 비어 있지 않으면 거절한다.
// 이미 있는 DB 에 부어넣는 것(병합 복원)은 다른 연산이고, 그것을 이 명령이 조용히
// 하면 어느 행이 어디서 왔는지 아무도 못 가른다. judgment 는 no_update·no_delete
// 트리거로 UPDATE·DELETE 가 물리적으로 금지돼 있어 **잘못 들어간 행을 못 고친다** —
// 그래서 들어가기 전에 막는 것이 유일한 방벽이다.
//
// ★ 판올림해서 연다(openDB 의 migrate=true). 되쓰기는 스키마가 이 판과 맞는 DB 를
// 요구하므로 이행이 필요하면 그것이 먼저 일어나야 한다. 대상은 보통 갓 만든 빈 원장이다.
func (a *App) importJudgments(ctx context.Context, dbFlag, fromDir string, apply bool, out io.Writer) int {
	d, m, err := ledger.Read(fromDir)
	if err != nil {
		a.log.Error("원장 되읽기 실패", "route", clip(fromDir, 200), "error", err.Error())
		fmt.Fprintf(out, "원장 되읽기 실패: %s\n", err)
		return 1
	}
	// ★ 안전핀. 세대가 다른 원장을 되쓰면 컬럼이 조용히 어긋난다.
	if err := ledger.JudgeRestoreSchema(m.SchemaVersion, store.SchemaVersion); err != nil {
		a.log.Error("원장 세대 불일치 — 되쓰기를 거절한다",
			"route", clip(fromDir, 200), "ledger_schema", m.SchemaVersion,
			"code_schema", store.SchemaVersion)
		fmt.Fprintf(out, "되쓰기 거절: %s\n", err)
		return 2
	}

	c := ledger.CountsOf(d)
	fmt.Fprintf(out, "fd import --judgments · %s → DB\n\n", fromDir)
	fmt.Fprintf(out, "  판단 %d · 링크 %d · 스냅숏 %d · 세션 %d · 프로젝트 %d · 머신 %d · 계정 %d (스키마 %d판)\n",
		c.Judgments, c.Links, c.Snapshots, c.Sessions, c.Projects, c.Machines, c.Accounts, m.SchemaVersion)

	// 원장 칸 관문(이관 · 서버 쓰기와 같은 칸 규칙)이 적용에서 낼 판정을 예행도 낸다 - DB 없이 같은 문장 · 같은 관문으로 잰다.
	rewrites, err := store.ScreenLedger(d)
	if err != nil {
		a.log.Error("원장 칸 규칙이 되쓰기를 거절한다", "route", clip(fromDir, 200), "error", err.Error())
		fmt.Fprintf(out, "\n되쓰기 거절(한 행이라도 걸리면 한 트랜잭션 전체가 되돌아간다): %s\n", err)
		return 2
	}
	if rewrites > 0 {
		fmt.Fprintf(out, "  자유 글 %d칸의 NUL 은 \\x00 표기로 넣는다(원장 칸 규칙 - SQLite 이관과 같은 바이트)\n", rewrites)
	}

	if !apply {
		// ★ 예행은 **DB 를 열지도 않는다.** 여는 것만으로 WAL·백업·마이그레이션이 나고,
		//   그러면 "한 바이트도 안 건드린다"가 거짓이 된다(레거시 예행과 같은 규율이다).
		fmt.Fprintln(out, "\n예행이다 — DB 를 열지도 않았다. 실제로 넣으려면 --apply 를 줘라")
		a.log.Info("원장 되쓰기 예행", "mode", "dry-run", "route", clip(fromDir, 200),
			"count", c.Judgments)
		return 0
	}

	st, path, err := openDB(a.env, a.log, dbFlag, true)
	if err != nil {
		a.log.Error("되쓰기용 DB 를 열지 못했다", "error", err.Error())
		fmt.Fprintf(out, "%s\n", err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			a.log.Error("DB 닫기 실패", "error", cerr.Error())
		}
	}()

	cur, err := st.ReadLedger(ctx)
	if err != nil {
		a.log.Error("대상 DB 의 폐포를 재지 못했다", "db_path", path, "error", err.Error())
		fmt.Fprintf(out, "대상 DB 를 재지 못했다: %s\n", err)
		return 1
	}
	if n := ledger.CountsOf(cur); n != (ledger.Counts{}) {
		fmt.Fprintf(out, "\n되쓰기 거절: 대상 DB 의 폐포가 비어 있지 않다"+
			"(판단 %d · 링크 %d · 스냅숏 %d · 세션 %d · 프로젝트 %d · 머신 %d · 계정 %d).\n"+
			"  이 명령은 **빈 DB 복원**이다. 이미 있는 DB 에 부어넣는 것(병합)은 다른 연산이고,\n"+
			"  judgment 는 UPDATE·DELETE 가 트리거로 금지돼 잘못 들어간 행을 못 고친다 —\n"+
			"  그래서 들어가기 전에 막는 것이 유일한 방벽이다. 빈 파일을 --db 로 지목해라.\n",
			n.Judgments, n.Links, n.Snapshots, n.Sessions, n.Projects, n.Machines, n.Accounts)
		a.log.Warn("대상 DB 가 비어 있지 않아 되쓰기를 거절한다", "db_path", path)
		return 2
	}

	if err := st.WriteLedger(ctx, d); err != nil {
		// 한 트랜잭션이다 — 실패하면 아무것도 안 들어갔다. 그 사실을 같은 줄에 적는다.
		a.log.Error("원장 되쓰기 실패 — 한 트랜잭션이라 아무것도 들어가지 않았다",
			"db_path", path, "error", err.Error())
		fmt.Fprintf(out, "\n되쓰기 실패(한 트랜잭션이라 DB 는 그대로다): %s\n", err)
		return 1
	}
	fmt.Fprintf(out, "\n넣음 (DB %s)\n", path)
	a.log.Info("원장 되쓰기 완료", "mode", "apply", "db_path", path,
		"route", clip(fromDir, 200), "count", c.Judgments)
	return 0
}

// runLockActors 는 `fd migrate lock-actors` 다: 판 47 을 지난 뒤 FD_AUTH=accounts 로 옮긴 원장에서 증분 047 의 귀속 · 잠금을 한 번 더 돈다
// (store.LockActorColumns - 판정 · 귀속 SQL 은 증분과 같은 pg.ActorLock 하나다). backfill-parents 와 같은 자리다: 원장을 직접 연다(판올림
// 없이 - 판이 다른 원장은 열지 않는다). 귀속 · 잠금은 표 주인만 하므로 소유 역할에 드는 접속(migrate 서비스의 초사용자)으로 돈다.
//
// ★ 서버 기동이 아니라 이 동사인 까닭: 서버 계정은 앱 역할이라 표를 못 바꾼다(ALTER TABLE · 트리거 끄기는 주인의 몫) - 기동 때
// 자동으로 돌 수 없다. 그리고 표지가 accounts 로 적히는 것은 서버가 뜬 **뒤**라, 기동 앞의 one-shot `fd migrate` 에 얹으면 옮긴 그
// 배포에서는 늘 transition 을 읽고 지나간다. 옮긴 뒤 확인(README 「계정 단계로 옮기기」 8)이 끝난 다음 사람이 한 번 친다.
//
// ★ 이미 잠긴 원장에서는 아무것도 안 바꾸고 0 이다(멱등). 잠그지 못했으면(표지가 transition · 없음, 소유자를 확정할 기록 없음)
// 아무것도 안 바꾸고 1 이다.
//
// ★ 귀속할 빈 칸이 있으면 귀속 전에 판올림 전 덤프와 같은 길로 덤프를 뜬다(store.LockActors - 덤프 자리 --backup-dir · FD_BACKUP_DIR ·
// /backups, 기한 FD_DUMP_TIMEOUT). 귀속은 되돌릴 수 없는 칸 쓰기라 돌아갈 사본이 있어야 한다. 덤프 자리가 없거나 덤프가 실패하면 아무것도
// 안 바꾸고 1 이다. 빈 칸이 없으면(잠그기만) 덤프를 안 뜬다.
func (a *App) runLockActors(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("migrate lock-actors")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 "+dbEnv+")")
	backupDir := fs.String("backup-dir", "", "귀속 전 덤프 자리(비면 "+backupDirEnv+", 그것도 비면 있을 때 "+defaultBackupDir+")")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprint(out, "쓰는 법: fd migrate lock-actors [--db <postgres URL>] [--backup-dir <덤프 자리>]\n")
		return 2
	}
	dumpTimeout, err := resolveDumpTimeout(a.env)
	if err != nil {
		fmt.Fprintln(out, err)
		return 2
	}
	path := resolveDBPath(a.env, *dbPath)
	shown := store.ParseTarget(path).Shown()
	rep, err := store.LockActors(ctx, path, store.MigrateOptions{BackupDir: resolveBackupDir(a.env, *backupDir), DumpTimeout: dumpTimeout}, a.log)
	fmt.Fprintf(out, "fd migrate lock-actors · %s\n\n", shown)
	if err != nil {
		a.log.Error("행위자 칸 잠금 실패", "path", shown, "error", err.Error())
		fmt.Fprintf(out, "  실패(되감았다 - 아무것도 안 바꿨다): %s\n", err)
		return 1
	}
	switch {
	case rep.Already:
		fmt.Fprintln(out, "  이미 잠겼다: 행위자 칸 여섯이 NOT NULL 이다 - 아무것도 안 바꿨다")
	case rep.Locked:
		fmt.Fprintf(out, "  잠갔다: 빈 행위자 칸 %d 개를 소유자 계정(%s)에 귀속하고 여섯 칸을 NOT NULL 로 잠갔다\n", rep.Filled, clip(rep.Owner, 64))
		if rep.Dump != "" {
			fmt.Fprintf(out, "  귀속 전 덤프: %s (되돌리기는 이 덤프로 - 그 뒤의 쓰기를 잃는다)\n", clip(rep.Dump, 200))
		}
	case !rep.Raised():
		fmt.Fprintf(out, "  잠그지 않았다(아무것도 안 바꿨다): 원장의 인증 단계 표지가 accounts 가 아니다(%s) - FD_AUTH=accounts 로 서버를 띄운 뒤 다시 돌려라\n",
			lockActorsModeShown(rep.Mode))
		return 1
	default:
		fmt.Fprintln(out, "  잠그지 않았다(아무것도 안 바꿨다): 빈 행위자 칸을 귀속할 소유자 계정을 확정할 기록이 없다 - 첫 관리자를 만든(부트스트랩) 뒤 다시 돌려라")
		return 1
	}
	return 0
}

// lockActorsModeShown 은 표지를 사람 말로 낸다(없음 · 값).
func lockActorsModeShown(mode string) string {
	if mode == "" {
		return "표지 없음"
	}
	return "표지 " + clip(mode, 40)
}
