package service

import (
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/store"
)

// MediaFor 는 att 줄을 그 대상의 참조와 맞댄다: 참조가 있고 첨부 행도 있으면(Stored) 저장 사실을 싣고, 참조만 있고 행이 없거나 참조가 없으면
// 「참조할 수 없는 첨부」다. 그 밖의 줄은 갈래 그대로다. 줄이 없어도 null 이 아니라 빈 목록이다.
func TestMediaForMatchesRefs(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	body := "그림: att:sha256:" + a + " x.png\n그림: att:sha256:" + b + " y.png\n파일: att:sha256:" + c + " z.txt\n그림: ~/old.png"
	refs := map[string]store.AttachmentRefRow{
		a: {SHA: a, Stored: true, Mime: "image/png", Size: 7},
		b: {SHA: b, Stored: false},
	}
	got := MediaFor(body, refs)
	if len(got) != 4 {
		t.Fatalf("줄 수 %d: %+v", len(got), got)
	}
	if got[0].State != "att" || got[0].Class != blob.ClassImage || got[0].Size != 7 || got[0].Mime != "image/png" {
		t.Errorf("참조 · 행 있음 = %+v", got[0])
	}
	if got[1].State != MediaUnreferenced || got[1].Size != 0 {
		t.Errorf("행 없는 참조 = %+v", got[1])
	}
	if got[2].State != MediaUnreferenced {
		t.Errorf("참조 없음 = %+v", got[2])
	}
	if got[3].State != "legacy" {
		t.Errorf("옛 경로 = %+v", got[3])
	}
	if m := MediaFor("본문만", nil); m == nil || len(m) != 0 {
		t.Errorf("줄 없음 = %#v", m)
	}
}

// TestMediaForUncheckedKeepsLines 는 참조 대조를 못 읽었을 때(refs nil)의 꼴이다: att 줄만 「확인 못 함」(unchecked)이고 못 올림 · 경로 · 주소
// 줄은 그대로 남는다 - 첨부 줄은 본문 나머지에서 빠지므로 목록째 비우면 그 줄이 화면 어디에도 없다. 대조를 읽은 대상의 빈 표(참조 없음)는
// 「참조할 수 없음」이지 「확인 못 함」이 아니다.
func TestMediaForUncheckedKeepsLines(t *testing.T) {
	a := strings.Repeat("a", 64)
	body := "그림: att:sha256:" + a + " x.png\n파일: (못 올림: y.txt, 빈 파일)\n그림: /old/z.png\n링크 아님\n영상: https://v.example/a.mp4"
	got := MediaFor(body, nil)
	want := []string{MediaUnchecked, "failed", "legacy", "url"}
	if len(got) != len(want) {
		t.Fatalf("줄 수 %d: %+v", len(got), got)
	}
	for i, w := range want {
		if got[i].State != w {
			t.Errorf("%d: %+v, want %s", i, got[i], w)
		}
	}
	if got[0].Name != "x.png" || got[1].Name != "y.txt" {
		t.Errorf("이름이 사라졌다: %+v", got)
	}
	var m mediaRefs = indexMediaRefs(nil)
	if r := m.item("없는 카드", true); r == nil || MediaFor(body, r)[0].State != MediaUnreferenced {
		t.Errorf("읽은 빈 대조가 「확인 못 함」이 됐다")
	}
	if m.item("x", false) != nil || m.judgment("x", false) != nil {
		t.Errorf("못 읽은 대조가 nil 이 아니다")
	}
}

// TestMediaForJudgesNamePerLine 는 보드도 서버 참조 채우기와 같은 줄 판정을 따르는지 잠근다: 같은 sha 의 정상명 줄은 바이트를 부르고,
// 거절명 줄은 그 sha 가 참조여도 「참조할 수 없는 첨부」이며 Text 가 고정 사유다(참조 대조를 못 읽었어도 이름으로 가른다).
func TestMediaForJudgesNamePerLine(t *testing.T) {
	a := strings.Repeat("a", 64)
	body := "그림: att:sha256:" + a + " 화면.png\n그림: att:sha256:" + a + " id_rsa.png\n그림: att:sha256:" + a + " a/.env.png/"
	got := MediaFor(body, map[string]store.AttachmentRefRow{a: {SHA: a, Stored: true, Mime: "image/png", Size: 7}})
	if len(got) != 3 || got[0].State != "att" || got[0].Text != "" {
		t.Fatalf("정상명 줄 = %+v", got)
	}
	if got[1].State != MediaUnreferenced || got[1].Text != "비밀 꼴 이름" || got[1].Size != 0 {
		t.Errorf("거절명 줄 = %+v", got[1])
	}
	if got[2].State != MediaUnreferenced || got[2].Text != "숨김 경로" || got[2].Name != ".env.png" {
		t.Errorf("숨김 끝 구분자 줄 = %+v", got[2])
	}
	if m := MediaFor(body, nil); m[0].State != MediaUnchecked || m[1].State != MediaUnreferenced {
		t.Errorf("대조 못 읽음 = %+v", m)
	}
}
