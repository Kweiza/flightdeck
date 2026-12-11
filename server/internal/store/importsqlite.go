package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// SQLite 원장을 빈 Postgres 원장으로 옮기고(`fd migrate import-sqlite`), 두 원장을 맞댄다(`fd migrate verify`). 길은 이
// 한쪽뿐이다 - Postgres 원장을 SQLite 파일로 되돌리는 길은 없고, 옮긴 뒤의 복구는 Postgres 안에서 한다.
// 무엇을 옮기고 무엇을 거절하고 행을 어떻게 재는지는 pg 의 import.go · verify.go(순수 규칙)이고, 여기는 두 원장을 열고
// 읽고 쓰는 실행이다. 원본(SQLite)은 읽기만 한다.
//
// 옮기기 한 번의 길(transferInto):
//
//	원본 열기(-wal 이 비었나 · 읽기 전용 · 이관 판 범위인가) → 대상 열기
//	→ 원본 스냅숏 하나에서: 표 · 칸 모양, 1차 훑기(사전 검사 · 행 표지 · 행 수 · 발급 번호)
//	→ 실행기 세션(잠금 셋) → 대상 트랜잭션 하나에서: 판 · 붙은 다른 연결 · 소유 역할 · FK 미루기 ·
//	  빈 원장(행 · 순번) · 로케일(사전 검사와 함께 낸다 - 걸린 것이 있으면 아무것도 안 쓰고 끝) → 표마다 묶음 INSERT(2차 훑기)
//	  → 순번 맞추기 → 미룬 FK 검사 → 전 칸 대조 → 커밋(예행은 되감기)
//
// ★ 대조가 트랜잭션 **안**에 있다. 어긋나면 커밋하지 않는다 - 옮긴 원장이 원본과 다른 채로 남는 길이 없다. 커밋 뒤의
// 대조는 `fd migrate verify` 가 같은 함수(checkTarget · verdict)로 다시 한다.
//
// ★ 원본 쪽은 이관 카탈로그(pg.Tables - SQLite 판 22 의 모양) 전부를 훑는다. 대상 쪽(빈 대상 재기 · 옮기기 · 순번 · 대조)은 대상의 실제
// 판이 갖는 표(pg.TablesAt)만 다룬다 - 그 판이 일부러 지운 표(pg.RetiredAt - 판 38 의 session_inbox)는 옮기지도 맞대지도 않고, 대조
// 보고에 「의도적 누락」과 원본의 그 표 행 수로 적는다(TransferReport.Omitted). 판 22..37 대상은 그 표를 그대로 옮기고 맞댄다.
//
// ★ 예행(--dry-run)은 본 실행과 같은 길을 끝까지 돌고 커밋 대신 되감는다. 그래서 역할 권한 · 대상의 CHECK · 인덱스 항목
// 상한 · FK 처럼 사전 검사가 못 보는 거절도 예행이 본 실행과 똑같이 받는다.
//
// ★ 두 훑기가 원본의 한 스냅숏(ReadTx)을 본다. 1차가 잰 행과 2차가 옮긴 행이 같다. 판 · 모양도 그 스냅숏에서 잰다 - 연 뒤에
// 판이 오르거나 칸이 붙은 원장을 연 때의 판으로 옮기지 않는다.
//
// ★ 서버를 내린 원장이 전제고, 두 쪽 다 그것을 잰다: 원본은 -wal 이 비었는지(sourceWALRefusal), 대상은 이 실행 말고 붙은
// 연결이 없는지(soleClient). 대상에 붙은 서버는 실행기 잠금을 안 타는 쓰기(관측 기록)로 옮기는 트랜잭션에 끼어든다.
//
// ★ 순번은 `ALTER SEQUENCE … RESTART WITH` 로 맞춘다. setval 과 달리 트랜잭션에 묶여, 되감기면(예행 · 실패한 이관) 순번도
// 함께 되감긴다 - 실패한 뒤 다시 돌린 이관이 「번호를 낸 시퀀스」에 막히지 않는다.

// TransferOptions 는 이관 한 번의 선택이다.
type TransferOptions struct {
	// DryRun 은 본 실행과 같은 트랜잭션(역할 전환 · 빈 대상 검사 · INSERT · 대조)을 돈 뒤 커밋하지 않고 되감는다. 실행기
	// 잠금도 본 실행처럼 쥔다. 대상이 Postgres 접속 URL 이 아니면 원본만 잰다.
	DryRun bool
}

// CellGroup 은 칸 검사의 한 갈래(표 · 칸 · 사유)와 그 행들이다. 사유가 거절(pg.Fault)이면 사전 검사 · 대상 값 검사에 걸린
// 것이고(FaultGroup), 바꿔 넣은 규칙(pg.Rewrite)이면 원본에서 옮기며 바꾼 칸이다(RewriteGroup).
type CellGroup[R ~string] struct {
	Table, Column string
	Reason        R
	Count         int
	// Keys 는 그 행의 좌표다(pg.Table.KeyLabel). 앞쪽 pg.MaxListed 개만 싣는다.
	Keys []string
}

type (
	FaultGroup   = CellGroup[pg.Fault]
	RewriteGroup = CellGroup[pg.Rewrite]
)

// TableRows 는 원본 표 하나의 행 수다.
type TableRows struct {
	Table string
	Rows  int
}

// OmittedTable 은 대상의 판이 일부러 지운 옮기는 표 하나다(pg.Retirement): 지운 판(Since)과 원본에 있던 그 표의 행 수(Rows - 이관이면
// 옮기지 않고 버린 행, 대조면 대상에 없는 행).
type OmittedTable struct {
	Table string
	Since int
	Rows  int
}

// TransferReport 는 이관 · 대조 한 번의 결과다. 오류로 끝나도 거기까지 잰 것을 싣는다.
type TransferReport struct {
	// From · To 는 표시값이다(Target.Shown) - 접속 URL 원문을 싣지 않는다.
	From, To string
	DryRun   bool
	// TargetChecked 는 대상 원장을 쟀는가다. 예행의 대상이 Postgres 접속 URL 이 아니면 거짓이다.
	TargetChecked bool
	// Faults 는 원본의 사전 검사에 걸린 것이다.
	Faults []FaultGroup
	// TargetFaults 는 대상에서 읽은 값이 값 검사(pg.SettledCell - 깨진 UTF-8 · 깨진 JSON · 글 칸의 NUL · 저장 갈래)에 걸린 것이다.
	// 대조가 대상 값을 읽을 때 잰다.
	TargetFaults []FaultGroup
	// Rewrites 는 원본 값을 정해진 규칙으로 바꿔 옮긴 칸이다(pg.Rewrite - SQLite 원본 자유 글의 NUL). 이관은 그 값을 넣고, 이관 원본의
	// 대조는 같은 규칙을 건 원본 값으로 맞댄다. RewrittenRows 는 그런 칸이 하나라도 있는 원본 행의 수다.
	Rewrites      []RewriteGroup
	RewrittenRows int
	// RewriteRecord 는 이관이 바꾼 칸 전부(행의 전체 키 · 칸 · 규칙 · JSON 자리 · 원래 바이트)를 남긴 기록 파일이다
	// (<원본>.rewritten-<시각>.jsonl - writeRewriteRecord). 바꾼 칸이 없거나 커밋하지 않았으면 비었다. 그 칸의 원래 바이트는 이
	// 파일이 정본이다 - 화면 보고(Rewrites)는 갈래마다 행 좌표를 pg.MaxListed 개만 싣는다.
	RewriteRecord string
	// Rows 는 원본 표마다 행 수다(pg.Tables 순서).
	Rows      []TableRows
	Tables    []pg.TableCheck
	Sequences []pg.SequenceCheck
	// Omitted 는 대상의 판이 일부러 지운 옮기는 표다(pg.RetiredAt - 「의도적 누락」). 그 표는 옮기지도 맞대지도 않으므로 Tables 에
	// 없고, 판정(Matched · verdict)에 들지 않는다 - 「같다」로 적지 않고 여기에 원본의 그 표 행 수(옮기지 않고 버린 행)와 함께 적는다.
	// 대조가 돈 때만 채운다(checkTarget).
	Omitted []OmittedTable
	// Copied 는 대상에 넣은 행 수다. 커밋한 뒤에만 채운다(예행 · 실패면 0 이다).
	Copied int
	// Quarantined 는 SQLite 원장 자리의 판올림 전 사본(<원장>.bak-*)을 옮긴 디렉토리다(quarantineBackups). 옮길 것이 없었거나 예행이면
	// 비었다.
	Quarantined string
	// Attribution 은 원본의 소유자 귀속 축이다(증분 020 의 행위자 칸 - account.go). 원본 훑기와 같은 스냅숏에서 잰다. 보고만 하고
	// 판정(verdict)에는 넣지 않는다(Attribution 의 ★). 행위자 칸도 행 지문에 들므로 원본과 대상의 칸 값이 같은지는 대조표가 잰다.
	Attribution Attribution
}

// Matched 는 대조가 돌았고 표 전부 · 순번 전부가 맞았는가다. 값 검사에 걸린 것까지 보는 판정은 verdict 다.
func (r TransferReport) Matched() bool {
	if len(r.Tables) == 0 {
		return false
	}
	for _, c := range r.Tables {
		if !c.OK() {
			return false
		}
	}
	for _, c := range r.Sequences {
		if !c.OK() {
			return false
		}
	}
	return true
}

// verdict 는 보고가 「두 원장이 같다」를 말하는가다(nil 이면 같다). 원본의 사전 검사, 대상 값의 검사, 대조 셋 중 걸린 것을
// 함께 낸다. 이관의 커밋 전 대조와 `fd migrate verify` 가 이 하나로 판정한다.
//
// ★ 사전 검사에 걸린 원본은 대조가 맞아도 같지 않다. 걸린 값은 이관이 받지 않는 값이다 - 대상과 바이트가 같아 보여도
// 그 행은 이관으로 생긴 것일 수 없다.
func (r TransferReport) verdict() error {
	var why []string
	if n := groupCount(r.Faults); n > 0 {
		why = append(why, fmt.Sprintf("원본 사전 검사에 %d 건(%d 갈래)이 걸렸다", n, len(r.Faults)))
	}
	if n := groupCount(r.TargetFaults); n > 0 {
		why = append(why, fmt.Sprintf("대상 값 검사에 %d 건(%d 갈래)이 걸렸다", n, len(r.TargetFaults)))
	}
	if !r.Matched() {
		why = append(why, "대조가 어긋났다")
	}
	if len(why) == 0 {
		return nil
	}
	return errors.New("두 원장이 맞지 않는다: " + strings.Join(why, " · ") + "(위 표를 보라)")
}

