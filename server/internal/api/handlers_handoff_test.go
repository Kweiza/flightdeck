package api

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// handoffReady 는 넘길 사람 차례 카드 id 를 만들고 관리자 기기의 조정 대화(admSess - 띄운 claude 로 세운다)를 받을 대상으로 세운다. 낸 값은
// 그 카드를 admSess 로 넘기는 본문이다(화면이 본 차례 · 세대 = 진입 id).
func (u uiEnv) handoffReady(t *testing.T, id string) map[string]any {
	t.Helper()
	u.card(t, id)
	u.rawExec(`UPDATE session SET harness = 'claude', launched_attended = true, launched_at = '2026-01-01T00:00:00.000000Z' WHERE id = ` +
		sqlLit(u.admSess))
	turn, err := strconv.ParseInt(u.rawCell(`SELECT max(id) FROM event WHERE kind = 'item.human_turn' AND payload::json->>'item' = `+sqlLit(id)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"to": map[string]any{"session": u.admSess, "cc": "cc-adm"},
		"cards": []map[string]any{{"project": testProject, "item": id, "expected_turn": turn, "expected_mark": turn}}}
}

// TestHandoffRecordLivesInTheBoardNamespace - 넘기기의 멱등 기록은 보드 이름 공간(rc - BoardIdemKey) 아래에만 있다: 주체 범위 키
// 그대로에는 기록이 없다(옛 판 미들웨어는 그 키만 찾아 재인가 없이 재생한다). 같은 키 · 같은 본문은 첫 응답의 재생이고(넘김 노트 하나),
// 같은 원문 키를 다른 쓰기(카드 댓글)에 쓰면 두 이름 공간을 서로 보고 409 다(원장 변화 0).
func TestHandoffRecordLivesInTheBoardNamespace(t *testing.T) {
	u := newUIEnv(t)
	body := u.handoffReady(t, "hand-ns")
	first := u.write(http.MethodPost, handoffPath, body, u.adm, withKey("hns-1"))
	if first.Code != http.StatusOK {
		t.Fatalf("넘기기 = %d %s", first.Code, first.Body.String())
	}
	keys := u.rawCell("SELECT string_agg(key, '|') FROM idempotency WHERE key LIKE '% hns-1'")
	if !strings.HasPrefix(keys, "rc ") || !strings.HasSuffix(keys, " hns-1") || strings.Contains(keys, "|") {
		t.Fatalf("멱등 기록 키 = %q, 바라는 것 rc 이름 공간 아래 하나(주체 범위 키 그대로에는 없음)", keys)
	}
	notes := func() string {
		return u.rawCell(`SELECT count(*) FROM judgment_link l JOIN judgment j ON j.id = l.judgment_id
			WHERE l.target_kind = 'item' AND l.target_id = 'hand-ns'`)
	}
	before := notes()
	again := u.write(http.MethodPost, handoffPath, body, u.adm, withKey("hns-1"))
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
		t.Fatalf("같은 키 다시 = %d(재생 %q) %s, 바라는 것 첫 응답의 재생", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if after := notes(); after != before {
		t.Fatalf("재생이 넘김 노트를 더 썼다: %s → %s", before, after)
	}
	print := u.ledgerPrint()
	w := u.write(http.MethodPost, "/api/v1/items/w1/act", map[string]any{"project": testProject, "action": "note", "text": "같은 키"},
		u.adm, withKey("hns-1"))
	if w.Code != http.StatusConflict {
		t.Fatalf("넘기기 키를 쓴 댓글 = %d %s, 바라는 것 409", w.Code, w.Body.String())
	}
	if ch := businessChange(print, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("키 충돌이 바꾼 표 %v", ch)
	}
}
