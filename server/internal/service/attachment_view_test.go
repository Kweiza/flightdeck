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