// ImportSQLite 는 SQLite 원장 from 을 빈 Postgres 원장 to 로 옮긴다(opt.DryRun 이면 같은 길을 돌고 되감는다). 커밋한 뒤 from
// 옆에 이관 표지(MovedMarker)를 남긴다 - 그 자리는 옮기기 전에 잡는다(reserveMovedMark, 예행도 잰다). 표지를 남긴 뒤 from 옆의
// 판올림 전 사본을 치운다(quarantineBackups) - 그 원장은 이제 원장이 아니고, 뒤에 그 자리에 놓일 원장(되살린 원장)의 사본이
// 아니다. 못 치우면 옮긴 것과 표지는 그대로 두고 오류를 낸다.
func ImportSQLite(ctx context.Context, from, to string, opt TransferOptions, log *slog.Logger) (TransferReport, error) {
	if log == nil {
		log = slog.Default()
	}
	tt := ParseTarget(to)
	rep := TransferReport{From: ParseTarget(from).Shown(), To: tt.Shown(), DryRun: opt.DryRun}
	src, err := openImportSource(ctx, from, log)
	if err != nil {
		return rep, err
	}
	defer src.Close()
	mark, err := reserveMovedMark(from)
	if err != nil {
		return rep, err
	}
	defer mark.release(log)
	if opt.DryRun && !tt.Postgres() {
		return rep, src.ReadTx(ctx, func(q Reader) error {
			sc, err := scanLedger(ctx, q, pg.ImportCell)
			if err != nil {
				return err
			}
			sc.report(&rep)
			return sc.refusal()
		})
	}
	tgt, err := openImportTarget(tt, log)
	if err != nil {
		return rep, err
	}
	defer tgt.Close()
	rep.TargetChecked = true
	start := time.Now()
	// 커밋 직전에 둘을 남긴다 - 못 남기면 커밋하지 않는다. 대상 원장에는 옮긴 때의 이관 기록(MovedRecordSQL - 언제 옮긴 원장인지의 정본, 같은
	// 트랜잭션이라 되감기면 함께 사라진다), 원본 옆에는 바꾼 칸의 기록 파일(원래 바이트를 잃은 채 옮긴 원장이 남는 길이 없다). 표지는
	// 커밋 뒤에 같은 때로 남긴다.
	var movedAt time.Time
	seal := func(ctx context.Context, tx *txConn, sc *ledgerScan) (err error) {
		movedAt = time.Now().UTC().Truncate(time.Second)
		if _, err := tx.ExecContext(ctx, MovedRecordSQL(movedAt)); err != nil {
			return fmt.Errorf("대상 원장에 이관 기록을 남기지 못했다: %w", err)
		}
		if rep.RewriteRecord, err = writeRewriteRecord(from, sc.cells.rewritten, start); err != nil {
			return fmt.Errorf("바꾼 칸의 기록을 남기지 못했다: %w", err)
		}
		return nil
	}
	if err := tgt.transferInto(ctx, src, "SQLite 이관", opt.DryRun, seal, &rep); err != nil {
		// 남긴 기록은 오류가 댄다. 보고의 기록 칸은 커밋한 이관의 것만 싣는다(TransferReport.RewriteRecord).
		if rep.RewriteRecord != "" {
			err = fmt.Errorf("%w (바꾼 칸 기록 %s 는 남겼다 - 커밋이 안 됐으면 쓰이지 않는 파일이다)", err, rep.RewriteRecord)
			rep.RewriteRecord = ""
		}
		return rep, err
	}
	logOmitted(log, rep)
	if opt.DryRun {
		return rep, nil
	}
	if err := tgt.leaveMovedMark(ctx, mark, movedAt, rep.Copied, rep.RewriteRecord); err != nil {
		return rep, err
	}
	if rep.Quarantined, err = quarantineBackups(from, "import", time.Now()); err != nil {
		return rep, fmt.Errorf("옮겼고 이관 표지도 남겼다 - 원본 옆의 판올림 전 사본(%s.bak-*)을 치우지 못했다. 남은 것을 손으로 "+
			"%s.pre-import-<시각>.bak/ 같은 새 디렉토리로 옮긴다: %w", clip(from, 200), clip(from, 200), err)
	}
	log.Info("SQLite 이관 완료", "from", rep.From, "to", rep.To, "rows", rep.Copied, "rewritten_rows", rep.RewrittenRows,
		"rewrite_record", rep.RewriteRecord, "marker", mark.path, "duration", time.Since(start).Seconds())
	return rep, nil
}

// errDryRun 은 예행의 body 가 커밋 대신 되감으려고 내는 표지다. transferInto 밖으로 나가지 않는다.
var errDryRun = errors.New("예행 - 커밋하지 않고 되감는다")

// transferInto 는 이 원장(대상)에 src 를 옮긴다(dryRun 이면 끝에 되감는다). what 은 오류 문구의 머리다. seal 이 있으면 대조가
// 맞은 뒤 커밋 직전에 그 트랜잭션과 원본 훑기를 넘겨 부르고, 그것이 실패하면 커밋하지 않는다(예행은 부르지 않는다 - 이관이 이관
// 기록과 바꾼 칸의 기록을 남기는 자리다). 실행기 세션이 대상 확인부터 커밋까지 잠금 셋(자기 · 스키마 배타 · 전역)을 쥔다 - 다른 실행기와 업무 쓰기가
// 그 사이에 이 원장을 바꾸지 못하므로 확인한 「빈 원장」이 커밋 때도 그대로다.
//
// ★ 세션은 원본을 다 훑은 뒤에 연다. 전역 업무 잠금은 대상 트랜잭션 동안만 쥔다 - 잘못 고른 대상(서버가 쓰는 원장)이면
// 「비어 있지 않다」로 곧장 놓는다. 원본을 훑는 동안 그 서버의 쓰기를 세워 두지 않는다.
func (s *Store) transferInto(ctx context.Context, src *Store, what string, dryRun bool,
	seal func(context.Context, *txConn, *ledgerScan) error, rep *TransferReport) error {
	if dryRun {
		what += " 예행"
	}
	return src.ReadTx(ctx, func(q Reader) error {
		sc, err := scanLedger(ctx, q, pg.ImportCell)
		if err != nil {
			return err
		}
		sc.report(rep)
		sess, err := s.openMigrateSession(ctx)
		if err != nil {
			return errors.Join(err, sc.refusal())
		}
		defer sess.release()
		var copied int
		err = s.sessionTx(ctx, sess, what, func(ctx context.Context, tx *txConn) error {
			// 대상의 거절과 원본의 사전 검사를 함께 낸다 - 한 번 돌려 고칠 것을 다 본다. 판을 읽었으면(대상이 받을 수 없어도) 원본 셈을 그
			// 판의 표에 맞춘다(forTarget).
			v, err := prepareTarget(ctx, tx)
			if v != 0 {
				sc.forTarget(v)
				sc.report(rep)
			}
			if err := errors.Join(err, sc.refusal()); err != nil {
				return err
			}
			n, err := copyTables(ctx, q, tx, v)
			if err != nil {
				return err
			}
			if err := alignSequences(ctx, tx, v, sc.floors); err != nil {
				return err
			}
			// 커밋 때 잴 것(미뤄 둔 FK)을 지금 앞당겨 잰다. 예행은 커밋하지 않으므로 이것이 없으면 본 실행이 커밋에서 받을
			// 거절을 못 본다.
			if err := settleForeignKeys(ctx, tx); err != nil {
				return err
			}
			if err := checkTarget(ctx, tx, v, sc, rep); err != nil {
				return err
			}
			if err := rep.verdict(); err != nil {
				return fmt.Errorf("%w - 커밋하지 않는다", err)
			}
			if dryRun {
				return errDryRun
			}
			if seal != nil {
				if err := seal(ctx, tx, sc); err != nil {
					return fmt.Errorf("커밋 전 기록을 남기지 못했다 - 커밋하지 않는다: %w", err)
				}
			}
			copied = n
			return nil
		})
		switch {
		// 되감기까지 성공해야 예행이 끝난 것이다. 되감기가 실패하면 sessionTx 가 errDryRun 과 함께 errRollbackFailed 를
		// 싸서 내므로, 그때는 예행 성공으로 보지 않는다.
		case dryRun && errors.Is(err, errDryRun) && !errors.Is(err, errRollbackFailed):
			return nil
		case err != nil:
			return err
		}
		rep.Copied = copied // 커밋이 성공했다
		return nil
	})
}

// VerifySQLite 는 SQLite 원장 from 과 Postgres 원장 to 를 맞댄다(표마다 행 수 · 전 칸 행 지문, identity 순번). 쓰지 않는다.
// 원본이 사전 검사에 걸리거나, 대상 값이 검사에 걸리거나, 대조가 어긋나면 보고와 함께 오류를 낸다(verdict).
func VerifySQLite(ctx context.Context, from, to string, log *slog.Logger) (TransferReport, error) {
	if log == nil {
		log = slog.Default()
	}
	tt := ParseTarget(to)
	rep := TransferReport{From: ParseTarget(from).Shown(), To: tt.Shown(), TargetChecked: true}
	src, err := openImportSource(ctx, from, log)
	if err != nil {
		return rep, err
	}
	defer src.Close()
	tgt, err := openImportTarget(tt, log)
	if err != nil {
		return rep, err
	}
	defer tgt.Close()
	// 원본을 다 훑기 전에 대상의 판부터 잰다(범위 밖 대상이면 훑을 까닭이 없다). 대조가 고르는 표 집합의 판은 대조 스냅숏 안에서
	// 다시 읽는다 - 그 사이 판올림이 끼면 이 값은 낡는다.
	if _, err := targetVersion(ctx, tgt.db); err != nil {
		return rep, err
	}
	// 대조는 원문에 이관의 바꿔 넣기만 걸어 맞댄다(pg.Cell) - 인덱스 키 상한(pg.ImportCell)은 옮겨 넣을 때만 잰다. 이미 두
	// 원장에 있는 긴 값으로 대조가 막히면 남는 처방이 감사 행을 자르는 것뿐이다.
	err = src.ReadTx(ctx, func(q Reader) error {
		sc, err := scanLedger(ctx, q, pg.Cell)
		if err != nil {
			return err
		}
		sc.report(&rep)
		return tgt.readTx(ctx, func(tx *txConn) error {
			v, err := targetVersion(ctx, tx)
			if err != nil {
				return err
			}
			sc.forTarget(v)
			sc.report(&rep)
			return checkTarget(ctx, tx, v, sc, &rep)
		})
	})
	if err != nil {
		return rep, err
	}
	logOmitted(log, rep)
	return rep, rep.verdict()
}

