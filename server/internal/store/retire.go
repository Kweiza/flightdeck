package store

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 폐기 증분(pg.RetiredOf - 038 의 session_inbox)의 올림 관문. 내림 쪽(되살리기 · 이름 재기)은 store.go 의 restoreRetired · retiredRefusal 이다.
// 셋 다 기준선의 그 표 문장(pg.BaselineDDL)을 한 자리에서 읽는다 - 사본을 두지 않는다.

// retireGate 는 폐기 증분 m 의 DROP 을 돌리기 직전, 같은 트랜잭션에서 지울 표를 잠그고 그 모양(retiredShape)이 기준선의 그 표 모양과 같은지
// 잰다. 다르면 아무것도 안 바꾸고 거절한다 - 그 표와 행은 그대로 남고 판도 그대로다. 더하기 증분 · 기준선 단이면 할 일이 없다. stepBody 가
// 소유 역할로 바꿔 탄 뒤 부른다(기준 모양의 주인이 그 역할이다).
//
// ★ 왜 재나: 판 번호만 보면, 판 37 에서 원래 표를 다른 이름으로 옮겨 두고 같은 이름에 다른 표(다른 칸 · 같은 주인)를 둔 원장에서 038 이 그
// 다른 표를 행과 함께 지운다. 038 이 버려도 되는 것은 기준선이 만든 그 표(덧없는 받는 곳 관측)의 행뿐이다. 모양이 같은 표라도 기준선 밖의
// 객체를 그 표에 묶어 두었으면(OWNED BY 시퀀스 따위 - CASCADE 없이도 DROP 이 함께 지운다) 거절한다(retiredShapeSQL 의 dep 줄).
// ★ 잠금이 먼저다(ACCESS EXCLUSIVE, 원장 스키마로 한정한 이름 - inLedger). 잰 모양과 지우는 표가 같은 표 · 같은 순간이다.
// ★ 기준 모양은 베낀 글이 아니라 기준선 문장을 이 트랜잭션에서 실제로 돌려 얻는다(baselineShape) - 카탈로그가 낸 표기끼리 맞대므로 Postgres
// 판의 표기(기본값 · 제약 글)에 흔들리지 않는다. 그 사본 표는 재자마자 지운다 - 거절이든 아니든 트랜잭션 밖으로 남지 않는다.
func retireGate(ctx context.Context, tx *txConn, m Migration) error {
	if m.base {
		return nil
	}
	shape, ok := downShape(m)
	if !ok || shape.Retired == "" {
		return nil
	}
	table := shape.Retired
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+inLedger(table)+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("증분 %d(%s)가 지울 표 %s 를 잠그지 못했다(없거나 소유 역할이 못 잠근다) - 판을 올리지 않는다: %w",
			m.To, m.Name, inLedger(table), err)
	}
	have, err := retiredShape(ctx, tx, table)
	if err != nil {
		return err
	}
	want, err := baselineShape(ctx, tx, table)
	if err != nil {
		return err
	}
	if extra, missing := lineDiff(want, have); len(extra) > 0 || len(missing) > 0 {
		return fmt.Errorf("증분 %d(%s)가 지울 %s 가 기준선이 만든 그 표의 모양이 아니다(기준선에 없는 것: %s · 빠진 것: %s) - 같은 이름의 다른 "+
			"표일 수 있다. 그 표와 행을 그대로 두고 판을 올리지 않는다. 그 이름의 표를 기준선 꼴로 되돌리거나 비운 뒤 다시 돌려라",
			m.To, m.Name, inLedger(table), listOrNone(extra), listOrNone(missing))
	}
	return nil
}

// retireProbe 는 기준 모양을 잴 사본 표 · 색인 · 제약 이름의 머리다(baselineShape). 원장의 어떤 이름과도 안 겹치게 고른 글이다 - 겹치면
// 사본을 만들다 실패해 올림이 선다(덮지 않는다).
const retireProbe = "fd_probe_"

// baselineShape 는 기준선이 표 table 을 만드는 문장(pg.BaselineDDL)을 이름에 retireProbe 를 붙여 원장 스키마에 돌리고, 그 사본의 모양을 재
// 머리를 걷은 뒤(원래 이름으로) 사본을 지운다. 이름 찾기는 부르는 쪽이 원장 스키마에 묶었다(stepBody 의 ledgerPin) - FK 는 원장의 표를 가리킨다.
func baselineShape(ctx context.Context, tx *txConn, table string) ([]string, error) {
	stmts, names, ok := pg.BaselineDDL(table)
	if !ok {
		return nil, fmt.Errorf("폐기 표 %s 의 기준선 꼴을 이 판이 못 읽는다", table)
	}
	for _, q := range probeDDL(stmts, names) {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return nil, fmt.Errorf("폐기 표 %s 의 기준 모양 사본을 만들지 못했다: %w", table, err)
		}
	}
	shape, err := retiredShape(ctx, tx, retireProbe+table)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE "+inLedger(retireProbe+table)); err != nil {
		return nil, fmt.Errorf("폐기 표 %s 의 기준 모양 사본을 지우지 못했다: %w", table, err)
	}
	for i, l := range shape {
		shape[i] = strings.ReplaceAll(l, retireProbe, "")
	}
	slices.Sort(shape)
	return shape, nil
}

