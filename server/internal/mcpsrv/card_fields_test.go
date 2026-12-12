package mcpsrv

import (
	"strings"
	"testing"
)

// TestAddDecisionFieldThroughTool 은 add 도구의 decision 칸이 엄격 디코드를 지나 서비스에 실리는지(body 없이 decision 만으로 등록),
// 그리고 손 꼴 결정 본문의 거절이 하위 코드를 에이전트가 읽는 글에 싣는지 본다.
func TestAddDecisionFieldThroughTool(t *testing.T) {
	repo := newRepo(t)
	svc, st := newSvc(t)
	// 결정 칸 카드는 사람 차례로 들어 담당자가 있어야 한다 - 소유자 계정을 둔다.
	if _, err := st.DB().Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	srv := newServer(t, svc, repo, fullEnv(repo))
	decision := map[string]any{
		"question": "어느 쪽?", "background": "둘이 있다.",
		"options":   []map[string]any{{"name": "가", "body": "가 설명"}, {"name": "나", "body": "나 설명"}},
		"recommend": map[string]any{"name": "나", "why": "나가 낫다."},
	}
	frames := serve(t, srv,
		call("add", map[string]any{"id": "dec", "title": "고를 일", "decision": decision,
			"lines": map[string]any{"human": []string{"본다"}}}),
		call("add", map[string]any{"id": "hand", "title": "t", "body": "### 질문\n무엇?\n### 보기: 가\n하나\n### 보기: 나\n둘\n선택: 가 / 나"}),
	)
	if len(frames) != 2 {
		t.Fatalf("응답 %d개", len(frames))
	}
	if text, isErr := toolText(t, frames[0]); isErr {
		t.Fatalf("decision 칸 add 가 거절됐다:\n%s", text)
	}
	const want = "### 질문\n어느 쪽?\n### 배경\n둘이 있다.\n### 보기: 가\n가 설명\n### 보기: 나 (추천)\n나 설명\n### 추천\n→ 나\n나가 낫다.\n" +
		"선택: 가 | 나 (추천)\n\n사람: 본다"
	var body string
	if err := st.DB().QueryRow(`SELECT body FROM item WHERE id = 'dec'`).Scan(&body); err != nil || body != want {
		t.Fatalf("저장 본문 %q %v", body, err)
	}
	text, isErr := toolText(t, frames[1])
	if !isErr || !strings.Contains(text, "decision_handwritten") {
		t.Fatalf("손 꼴 결정 거절에 하위 코드가 없다(isErr=%v):\n%s", isErr, text)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id = 'hand'`); n != 0 {
		t.Fatalf("거절인데 항목 %d", n)
	}
}