// logOmitted 는 대상의 판이 일부러 지운 표(rep.Omitted)를 한 줄씩 남긴다 - 보고 표를 읽지 않는 호출자에게도 그 표를 「같다」로
// 넘기지 않았다는 것과 원본의 그 표 행 수가 보이게 한다.
func logOmitted(log *slog.Logger, rep TransferReport) {
	for _, o := range rep.Omitted {
		log.Warn("대상의 판이 일부러 지운 표다 - 옮기지도 맞대지도 않았다(의도적 누락)", "table", o.Table, "since", o.Since,
			"source_rows", o.Rows)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 두 원장 열기
// ─────────────────────────────────────────────────────────────────────────────

// openImportSource 는 이관 · 대조의 원본을 읽기 전용으로 연다(importSourceDSN). 옆의 -wal 이 비어 있어야 하고
// (sourceWALRefusal), 판이 이관 판 범위(transferPlan)여야 한다. 파일을 바꾸지 않는다.
//
// ★ 더 낮은 판은 이 명령이 올리지 않는다. 이관이 읽는 SQLite 판은 이관 판 범위이고, SQLite 실행 경로가 빠진 뒤의 fd 는 그
// 아래 증분을 갖지 않는다 - 그 판을 아는 fd 로 사본을 먼저 올리라고 안내한다.
func openImportSource(ctx context.Context, path string, log *slog.Logger) (*Store, error) {
	if err := sqliteOnly(path, "이관 원본(--from)"); err != nil {
		return nil, err
	}
	if err := sourceWALRefusal(path); err != nil {
		return nil, err
	}
	s, err := openSQLiteReader(ctx, path, importSourceDSN(path), log)
	if err != nil {
		return nil, err
	}
	hasTable, v, objects, err := readMigrationState(ctx, s.db)
	if err == nil {
		err = sourceRefusal(transferPlan(hasTable, v, objects, false), v)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// transferPlan 은 이관 · 대조가 원장의 판 상태(판 v)를 어떻게 보는가다. 순수 함수다. 판 범위(pg.Transferable)의 판이면 그
// 판을 기대 판으로 재고(받는다), 아니면 그 범위의 맨 위 판(pg.TransferTop)으로 잰다 - 더 낮으면 MigrateUpgrade, 더 높으면
// MigrateReject 다. target 은 대상(Postgres 원장)인가다 - 원본(SQLite)의 맨 위는 이관 판이고, 대상은 그 위 인덱스만 더한 판까지
// 받는다(pg.ImportCeiling).
//
// ★ 판 범위 규칙은 pg.ImportFloor · pg.ImportCeiling 이고, 이 함수가 그것을 두 문(이관 · 대조의 원본 openImportSource, 대상
// targetVersion)에 건다. 범위 안이면 원본과 대상의 판이 서로 달라도 받는다 - 범위 안 판끼리는 인덱스만 다르고
// 옮길 것(pg.Tables)이 같다. 모양은 판과 따로 잰다(checkShape).
func transferPlan(hasTable bool, v, objects int, target bool) MigrationPlan {
	want := pg.TransferTop(target)
	if pg.Transferable(v, target) {
		want = v
	}
	return PlanMigration(hasTable, v, objects, want)
}

// transferRange 는 이관 판 범위를 사람에게 적는 꼴이다(「18-19」 꼴, 범위가 한 판이면 「20」 처럼 그 판만). target 은
// transferPlan 과 같다.
func transferRange(target bool) string {
	f, top := pg.ImportFloor(), pg.TransferTop(target)
	if f < top {
		return fmt.Sprintf("%d-%d", f, top)
	}
	return fmt.Sprint(top)
}

// sourceRefusal 은 원본의 판 plan(판 v)을 이관이 받지 않는 사유다. 받으면 nil 이다. 순수 함수다.
func sourceRefusal(plan MigrationPlan, v int) error {
	switch plan.Action {
	case MigrateNone:
		return nil
	case MigrateUpgrade:
		return fmt.Errorf("원본이 SQLite 판 %d 이다 - 이관은 SQLite 판 %s 의 원장만 읽고, 이 판의 fd 는 SQLite 원장을 올리지 "+
			"않는다. 마지막 SQLite 판(태그 sqlite-last)의 fd 로 원본 사본만 판올림한 뒤 다시 이관한다: "+
			"`git checkout sqlite-last && cd server && go run ./cmd/fd migrate --db <사본>`", v, transferRange(false))
	case MigrateApply:
		return fmt.Errorf("원본에 flightdeck 원장이 없다(빈 DB 다) - 옮길 것이 없다: %s", plan.Reason)
	}
	return fmt.Errorf("원본을 이관하지 않는다: %s", plan.Reason)
}

// sourceWALRefusal 은 원본 path 옆의 -wal 에 바이트가 있으면 거절한다. 없거나 비었으면 nil 이다.
//
// ★ WAL 원장은 커밋을 먼저 -wal 에 쓰고 체크포인트 때 본 파일로 옮긴다. 비지 않은 -wal 은 원본에 쓰는 서버가 아직 돌거나
// (옮긴 뒤에도 쓰기가 이어져 이관이 그것을 잃는다) 비정상 종료로 체크포인트가 안 된 것이다. 어느 쪽이든 여기서 멈춘다.
// 거꾸로 `cp fd.db` 로 뜬 사본은 -wal 을 안 데려가 그 커밋을 잃는데, 이관과 대조가 둘 다 그 사본을 읽으므로 둘 다 맞다고
// 한다 - 이 검사도 그것은 못 본다. 그래서 처방이 VACUUM INTO 다(README 「SQLite 원장을 Postgres 로 옮기기」).
func sourceWALRefusal(path string) error {
	wal := path + "-wal"
	n, err := fileBytes(wal)
	switch {
	case err != nil:
		return fmt.Errorf("원본의 -wal 을 재지 못했다(path=%q): %w", clip(wal, 200), err)
	case n == 0:
		return nil
	}
	return fmt.Errorf("원본 옆 -wal 에 %d 바이트가 있다(path=%q) - 원본에 쓰는 서버가 아직 돌거나, 비정상 종료로 본 파일에 "+
		"안 옮긴 커밋이다. 서버를 내린 뒤 다시 돌리고, 그래도 남으면 `sqlite3 <원본> \"VACUUM INTO '<사본>'\"` 으로 뜬 사본을 "+
		"--from 에 준다(cp 로 뜬 사본은 -wal 의 커밋을 잃는다)", n, clip(wal, 200))
}

// fileBytes 는 파일 p 의 바이트 수다. 없으면 0 이다. 그 밖에 재지 못한 것(권한 · 고리 링크 · 입출력)은 오류다 - 없는 것으로
// 보지 않는다.
func fileBytes(p string) (int64, error) {
	fi, err := os.Stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, err
	}
	return fi.Size(), nil
}

// openImportTarget 은 이관 · 대조의 대상(Postgres 원장)을 판 재기 없이 연다. 판은 부르는 쪽이 잰다(prepareTarget ·
// targetVersion) - 이관은 기동과 다른 조건(빈 원장)을 본다.
func openImportTarget(t Target, log *slog.Logger) (*Store, error) {
	if !t.Postgres() {
		return nil, fmt.Errorf("대상은 Postgres 접속 URL 이어야 한다(--db 또는 FD_DB, 지금 %s) - SQLite 에서 SQLite 로는 옮기지 않는다",
			clip(t.Shown(), 200))
	}
	return openPG(t, log, lockTimeout)
}

// targetVersion 은 대상 원장이 이관 판 범위(transferPlan)에 있는가와, 있으면 그 판이다. 이관 카탈로그(pg.Tables)가 그 범위의
// 모양이고, 판이 이관 밖 표 · 칸을 가지면(pg.PGOnlyAt · pg.PGOnlyColumnsAt) 그것은 따로 잰다(pgOnlyPristine).
func targetVersion(ctx context.Context, q catalogReader) (int, error) {
	hasTable, v, objects, err := readMigrationState(ctx, q)
	if err != nil {
		return 0, fmt.Errorf("대상의 판을 재지 못했다: %w", err)
	}
	plan := transferPlan(hasTable, v, objects, true)
	switch plan.Action {
	case MigrateNone:
		return v, nil
	case MigrateApply:
		return 0, fmt.Errorf("대상이 빈 DB 다 - 먼저 이관 판까지 깔아라: 초사용자나 소유 역할(%s)로 `fd migrate --db <대상> --to %d --require-empty`",
			pg.OwnerRole, pg.ImportVersion)
	}
	return 0, fmt.Errorf("대상이 이관 판 범위(%s)가 아니다: %s", transferRange(true), plan.Reason)
}

// pgOnlyPristine 은 판 v 의 대상이 이관 밖에 더한 것이 처음 그대로인가다: 그 판이 가져야 할 이관 밖 표(pg.PGOnlyAt)가 모두 있고
// 비었고, 더한 칸(pg.PGOnlyColumnsAt)이 모두 증분이 만든 모양 그대로이고 모두 NULL 이다. 아니면 그 표 · 칸 이름을 대고 거절한다.
// 이관의 빈 대상 검사(targetReady - 예행과 본 실행)와 대조(checkTarget)가 이 하나를 지난다 - 판 22 · 23 대상은 그 표 · 칸을 묻지
// 않는다.
//
// ★ 왜 비어야 하나: SQLite 원본에는 그 표 · 칸이 없으니 옮긴 원장의 그 표는 비고 그 칸은 모두 NULL 이어야 같다. 행 · 값이 있으면
// 서버가 이미 쓴 원장이다 - 이관은 빈 원장에만 쓰고, 대조는 그것을 원본과 맞댈 길이 없다(행 비교는 옮기는 칸만 읽는다 - 이 검사가
// 없으면 고정 하나를 넣은 원장이 「맞다」를 낸다). 표 · 칸이 없거나 모양이 다르면 그 판의 증분이 만든 것을 누가 지우거나 바꾼
// 원장이다.
// ★ 있는지는 카탈로그로 먼저 잰다. 없는 표 · 칸을 바로 읽으면 트랜잭션이 깨져 사유 대신 42P01 · 42703 이 나간다.
//
// ★ 「있다」는 public 스키마의 **일반 표**(relkind 'r')다. 이름만 풀면(to_regclass) 같은 이름의 빈 뷰 · 다른 스키마의 표도 「있고
// 비었다」가 되어, 증분이 만든 표가 없는 원장을 받는다. 세기도 public 으로 못 박는다.
// ★ 그 판까지의 증분이 일부러 지운 옮기는 표(pg.RetiredAt)는 반대로 **없어야** 한다(retiredAbsent) - 같은 한 자리에서 잰다.
func pgOnlyPristine(ctx context.Context, q Reader, v int) error {
	if err := retiredAbsent(ctx, q, v); err != nil {
		return err
	}
	for _, t := range pg.PGOnlyAt(v) {
		kind, ok, err := ledgerRelKind(ctx, q, t.Name)
		switch {
		case err != nil:
			return fmt.Errorf("대상의 %s 가 있는지 재지 못했다: %w", t.Name, err)
		case !ok:
			return fmt.Errorf("대상(판 %d)에 이관 밖 표 %s 가 없다 - 판 %d 의 증분이 만든 표를 누가 지운 원장이다. 이관 · 대조는 그 판의 "+
				"모양이 온전한 원장만 받는다", v, t.Name, t.Since)
		case kind != "r":
			return fmt.Errorf("대상(판 %d)의 이관 밖 %s 가 일반 표가 아니다(relkind %q - 뷰 · 외부 표 · 분할 표 따위) - 판 %d 의 증분이 "+
				"만든 표를 누가 바꾼 원장이다. 이관 · 대조는 그 판의 모양이 온전한 원장만 받는다", v, t.Name, kind, t.Since)
		}
		var n int64
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM public.`+t.Name).Scan(&n); err != nil {
			return fmt.Errorf("대상의 %s 를 재지 못했다: %w", t.Name, err)
		}
		if n > 0 {
			return fmt.Errorf("대상의 이관 밖 표 %s 에 행이 있다(%d행) - SQLite 원본에는 그 표가 없어, 옮긴 원장의 그 표는 비어 있어야 한다. "+
				"서버가 이미 쓴 원장이다", t.Name, n)
		}
	}
	for _, c := range pg.PGOnlyColumnsAt(v) {
		if err := addedColumnPristine(ctx, q, v, c); err != nil {
			return err
		}
	}
	return nil
}

// retiredAbsent 는 판 v 의 대상 원장 스키마에 그 판까지의 증분이 일부러 지운 옮기는 표(pg.RetiredAt - 판 38 의 session_inbox)의 이름이
// 없는가다. 그 이름의 관계(표 · 뷰 · 색인 · 시퀀스 무엇이든)가 있으면 그 이름을 대고 거절한다 - 그 관계와 행은 건드리지 않는다.
// pgOnlyPristine(이관의 빈 대상 검사와 대조의 한 자리)과 이관 대상을 까는 판올림의 빈 대상 검사(requireEmptyTarget)가 부른다.
//
// ★ 왜 재나: 「의도적 누락」(TransferReport.Omitted)은 그 판의 원장에 그 표가 **실제로 없을 때만** 참이다. 판 기록만 믿으면 누가 같은
// 이름의 표를 다시 만들고 행을 넣은 원장에서 이관은 그 표를 건너뛰고(pg.TablesAt) 대조는 「맞다」를 낸다 - 행이 있는 원장을 빈 원장 ·
// 같은 원장으로 받는다.
func retiredAbsent(ctx context.Context, q Reader, v int) error {
	for _, gone := range pg.RetiredAt(v) {
		kind, ok, err := ledgerRelKind(ctx, q, gone.Table)
		switch {
		case err != nil:
			return fmt.Errorf("대상에 %s 가 없는지 재지 못했다: %w", gone.Table, err)
		case ok:
			return fmt.Errorf("대상(판 %d)에 판 %d 의 증분이 지운 표 %s 가 있다(relkind %q) - 누가 다시 만든 원장이다. 이관 · 대조는 그 판의 "+
				"모양이 온전한 원장만 받고, 그 이름의 관계와 행은 건드리지 않는다", v, gone.To, gone.Table, kind)
		}
	}
	return nil
}

// addedColumnPristine 은 판 v 의 대상에서 더한 칸 c 가 증분이 만든 모양 그대로이고 모두 NULL 인가다(pgOnlyPristine). 모양은 이렇다:
// public 의 일반 표 c.Table 에 지워지지 않은 칸으로 있고, 형이 c.Col.Kind 이고, NULL 을 받고, 기본값 · identity · 생성식이 없고, 그
// 칸에 걸린 제약이 증분의 CHECK(c.Check · c.CheckDef) 하나뿐이고 검증됐다(NOT VALID 가 아니다).
//
// ★ 제약까지 재는 까닭: CHECK 를 지우거나 NOT VALID 로 바꾼 원장은 「모두 NULL」이어도 그 판의 원장이 아니다 - 이관 · 대조는 그
// 판의 모양이 온전한 원장만 받는다(표 갈래의 일반 표 검사와 같은 결).
func addedColumnPristine(ctx context.Context, q Reader, v int, c pg.AddedColumn) error {
	name := c.Table + "." + c.Col.Name
	changed := func(what string) error {
		return fmt.Errorf("대상(판 %d)의 이관 밖 칸 %s 가 %s - 판 %d 의 증분이 만든 칸을 누가 바꾼 원장이다. 이관 · 대조는 그 판의 모양이 "+
			"온전한 원장만 받는다", v, name, what, c.Since)
	}
	var typ, identity, generated string
	var notNull, hasDef bool
	err := q.QueryRowContext(ctx, `SELECT format_type(a.atttypid, a.atttypmod), a.attnotnull, a.atthasdef, a.attidentity::text,
			a.attgenerated::text
		FROM pg_attribute a JOIN pg_class t ON t.oid = a.attrelid JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE n.nspname = 'public' AND t.relname = ? AND t.relkind = 'r' AND a.attname = ? AND a.attnum > 0 AND NOT a.attisdropped`,
		c.Table, c.Col.Name).Scan(&typ, &notNull, &hasDef, &identity, &generated)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("대상(판 %d)에 이관 밖 칸 %s 가 없다 - 판 %d 의 증분이 만든 칸을 누가 지운 원장이다. 이관 · 대조는 그 판의 "+
			"모양이 온전한 원장만 받는다", v, name, c.Since)
	case err != nil:
		return fmt.Errorf("대상의 칸 %s 가 있는지 재지 못했다: %w", name, err)
	case typ != c.Col.Kind.String():
		return changed(fmt.Sprintf("%s 형이다(증분은 %s 로 만든다)", typ, c.Col.Kind))
	case identity != "" || generated != "":
		return changed("identity · 생성 칸이다") // 생성 칸도 atthasdef 가 참이라 기본값보다 먼저 가른다
	case notNull:
		return changed("NOT NULL 이다")
	case hasDef:
		return changed("기본값을 갖는다")
	}
	// 제약은 이름과 pg_get_constraintdef 꼴로 맞댄다 - 검사 안 한 제약(NOT VALID)은 그 꼴 끝에 「NOT VALID」가 붙어 다르게 나온다.
	var cons []string
	err = eachRow(ctx, q, `SELECT k.conname::text, pg_get_constraintdef(k.oid)
		FROM pg_constraint k JOIN pg_class t ON t.oid = k.conrelid JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attname = ?
		WHERE n.nspname = 'public' AND t.relname = ? AND a.attnum = ANY(k.conkey)
		ORDER BY 1`, []any{c.Col.Name, c.Table}, name+" 의 제약", func(r *rowSet) error {
		var con, def string
		if err := r.Scan(&con, &def); err != nil {
			return err
		}
		cons = append(cons, con+" "+def)
		return nil
	})
	if err != nil {
		return err
	}
	var want []string
	if c.Check != "" {
		want = append(want, c.Check+" "+c.CheckDef)
	}
	if !slices.Equal(cons, want) {
		return changed(fmt.Sprintf("다른 제약을 갖는다(%s - 증분은 %s)", listOrNone(cons), listOrNone(want)))
	}
	var n int64
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM public.`+c.Table+` WHERE `+c.Col.Name+` IS NOT NULL`).Scan(&n); err != nil {
		return fmt.Errorf("대상의 칸 %s 를 재지 못했다: %w", name, err)
	}
	if n > 0 {
		return fmt.Errorf("대상(판 %d)의 이관 밖 칸 %s 에 값이 있다(%d행) - SQLite 원본에는 그 칸이 없어, 옮긴 원장에서는 모두 NULL 이어야 "+
			"한다. 서버가 이미 쓴 원장이다", v, name, n)
	}
	return nil
}

// listOrNone 은 목록을 「 · 」로 잇는다. 비면 「없음」이다.
func listOrNone(xs []string) string {
	if len(xs) == 0 {
		return "없음"
	}
	return strings.Join(xs, " · ")
}

// prepareTarget 은 옮기기 트랜잭션 tx 를 대상에 맞춘다: 판을 재고, 붙은 다른 연결이 없는지 재고(soleClient), 소유 역할로
// 바꿔 타고, FK 검사를 미루고, 대상이 받을 수 있는지 잰다(targetReady). 본 실행과 예행이 이 하나를 지난다.
//
// ★ 판은 역할을 바꾸기 전에 잰다. 기준선을 안 깐 DB 에는 소유 역할이 없을 수 있고, 그때의 처방은 「이관 판까지 깔아라」다.
// ★ 붙은 연결도 역할을 바꾸기 전에 잰다. 초사용자로 붙었으면 그때는 남의 연결의 종류까지 보인다(soleClient).
// ★ 소유 역할이어야 하는 까닭: identity 시퀀스를 다시 시작하는 것(ALTER SEQUENCE)은 시퀀스의 주인만 하고, 순번을 읽는
// 권한(SELECT)도 앱 역할에는 없다. 앱 역할로 붙으면 여기서 거절한다 - 예행도 같다.
// ★ 판을 읽었으면 뒤 단계가 거절해도 그 판을 낸다(0 은 판을 못 읽음) - 부르는 쪽이 원본 셈을 그 판의 표에 맞춰 거절 사유를 낸다
// (ledgerScan.forTarget).
func prepareTarget(ctx context.Context, tx *txConn) (int, error) {
	v, err := targetVersion(ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := soleClient(ctx, tx, "대상"); err != nil {
		return v, err
	}
	eng := tx.dialect()
	if role := eng.stepRole(); role != "" {
		if _, err := tx.ExecContext(ctx, role); err != nil {
			return v, fmt.Errorf("소유 역할(%s)로 바꿔 타지 못했다 - 접속 계정이 초사용자나 그 역할의 멤버여야 한다: %w", pg.OwnerRole, err)
		}
	}
	if _, err := tx.ExecContext(ctx, deferForeignKeys); err != nil {
		return v, fmt.Errorf("FK 검사 미루기 실패: %w", err)
	}
	return v, targetReady(ctx, tx, v)
}

// targetReady 는 판 v 의 대상 원장이 옮기기를 받을 수 있는가다: 로케일 관문을 지나고, 업무 표가 전부 비었고, 순번이 번호를 낸
// 적이 없고(issuedSequences), 그 판의 이관 밖 표 · 칸이 처음 그대로다(pgOnlyPristine). q 는 소유 역할로 바꿔 탄 옮기기 트랜잭션이다(시퀀스를
// 읽는 권한).
//
// ★ 빈 원장에만 쓴다. 행이 있는 원장에 얹으면 무엇이 원본의 것인지 가를 수 없고, 추가 전용 표(judgment · event ·
// item_revision)는 잘못 얹은 행을 지울 수도 없다.
// ★ 행을 다 지운 원장도 시퀀스가 번호를 냈으면 빈 원장이 아니다. 이미 낸 번호는 원장 밖(받아 간 쪽)에 남아 있을 수
// 있는데, 이관이 순번을 원본의 번호로 되감으면 그 번호를 다시 낸다.
func targetReady(ctx context.Context, q dbtx, v int) error {
	if err := localeGate(ctx, q); err != nil {
		return err
	}
	if err := pgOnlyPristine(ctx, q, v); err != nil {
		return err
	}
	busy, err := occupied(ctx, q, pg.TablesAt(v))
	if err != nil {
		return err
	}
	if len(busy) > 0 {
		return fmt.Errorf("대상이 비어 있지 않다(행이 있는 표 · 번호를 낸 순번: %s) - 이관은 빈 원장에만 쓴다", strings.Join(busy, ", "))
	}
	return nil
}

// requireEmptyTarget 은 이관 대상을 까는 판올림(`fd migrate --to 22 --require-empty`)의 빈 대상 검사다. 실행기 세션(잠금을 쥔 연결)
// 에서 판을 잰 직후, 판 · 스키마를 바꾸기 **전에** 돈다: 판 기록이 없는 빈 DB 이거나, 판이 target 이하이고 있는 원장 표가 모두
// 비었고 번호를 낸 순번 · 이관 기록이 없어야 한다(occupied). 판 재기(readMigrationState)가 읽은 객체 수까지 받아, 실행기의 판정
// (PlanMigration)이 거절할 DB(판 기록 없이 사용자 표 객체가 있다 · 판 기록 없는 객체)도 여기서 같은 기준으로 거절한다.
//
// ★ 이관은 빈 원장에만 쓴다(targetReady). 그 검사가 이관에서야 서면 그 앞의 판올림이 이미 남의 원장(배포 이름 FD_PG_INSTANCE ·
// DB 이름을 잘못 골랐다)을 올린 뒤다 - 판올림은 되돌릴 수 없다.
// ★ 기준선만 깐 빈 원장(앞 실행이 판올림 뒤 · 이관 전에 섰다)은 받는다 - 다시 붙여 넣은 절차가 그 자리에서 잇는다.
// ★ 판이 낮은 원장에는 그 판에 없는 표가 있다 - 있는 표만 잰다(to_regclass). 이관 밖 표(pg.PGOnlyTables)도 있으면 함께 잰다 -
// 이 판정은 판 target 이하의 원장만 받으므로 보통은 없다. 옮기는 표는 원장의 판이 갖는 것(pg.TablesAt)이다 - 그 판이 걷은 표(pg.RetiredAt)는
// 행을 세는 대신 **없어야** 한다(retiredAbsent - 이관의 빈 대상 검사 targetReady 와 같은 부재 검사, 같은 사유). 걷은 이름에 누가 표를 다시
// 만들고 행을 넣은 원장을 재기 · 판올림만 「빈 원장」으로 받고 이관은 거절하면, 업그레이드의 가 가 커밋 여부를 잘못 읽는다.
//
// ★ 판을 바꾸지 않는 재기(ProbeEmptyTarget - `fd migrate --require-empty --dry-run`)가 같은 함수를 잠금 없는 연결로, 같은 판 재기
// 값으로 부른다(q). 객체 수를 버리면 판 기록 없이 행이 든 표가 남은 DB 를 재기만 받고 실행기는 거절한다.
// ★ 행 없는 사본의 이관도 커밋하면 이관 기록(MovedRecordSQL)을 남긴다 - 행 · 순번만 재면 그 원장을 「커밋 전」으로 낸다(occupied).
func requireEmptyTarget(ctx context.Context, q Reader, hasTable bool, dbVersion, objects, target int) error {
	if dbVersion > target {
		return fmt.Errorf("대상이 비어 있지 않다(판 %d 원장 - 이관 대상 판 %d 보다 높다) - --require-empty: 판을 바꾸지 않았다. "+
			"이관 대상은 빈 원장이다: 배포 이름(FD_PG_INSTANCE) · DB(FD_PG_DATABASE)가 새 원장을 가리키는지 본다", dbVersion, target)
	}
	if plan := PlanMigration(hasTable, dbVersion, objects, target); plan.Action == MigrateReject {
		return fmt.Errorf("대상이 비어 있지 않다(%s) - --require-empty: 판을 바꾸지 않았다. 이관 대상은 빈 원장이다: 배포 이름"+
			"(FD_PG_INSTANCE) · DB(FD_PG_DATABASE)가 새 원장을 가리키는지 본다", plan.Reason)
	}
	if !hasTable {
		return nil
	}
	if err := retiredAbsent(ctx, q, dbVersion); err != nil {
		return fmt.Errorf("%w - --require-empty: 판을 바꾸지 않았다", err)
	}
	var present []pg.Table
	for _, t := range append(pg.TablesAt(dbVersion), pg.PGOnlyTables()...) {
		var ok bool
		if err := q.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, t.Name).Scan(&ok); err != nil {
			return fmt.Errorf("대상의 %s 가 있는지 재지 못했다: %w", t.Name, err)
		}
		if ok {
			present = append(present, t)
		}
	}
	busy, err := occupied(ctx, q, present)
	if err != nil {
		return err
	}
	if len(busy) > 0 {
		return fmt.Errorf("대상이 비어 있지 않다(행이 있는 표 · 번호를 낸 순번: %s) - --require-empty: 판을 바꾸지 않았다. 이관 대상은 "+
			"빈 원장이다: 배포 이름(FD_PG_INSTANCE) · DB(FD_PG_DATABASE)가 새 원장을 가리키는지 본다", strings.Join(busy, ", "))
	}
	return nil
}

// occupied 는 tables 가운데 행이 있는 표, 번호를 낸 identity 순번(issuedSequences), 그리고 이관 기록(movedRecorded - 커밋한 이관이
// 판 표에 남긴다)이다. 비면 빈 원장이다. 이관의 빈 대상 검사(targetReady)와 이관 대상을 까는 판올림의 빈 대상 검사
// (requireEmptyTarget)가 이 하나를 지난다.
// ★ 이관 기록이 커밋의 증거다 - 행 없는 사본을 옮긴 원장은 행도 순번도 없다. 그 기록이 있는 원장은 빈 원장이 아니다(다시 옮기지
// 않는다, 업그레이드의 가 가 「커밋 전」으로 내지 않는다).
func occupied(ctx context.Context, q Reader, tables []pg.Table) ([]string, error) {
	var busy []string
	for _, t := range tables {
		var has bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+t.Name+`)`).Scan(&has); err != nil {
			return nil, fmt.Errorf("대상의 %s 를 재지 못했다: %w", t.Name, err)
		}
		if has {
			busy = append(busy, t.Name)
		}
	}
	issued, err := issuedSequences(ctx, q, tables)
	if err != nil {
		return nil, err
	}
	busy = append(busy, issued...)
	moved, err := movedRecorded(ctx, q)
	if err != nil {
		return nil, err
	}
	if moved {
		busy = append(busy, "schema_version 의 이관 기록")
	}
	return busy, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 대상(Postgres)의 순번 · FK
// ─────────────────────────────────────────────────────────────────────────────

// identityNext 는 판 v 의 대상의 identity 시퀀스마다 다음에 낼 번호다(그 판의 옮기는 표 - pg.TablesAt). 행의 최고값은 보지 않는다 -
// identity 는 시퀀스로만 낸다. 시퀀스를 읽는 권한이 있어야 한다(readIdentity).
func identityNext(ctx context.Context, q Reader, v int) (map[string]int64, error) {
	out := map[string]int64{}
	for _, t := range pg.TablesAt(v) {
		c, ok := t.Identity()
		if !ok {
			continue
		}
		seq, err := readIdentity(ctx, q, t.Name, c.Name)
		if err != nil {
			return nil, err
		}
		out[t.Name] = pg.NextValue(seq.last, seq.called)
	}
	return out, nil
}

// issuedSequences 는 대상의 tables 에서 이미 번호를 낸 identity 시퀀스다(빈 원장 검사 occupied 의 한 축). 비면 하나도 안 냈다.
func issuedSequences(ctx context.Context, q Reader, tables []pg.Table) ([]string, error) {
	var out []string
	for _, t := range tables {
		c, ok := t.Identity()
		if !ok {
			continue
		}
		seq, err := readIdentity(ctx, q, t.Name, c.Name)
		if err != nil {
			return nil, err
		}
		// 새 기준선의 순번은 (시작값, 아직 안 냄)이다. 번호를 냈거나(called), 앞선 이관이 RESTART 로 옮겨 둔 순번(called 가
		// 거짓이어도 last ≠ 시작값)은 그 번호까지 이미 쓰인 원장의 흔적이다 - 다시 옮기면 순번을 되감아 낸 번호를 다시 낸다.
		if seq.called || seq.last != seq.start {
			out = append(out, fmt.Sprintf("%s.%s 순번(다음 번호 %d)", t.Name, c.Name, pg.NextValue(seq.last, seq.called)))
		}
	}
	return out, nil
}

// alignSequences 는 판 v 의 대상(그 판의 옮기는 표 - pg.TablesAt)의 identity 시퀀스마다 다음 번호를 원본에서 발급된 번호(floors -
// pg.Floor) 다음으로 다시 시작한다(pg.Sequence). 발급된 적 없는 표도 맞춘다 - 대조(checkTarget)가 모든 identity 를 같은 규칙으로 잰다.
//
// ★ setval 이 아니라 ALTER SEQUENCE 다. setval 은 트랜잭션 밖의 일이라 되감기지 않는다 - 예행이나 대조에 걸려 되감긴 이관이
// 순번만 바꿔 놓고, 다시 돌린 이관은 그 순번을 「번호를 낸 시퀀스」로 보고 거절한다. ALTER SEQUENCE 는 트랜잭션에 묶인다.
func alignSequences(ctx context.Context, tx *txConn, v int, floors map[string]int64) error {
	for _, t := range pg.TablesAt(v) {
		c, ok := t.Identity()
		if !ok {
			continue
		}
		seq, err := readIdentity(ctx, tx, t.Name, c.Name)
		if err != nil {
			return err
		}
		// DDL 은 자리표시를 못 받는다. 이름은 카탈로그가 준 것이고(pg_get_serial_sequence 가 필요하면 따옴표를 붙인다)
		// 번호는 정수다.
		stmt := "ALTER SEQUENCE " + seq.name + " RESTART WITH " + strconv.FormatInt(pg.Sequence(floors[t.Name]), 10)
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s.%s 순번 맞추기 실패: %w", t.Name, c.Name, err)
		}
	}
	return nil
}

// settleForeignKeys 는 대상에 미뤄 둔 FK 를 지금 잰다(SET CONSTRAINTS ALL IMMEDIATE - 위반이면 이 문장이 실패한다).
func settleForeignKeys(ctx context.Context, tx *txConn) error {
	if _, err := tx.ExecContext(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fmt.Errorf("미뤄 둔 FK 검사에 걸렸다: %w", err)
	}
	return nil
}

// soleClient 는 Postgres 원장 q 에 이 연결(pg_backend_pid) 말고 붙은 클라이언트가 없는지 잰다. 있으면 처방(서버를 내려라)과
// 남은 연결의 역할 · application_name 을 실은 거절이다. what 은 문구의 머리(원본 · 대상)다. 둘 다 종류가 가려진 연결에도
// 보인다 - fd 서버는 application_name 을 싣지 않으니 역할(앱 역할)로 알아본다.
//
// ★ 이 실행이 그 원장에 연 연결은 하나다. 원본은 스냅숏 하나(ReadTx), 대상은 실행기 세션의 연결 하나에서 옮기고, 그 앞의
// 질의(열기의 핑 · 연결 인자 되읽기)는 같은 연결을 풀에서 다시 꺼낸 것이다 - 질의를 겹쳐 열지 않는다.
// ★ 종류(backend_type)를 못 읽는 연결도 센다. pg_stat_activity 는 초사용자 · pg_read_all_stats · 그 연결의 역할(의 멤버)이
// 아니면 남의 연결의 종류를 NULL 로 가린다 - 서버(앱 역할)와 실행기(소유 역할의 멤버)는 역할이 달라 가려진다. 가려진 것
// 중 사용자가 있는 연결(usesysid)만 센다 - autovacuum 같은 서버 안 일꾼은 사용자가 없다.
func soleClient(ctx context.Context, q Reader, what string) error {
	var others []string
	err := eachRow(ctx, q, `SELECT pid, coalesce(usename::text, ''), coalesce(application_name, '') FROM pg_catalog.pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid()
		  AND (backend_type = 'client backend' OR (backend_type IS NULL AND usesysid IS NOT NULL))
		ORDER BY pid`, nil, what+"에 붙은 연결", func(r *rowSet) error {
		var pid int64
		var role, app string
		if err := r.Scan(&pid, &role, &app); err != nil {
			return err
		}
		if app == "" {
			app = "없음"
		}
		others = append(others, fmt.Sprintf("pid %d(역할 %s · application_name %s)", pid, clip(role, 64), clip(app, 64)))
		return nil
	})
	if err != nil {
		return err
	}
	if len(others) == 0 {
		return nil
	}
	n := len(others)
	if n > pg.MaxListed {
		others = append(others[:pg.MaxListed], fmt.Sprintf("외 %d 개", n-pg.MaxListed))
	}
	return fmt.Errorf("%s 원장에 이 실행 말고 붙은 연결이 %d 개 있다: %s - 그 원장을 쓰는 서버(fd serve)를 내리고 남은 연결을 "+
		"닫은 뒤 다시 돌려라. 붙은 채로 옮기면 원본은 스냅숏 뒤의 쓰기를 잃고(커밋 전 대조는 같은 스냅숏을 봐 맞다고 한다), 대상은 "+
		"옮기는 트랜잭션에 쓰기가 끼어든다", what, n, strings.Join(others, ", "))
}

// ─────────────────────────────────────────────────────────────────────────────
// 원본 훑기 - 사전 검사 · 행 표지 · 발급 번호
// ─────────────────────────────────────────────────────────────────────────────

// ledgerScan 은 원본 1차 훑기의 결과다.
type ledgerScan struct {
	cells cellTally
	rows  []TableRows
	marks map[string][]pg.RowMark
	// floors 는 identity 가 있는 표마다 원본에서 발급된 가장 큰 번호다(pg.Floor).
	floors map[string]int64
	// attribution 은 원본의 소유자 귀속 축이다(readAttribution).
	attribution Attribution
}

// cellTally 는 훑기 한 번이 칸 규칙(cellRule)에서 센 것이다: 걸린 칸(faults), 바꿔 넣은 칸의 갈래(rewrites)와 그 칸 전부
// (rewritten - 상한 없이, 원래 바이트와 함께), 표마다 바꿔 넣은 칸이 하나라도 있는 행의 수(rewrittenRows). 원본의 사전 검사와 대조가
// 읽은 대상 값이 같은 셈을 쓴다. 표마다 가르는 까닭: 대상의 판이 일부러 지운 표의 셈은 그 판을 안 뒤에 걷는다(drop).
type cellTally struct {
	faults        tally[pg.Fault]
	rewrites      tally[pg.Rewrite]
	rewritten     []rewrittenCell
	rewrittenRows map[string]int
}

// row 는 표 t 의 행 하나(r)에서 걸린 칸과 바꿔 넣은 칸을 센다. key 는 그 행의 좌표다.
func (ct *cellTally) row(t pg.Table, r cellRow, key string) {
	rewritten := false
	for i, c := range t.Cols {
		if f := r.faults[i]; f != "" {
			ct.faults.add(t.Name, c.Name, f, pg.FaultLabel(key, c, r.read[i], f))
		}
		if rw := r.rewrites[i]; rw != "" {
			ct.rewrites.add(t.Name, c.Name, rw, key)
			ct.rewritten = append(ct.rewritten, newRewrittenCell(t, r, i))
			rewritten = true
		}
	}
	if rewritten {
		if ct.rewrittenRows == nil {
			ct.rewrittenRows = map[string]int{}
		}
		ct.rewrittenRows[t.Name]++
	}
}

// rows 는 바꿔 넣은 칸이 하나라도 있는 행의 수다(표 전부).
func (ct *cellTally) rows() int {
	n := 0
	for _, k := range ct.rewrittenRows {
		n += k
	}
	return n
}

// drop 은 표 table 의 셈(걸린 칸 · 바꿔 넣은 칸 · 그 행 수)을 걷는다. 같은 표로 거듭 불러도 같다.
func (ct *cellTally) drop(table string) {
	ct.faults.drop(table)
	ct.rewrites.drop(table)
	ct.rewritten = slices.DeleteFunc(ct.rewritten, func(c rewrittenCell) bool { return c.Table == table })
	delete(ct.rewrittenRows, table)
}

// tally 는 칸을 갈래(표 · 칸 · 사유)마다 센다.
type tally[R ~string] struct {
	groups []CellGroup[R]
	at     map[tallyAt[R]]int // groups 안의 자리
}

type tallyAt[R ~string] struct {
	table, column string
	reason        R
}

// drop 은 표 table 의 갈래를 걷는다(남은 갈래의 차례는 그대로).
func (tl *tally[R]) drop(table string) {
	groups := tl.groups
	tl.groups, tl.at = nil, nil
	for _, g := range groups {
		if g.Table == table {
			continue
		}
		if tl.at == nil {
			tl.at = map[tallyAt[R]]int{}
		}
		tl.at[tallyAt[R]{g.Table, g.Column, g.Reason}] = len(tl.groups)
		tl.groups = append(tl.groups, g)
	}
}

func (tl *tally[R]) add(table, column string, r R, key string) {
	at := tallyAt[R]{table, column, r}
	i, ok := tl.at[at]
	if !ok {
		if tl.at == nil {
			tl.at = map[tallyAt[R]]int{}
		}
		i = len(tl.groups)
		tl.at[at] = i
		tl.groups = append(tl.groups, CellGroup[R]{Table: table, Column: column, Reason: r})
	}
	g := &tl.groups[i]
	g.Count++
	if len(g.Keys) < pg.MaxListed {
		g.Keys = append(g.Keys, key)
	}
}

// groupCount 는 갈래들에 든 칸의 수다.
func groupCount[R ~string](groups []CellGroup[R]) int {
	n := 0
	for _, g := range groups {
		n += g.Count
	}
	return n
}

func (sc *ledgerScan) report(rep *TransferReport) {
	rep.Faults, rep.Rewrites, rep.RewrittenRows, rep.Rows = sc.cells.faults.groups, sc.cells.rewrites.groups,
		sc.cells.rows(), sc.rows
	rep.Attribution = sc.attribution
}

// forTarget 은 훑기를 판 v 의 대상에 맞춘다: 그 판이 일부러 지운 표(pg.RetiredAt)의 칸 검사 · 바꿔 넣기 · 부모 없는 행 셈을 걷는다 - 그 표는
// 옮기지도 맞대지도 않으므로(「의도적 누락」 - copyTables · checkTarget) 그 값이 이관 · 대조를 막거나(refusal) 바꾼 칸 기록에 오르지 않는다.
// 행 수(rows · marks)는 남긴다 - 보고가 원본의 그 표 행 수를 적는다(Omitted). 같은 v 로 거듭 불러도 같다.
//
// ★ 훑기는 대상의 판을 읽기 전에 돈다(transferInto 는 원본을 다 훑은 뒤 대상 세션을 연다). 그래서 걷기는 판을 읽은 자리에서 부르고,
// 그 뒤 보고를 다시 싣는다(report). 판을 못 읽었으면 걷지 않는다 - 어느 표를 옮길지 모르면 원본 전부로 거절한다.
// ★ 걷은 표를 부모로 삼는 표는 없다(폐기 증분의 DROP 은 CASCADE 없이 돌아, 자식이 있으면 판이 안 오른다) - 걷은 표의 부모 없는 행 셈만
// 걷으면 된다.
func (sc *ledgerScan) forTarget(v int) {
	for _, gone := range pg.RetiredAt(v) {
		sc.cells.drop(gone.Table)
	}
}

// refusal 은 사전 검사에 걸린 것이 있으면 그 수와 다음 수를 담은 오류다.
//
// ★ 인덱스 키 상한(pg.FaultTooLong)에 걸린 행은 고치라고 하지 않는다. 그 칸은 추가 전용 감사 원장(event)의 것이라 행을 자르면
// 원본과 옮긴 원장이 달라진다 - 표 · 칸 · 기본키를 실어 이슈로 알려 달라고 한다.
func (sc *ledgerScan) refusal() error {
	n := groupCount(sc.cells.faults.groups)
	if n == 0 {
		return nil
	}
	tooLong, other := 0, 0
	for _, g := range sc.cells.faults.groups {
		if g.Reason == pg.FaultTooLong {
			tooLong += g.Count
		} else {
			other += g.Count
		}
	}
	var next []string
	if other > 0 {
		next = append(next, "원본 사본에서 걸린 행을 고친 뒤 다시 돌려라")
	}
	if tooLong > 0 {
		next = append(next, fmt.Sprintf("인덱스 키 상한을 넘는 %d 건은 행을 고치지 말고(추가 전용 감사 원장이다 - 자르면 원본과 "+
			"달라진다) 위 표 · 칸 · 행 좌표를 실어 이슈로 알려 달라", tooLong))
	}
	return fmt.Errorf("사전 검사에 %d 건(%d 갈래)이 걸렸다 - 아무것도 쓰지 않는다. %s", n, len(sc.cells.faults.groups),
		strings.Join(next, ". "))
}

// scanLedger 는 SQLite 원본을 한 번 훑는다: 표 · 칸 모양을 재고, 표마다 행을 읽어 칸마다 규칙 cell(사전 검사 · 바꿔 넣기)을
// 걸고, 행 표지와 발급 번호(sqlite_sequence)를 모은다. 끝에 부모 없는 행을 잰다. q 는 원본의 읽기 트랜잭션이다. cell 은 원본
// 값에 거는 규칙이다: 옮겨 넣을 때는 NUL 을 바꿔 넣고 인덱스 키 상한까지 재는 pg.ImportCell, 대조는 이미 두 원장에 있는 원문에
// 이관의 바꿔 넣기만 거는 pg.Cell 이다.
//
// ★ 판은 재지 않는다 - 열 때 쟀다(openImportSource). 원본은 -wal 이 빈 읽기 전용 파일이라 연 뒤에 판이 안 바뀐다.
func scanLedger(ctx context.Context, q Reader, cell cellRule) (*ledgerScan, error) {
	if err := checkShape(ctx, q, engineSQLite); err != nil {
		return nil, err
	}
	held, err := sqliteSequences(ctx, q)
	if err != nil {
		return nil, err
	}
	sc := &ledgerScan{marks: map[string][]pg.RowMark{}, floors: map[string]int64{}}
	for _, t := range pg.Tables() {
		marks, maxID, err := scanTable(ctx, q, t, true, cell, &sc.cells)
		if err != nil {
			return nil, err
		}
		if _, ok := t.Identity(); ok {
			sc.floors[t.Name] = pg.Floor(t, maxID, held[t.Name])
		}
		sc.marks[t.Name] = marks
		sc.rows = append(sc.rows, TableRows{Table: t.Name, Rows: len(marks)})
	}
	if err := foreignKeyFaults(ctx, q, &sc.cells.faults); err != nil {
		return nil, err
	}
	if sc.attribution, err = readAttribution(ctx, q); err != nil {
		return nil, err
	}
	return sc, nil
}

// scanTable 은 표 t 를 읽어 행 표지(칸 선언 순서 · cell 을 지난 값)와 identity 칸의 최고값을 내고, 칸 규칙에 걸리거나 바뀐
// 칸과 기본키 · UNIQUE 칸 묶음이 앞 행과 겹치는 행(pg.FaultUnique)을 ct 에 센다. 원본 훑기(이관은 pg.ImportCell, 대조는
// pg.Cell)와 대상 대조(pg.SettledCell)가 이 하나로 읽는다 - 대조의 두 쪽이 같은 꼴을 잰다. 원본 쪽 값은 바꿔 넣은
// 값이라 행 표지 · 겹침도 옮긴 값으로 잰다.
//
// ★ 겹침은 글 · bytea 칸이 든 묶음만 잰다(pg.Table.Mergeable). SQLite 의 제약이 원본 값의 겹침은 이미 막았고, 옮기며 다른 두 값이
// 같아지는 자리는 그 칸뿐이다(글 칸의 BLOB 이 같은 바이트의 글과 같아진다). NUL 바꿔 넣기로는 나지 않는다 - 묶음의 칸은 다
// 식별자 칸이라 그 NUL 은 바꾸지 않고 거절한다(pg.FaultIdentNUL). 정수 기본키뿐인 큰 표(event)의 지문을 들고 있지 않는다.
func scanTable(ctx context.Context, q Reader, t pg.Table, sqlite bool, cell cellRule, ct *cellTally) (marks []pg.RowMark, maxID int64, err error) {
	id, hasID := t.Identity()
	idAt := t.Index(id.Name)
	var uniques []pg.Unique
	for _, u := range t.Uniques() {
		if t.Mergeable(u) {
			uniques = append(uniques, u)
		}
	}
	seen := make([]map[[32]byte]bool, len(uniques))
	for i := range seen {
		seen[i] = map[[32]byte]bool{}
	}
	err = eachCells(ctx, q, t, sqlite, cell, func(r cellRow) error {
		m := t.Mark(r.vals)
		ct.row(t, r, m.Key)
		for i, u := range uniques {
			if h, ok := t.UniquePrint(u, r.vals); ok {
				if seen[i][h] {
					ct.faults.add(t.Name, strings.Join(u.Cols, ","), pg.FaultUnique, m.Key)
				}
				seen[i][h] = true
			}
		}
		if hasID {
			if n, ok := r.vals[idAt].(int64); ok {
				maxID = max(maxID, n)
			}
		}
		marks = append(marks, m)
		return nil
	})
	return marks, maxID, err
}

// checkShape 는 원본(엔진 eng)의 표 · 칸이 이관 카탈로그(pg.Tables)와 같은지 잰다. 이관 판 범위면 같아야 한다 - 다르면 손으로
// 고친 원장이고, 모르는 칸을 버리거나 없는 칸을 지어내지 않으려고 거절한다. 카탈로그를 읽는 질의는 엔진마다 하나(tablesQuery ·
// columnsQuery)이고 맞대는 규칙은 한 벌이다.
func checkShape(ctx context.Context, q Reader, eng engine) error {
	names, err := strings1(ctx, q, tablesQuery(eng))
	if err != nil {
		return fmt.Errorf("원본의 표 목록을 읽지 못했다: %w", err)
	}
	want := map[string]pg.Table{}
	for _, t := range pg.Tables() {
		want[t.Name] = t
	}
	var bad []string
	for _, n := range names {
		if _, ok := want[n]; !ok && !pg.LeftBehind(n) {
			bad = append(bad, "모르는 표 "+n)
		}
	}
	for _, t := range pg.Tables() {
		cols, err := strings1(ctx, q, columnsQuery(eng), t.Name)
		if err != nil {
			return fmt.Errorf("원본 %s 의 칸을 읽지 못했다: %w", t.Name, err)
		}
		switch exp := t.DeclaredColumns(eng == engineSQLite); {
		case len(cols) == 0:
			bad = append(bad, "없는 표 "+t.Name)
		case !slices.Equal(cols, exp):
			bad = append(bad, fmt.Sprintf("%s 의 칸 %v(기대 %v)", t.Name, cols, exp))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("원본의 모양이 판 %s 과 다르다(%s) - 손으로 고친 원장은 옮기지 않는다",
			transferRange(eng != engineSQLite), strings.Join(bad, "; "))
	}
	return nil
}

// sqliteSequences 는 sqlite_sequence 의 표 → 발급한 최고 번호다. AUTOINCREMENT 는 지워진 번호를 다시 내지 않으므로
// 이 값이 max(id) 보다 클 수 있다.
func sqliteSequences(ctx context.Context, q Reader) (map[string]int64, error) {
	out := map[string]int64{}
	err := eachRow(ctx, q, `SELECT name, seq FROM sqlite_sequence`, nil, "원본 sqlite_sequence", func(r *rowSet) error {
		var name string
		var seq sql.NullInt64
		if err := r.Scan(&name, &seq); err != nil {
			return err
		}
		out[name] = seq.Int64
		return nil
	})
	return out, err
}

// foreignKeyFaults 는 SQLite 원본에서 부모가 없는 행을 사전 검사에 싣는다(PRAGMA foreign_key_check). 기준선은 커밋 때 그
// 행을 거절한다. 좌표는 rowid 다(그 표를 `WHERE rowid = N` 으로 찾는다).
func foreignKeyFaults(ctx context.Context, q Reader, ft *tally[pg.Fault]) error {
	type miss struct {
		table, parent string
		rowid         sql.NullInt64
		fkid          int
	}
	var misses []miss
	err := eachRow(ctx, q, `SELECT "table", rowid, parent, fkid FROM pragma_foreign_key_check`, nil, "원본 FK 검사",
		func(r *rowSet) error {
			var m miss
			if err := r.Scan(&m.table, &m.rowid, &m.parent, &m.fkid); err != nil {
				return err
			}
			misses = append(misses, m)
			return nil
		})
	if err != nil {
		return err
	}
	// 칸 이름은 훑기가 끝난 뒤 읽는다 - 결과를 연 채로 같은 트랜잭션에 질의를 겹치지 않는다.
	for _, m := range misses {
		cols, err := strings1(ctx, q, `SELECT "from" FROM pragma_foreign_key_list(?) WHERE id = ? ORDER BY seq`, m.table, m.fkid)
		if err != nil {
			return fmt.Errorf("원본 %s 의 FK 칸: %w", m.table, err)
		}
		key := "rowid=" + strconv.FormatInt(m.rowid.Int64, 10) + " → " + m.parent
		ft.add(m.table, strings.Join(cols, ","), pg.FaultForeignKey, key)
	}
	return nil
}

// strings1 은 첫 칸이 글인 질의의 값 목록이다.
func strings1(ctx context.Context, q Reader, query string, args ...any) ([]string, error) {
	var out []string
	err := eachRow(ctx, q, query, args, "목록", func(r *rowSet) error {
		var v string
		if err := r.Scan(&v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// cellRule 은 읽은 칸 하나를 기준선 값으로 옮기고 거절 사유나 바꿔 넣은 갈래를 내는 규칙이다: 이관의 SQLite 원본은 pg.Cell
// (옮겨 넣을 때는 키 상한까지 재는 pg.ImportCell), 변환 없이 맞대는 옮긴 대상은 pg.SettledCell.
type cellRule func(pg.Column, any) (any, pg.Fault, pg.Rewrite)

// cellRow 는 eachCells 가 읽은 행 하나다(칸 선언 순서): 원장에서 읽은 그대로(read), 칸 규칙을 지난 값(vals), 그 거절 사유와
// 바꿔 넣은 갈래.
type cellRow struct {
	read, vals []any
	faults     []pg.Fault
	rewrites   []pg.Rewrite
}

// eachCells 는 표 t 의 행을 차례로 읽어 칸마다 기준선 값으로 옮긴 것(cell)과 그 거절 사유 · 바꿔 넣은 갈래를 fn 에 준다.
// sqlite 면 rowid 자리 칸을 rowid 로 읽는다. 두 원장이 이 하나로 읽는다 - 대조의 두 쪽이 같은 꼴을 잰다.
//
// ★ 행(cellRow)의 조각은 행마다 새로 만든다. fn 이 그것을 붙들어도(묶음 INSERT · 바꾼 칸의 기록) 다음 행이 덮지 않는다.
func eachCells(ctx context.Context, q Reader, t pg.Table, sqlite bool, cell cellRule, fn func(cellRow) error) error {
	return eachRow(ctx, q, t.SelectSQL(sqlite), nil, t.Name, func(rs *rowSet) error {
		r := cellRow{read: make([]any, len(t.Cols)), vals: make([]any, len(t.Cols)),
			faults: make([]pg.Fault, len(t.Cols)), rewrites: make([]pg.Rewrite, len(t.Cols))}
		ptrs := make([]any, len(t.Cols))
		for i := range r.read {
			ptrs[i] = &r.read[i]
		}
		if err := rs.Scan(ptrs...); err != nil {
			return err
		}
		for i, c := range t.Cols {
			r.vals[i], r.faults[i], r.rewrites[i] = cell(c, r.read[i])
		}
		return fn(r)
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// 옮기기 · 순번 · 대조
// ─────────────────────────────────────────────────────────────────────────────

// 묶음 INSERT 의 상한. 행 수와 값 바이트 중 먼저 닿는 쪽에서 끊는다. 자리표시 수는 두 엔진 중 작은 상한(SQLite 의
// SQLITE_MAX_VARIABLE_NUMBER 32766, Postgres 65535) 아래로 맞춘다.
const (
	batchRows    = 500
	batchBytes   = 8 << 20
	maxPlaceArgs = 32766
)

// copyTables 는 SQLite 원본 q 의 표 가운데 판 v 의 대상이 갖는 것(pg.TablesAt) 전부를 대상 트랜잭션 tx 에 FK 순서로 넣고 넣은 행 수를
// 낸다. 그 판이 일부러 지운 표(pg.RetiredAt)의 행은 옮기지 않는다 - 대조가 「의도적 누락」으로 적는다(checkTarget). 값은 이관의 규칙
// (pg.ImportCell - 1차 훑기와 같은 규칙)을 지난 값이다 - 원본 그대로이고, 자유 글의 NUL 만 정해진 규칙으로 바뀐다(pg.Rewrite).
// identity 칸도 옛 번호 그대로다(pg.Table.InsertSQL 이 identity 칸에 손으로 정한 값을 받게 하는 구절을 붙인다).
func copyTables(ctx context.Context, q Reader, tx *txConn, v int) (int, error) {
	total := 0
	for _, t := range pg.TablesAt(v) {
		limit := min(batchRows, maxPlaceArgs/len(t.Cols))
		var args []any
		rows, size := 0, 0
		flush := func() error {
			if rows == 0 {
				return nil
			}
			if _, err := tx.ExecContext(ctx, t.InsertSQL(rows), args...); err != nil {
				return fmt.Errorf("대상에 넣기 실패: %w", err)
			}
			total += rows
			args, rows, size = args[:0], 0, 0
			return nil
		}
		err := eachCells(ctx, q, t, true, pg.ImportCell, func(r cellRow) error {
			args = append(args, r.vals...)
			rows++
			for _, v := range r.vals {
				switch x := v.(type) {
				case string:
					size += len(x)
				case []byte:
					size += len(x)
				}
			}
			if rows >= limit || size >= batchBytes {
				return flush()
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		if err := flush(); err != nil {
			return total, err
		}
	}
	return total, nil
}

// checkTarget 은 판 v 의 대상 r(to)을 원본 훑기 sc 와 맞대 rep 에 싣는다. 그 판의 이관 밖 표 · 칸이 처음 그대로가 아니면(표가
// 없거나 행이 있다, 칸이 없거나 모양이 다르거나 값이 있다) 대조 전에 거절한다(pgOnlyPristine) - v 는 부르는 쪽이 r 과 같은 트랜잭션에서 읽은 판이다. 맞대는 것: 표마다 행 지문의 다중집합(pg.Compare), identity 마다 다음
// 번호(identityNext), 그리고 읽은 대상 값이 값 검사(pg.SettledCell - 변환 없이, 글 칸의 NUL 이 없고 저장 갈래까지 칸 타입이어야
// 한다)에 걸린 것(rep.TargetFaults). 원본 쪽 표지는 원본의 규칙을 지난 값이라, NUL 을 바꿔 넣은 행도 옮긴 값끼리 맞댄다. 판정은
// rep.verdict 다. 이관의 커밋 전 대조와 `fd migrate verify` 가 이 하나를 쓴다.
//
// ★ 맞대는 표는 판 v 의 대상이 갖는 옮기는 표다(pg.TablesAt). 그 판이 일부러 지운 표(pg.RetiredAt)는 「같다」로 넘기지 않고
// rep.Omitted 에 원본의 그 표 행 수와 함께 적는다 - 판정에는 들지 않는다(그 판의 원장에 그 표가 없는 것이 온전한 모양이다).
func checkTarget(ctx context.Context, r Reader, v int, sc *ledgerScan, rep *TransferReport) error {
	if err := pgOnlyPristine(ctx, r, v); err != nil {
		return err
	}
	next, err := identityNext(ctx, r, v)
	if err != nil {
		return err
	}
	var tables []pg.TableCheck
	var seqs []pg.SequenceCheck
	var cells cellTally
	for _, t := range pg.TablesAt(v) {
		marks, _, err := scanTable(ctx, r, t, false, pg.SettledCell, &cells)
		if err != nil {
			return fmt.Errorf("대상 %w", err)
		}
		tables = append(tables, pg.Compare(t.Name, sc.marks[t.Name], marks))
		if c, ok := t.Identity(); ok {
			seqs = append(seqs, pg.SequenceCheck{Table: t.Name, Column: c.Name, Floor: sc.floors[t.Name],
				Next: next[t.Name]})
		}
	}
	var omitted []OmittedTable
	for _, gone := range pg.RetiredAt(v) {
		omitted = append(omitted, OmittedTable{Table: gone.Table, Since: gone.To, Rows: len(sc.marks[gone.Table])})
	}
	rep.Tables, rep.Sequences, rep.TargetFaults, rep.Omitted = tables, seqs, cells.faults.groups, omitted
	return nil
}

// identitySeq 는 대상 identity 칸 하나의 시퀀스다.
type identitySeq struct {
	// name 은 카탈로그가 준 시퀀스 이름이다(pg_get_serial_sequence - 필요하면 따옴표가 붙어 있어 문장에 그대로 넣는다).
	name string
	// last · called 는 시퀀스의 last_value · is_called 다. called 가 거짓이면 아직 번호를 낸 적이 없다(다음이 last 다).
	last   int64
	called bool
	// start 는 시퀀스의 시작값(pg_sequence.seqstart)이다. RESTART 는 이것을 안 바꾼다 - 새 기준선은 last = start 다.
	start int64
}

// readIdentity 는 대상 표 table 의 identity 칸 col 의 시퀀스를 읽는다. 시퀀스를 읽는 권한(SELECT)이 있어야 한다 - 소유
// 역할에는 있고 앱 역할에는 없다.
func readIdentity(ctx context.Context, r Reader, table, col string) (identitySeq, error) {
	var name sql.NullString
	if err := r.QueryRowContext(ctx, `SELECT pg_get_serial_sequence(?, ?)`, table, col).Scan(&name); err != nil {
		return identitySeq{}, fmt.Errorf("%s.%s 의 시퀀스를 찾지 못했다: %w", table, col, err)
	}
	if !name.Valid {
		return identitySeq{}, fmt.Errorf("%s.%s 에 identity 시퀀스가 없다", table, col)
	}
	seq := identitySeq{name: name.String}
	if err := r.QueryRowContext(ctx, `SELECT last_value, is_called FROM `+seq.name).Scan(&seq.last, &seq.called); err != nil {
		return identitySeq{}, fmt.Errorf("%s.%s 의 순번을 읽지 못했다(시퀀스를 읽는 권한은 소유 역할에 있다): %w", table, col, err)
	}
	if err := r.QueryRowContext(ctx, `SELECT seqstart FROM pg_sequence WHERE seqrelid = ?::regclass`, seq.name).Scan(&seq.start); err != nil {
		return identitySeq{}, fmt.Errorf("%s.%s 의 순번 시작값을 읽지 못했다: %w", table, col, err)
	}
	return seq, nil
}