// probeDDL 은 기준선 문장 stmts 에서 그 문장이 짓는 이름 names(표 · 기본키 색인 · 색인)를 낱말 단위로 retireProbe 를 붙인 이름으로 바꾼다.
// 순수 함수다. 이름에서 저절로 지어지는 이름(기본키 · FK · CHECK 제약)은 바뀐 표 이름에서 다시 지어져 같은 머리를 갖는다.
func probeDDL(stmts, names []string) []string {
	out := slices.Clone(stmts)
	for _, n := range names {
		word := regexp.MustCompile(`\b` + regexp.QuoteMeta(n) + `\b`)
		for i := range out {
			out[i] = word.ReplaceAllLiteralString(out[i], retireProbe+n)
		}
	}
	return out
}

// retiredShapeSQL 은 원장 스키마의 표 하나(인자 - 원장 스키마로 한정한 이름)의 모양을 줄로 낸다: 관계(종류 · 지속성 · 주인), 칸마다 한 줄
// (살아 있는 칸 안의 차례 - 지운 칸의 빈 번호는 안 센다 - · 이름 · 형 · NOT NULL · 기본값 · identity · 생성식), 제약(이름 · 정의), 색인(정의 -
// 이름과 표 포함), 그리고 DROP 이 함께 지우는 종속(dep - 종류 · 이름). 칸을 줄마다 두어 거절 사유가 다른 칸만 댄다. 권한은 안 잰다 - 걷을
// 표의 모양이 아니다.
//
// ★ dep 줄: pg_depend 에서 이 표를 가리키는 정상(n) 밖의 종속 - CASCADE 없는 DROP TABLE 이 저절로 지우는 것(자동 a · 내부 i · 분할 P · S)이다.
// OWNED BY 로 칸에 묶은 시퀀스(그 번호 상태째), 트리거, 규칙, 정책, 확장 통계, 발행 소속이 여기 든다 - 칸 · 제약 · 색인이 기준선과 같아도
// 038 이 그것들까지 지우지 않게 기준 사본의 종속과 맞댄다. 제약 · 기본값 · 색인은 위 줄이 정의로 재므로 뺀다. TOAST 표는 이름에 oid 가 들어
// 종류만 적는다(칸이 같으면 둘 다 있다). 정상 종속(뷰 · 다른 표의 FK · 그 행 형을 쓰는 칸)은 DROP 을 거절시키므로 잴 까닭이 없다. 한 겹만
// 잰다: 행을 담는 것(시퀀스 · 표)이 저절로 지워지는 길은 이 표에 바로 묶인 것뿐이다 - 시퀀스의 OWNED BY 는 표 칸만 받고, 분할 표는 위
// 관계 줄(relkind)이 거절한다.
const retiredShapeSQL = `
	WITH r AS (SELECT CAST(? AS regclass) AS oid)
	SELECT 'rel ' || c.relkind::text || ' ' || c.relpersistence::text || ' ' || pg_get_userbyid(c.relowner) FROM pg_class c, r WHERE c.oid = r.oid
	UNION ALL
	SELECT format('col %s %s %s notnull=%s default=%s identity=%s generated=%s', row_number() OVER (ORDER BY a.attnum), a.attname,
	    format_type(a.atttypid, a.atttypmod), a.attnotnull, coalesce(pg_get_expr(d.adbin, d.adrelid), '-'), a.attidentity, a.attgenerated)
	  FROM r JOIN pg_attribute a ON a.attrelid = r.oid LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
	  WHERE a.attnum > 0 AND NOT a.attisdropped
	UNION ALL
	SELECT 'con ' || k.conname || ' ' || pg_get_constraintdef(k.oid) FROM pg_constraint k, r WHERE k.conrelid = r.oid
	UNION ALL
	SELECT 'idx ' || pg_get_indexdef(i.indexrelid) FROM pg_index i, r WHERE i.indrelid = r.oid
	UNION ALL
	SELECT DISTINCT 'dep ' || CASE WHEN o.type = 'toast table' THEN o.type ELSE o.type || ' ' || o.identity END
	  FROM r JOIN pg_depend d ON d.refclassid = 'pg_class'::regclass AND d.refobjid = r.oid AND d.deptype <> 'n'
	  CROSS JOIN LATERAL pg_identify_object(d.classid, d.objid, d.objsubid) o
	  WHERE d.classid NOT IN ('pg_constraint'::regclass, 'pg_attrdef'::regclass) AND o.type <> 'index'`

// retiredShape 는 원장 스키마의 표 table 의 모양 줄(retiredShapeSQL)이다(정렬). retireGate 가 지울 표와 기준 사본에 같은 질의로 잰다.
func retiredShape(ctx context.Context, q Reader, table string) ([]string, error) {
	var out []string
	err := eachRow(ctx, q, retiredShapeSQL, []any{inLedger(table)}, table+" 의 모양", func(r *rowSet) error {
		var l string
		if err := r.Scan(&l); err != nil {
			return err
		}
		out = append(out, l)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(out)
	return out, nil
}

// lineDiff 는 줄 목록 a 에서 b 로 가며 더해진 줄과 빠진 줄이다(정렬). 순수 함수다.
func lineDiff(a, b []string) (added, removed []string) {
	for _, l := range b {
		if !slices.Contains(a, l) {
			added = append(added, l)
		}
	}
	for _, l := range a {
		if !slices.Contains(b, l) {
			removed = append(removed, l)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	return added, removed
}
