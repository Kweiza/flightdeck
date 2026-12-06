package board

import (
	"fmt"
	"strings"
	"testing"
)

func shaN(i int) string { return fmt.Sprintf("%064x", i) }

func TestAttachmentRefsOfLineShape(t *testing.T) {
	a, b := shaN(1), shaN(2)
	body := strings.Join([]string{
		"그림: att:sha256:" + a + " 화면 녹화.png",
		"  영상 :  att:sha256:" + b + "  ",
		"파일: att:sha256:" + a + " 같은 sha 는 한 번",
		"그림:",
		"att:sha256:" + shaN(3), // 빈 그림: 줄의 다음 줄은 값이 아니다
		"사진: att:sha256:" + shaN(4),
		"그림: att:sha256:" + strings.Repeat("AB", 32),
		"그림: att:sha256:" + shaN(6) + "x",
		"본문 안의 att:sha256:" + shaN(7) + " 글자",
		"파일: att:sha256:" + shaN(8) + "\r",
	}, "\n")
	refs, over := AttachmentRefsOf(body)
	want := []AttachmentRef{{"그림", a, "화면 녹화.png"}, {"영상", b, ""}, {"파일", shaN(8), ""}}
	if len(refs) != len(want) || len(over) != 0 {
		t.Fatalf("refs = %+v, over = %v; want %+v", refs, over, want)
	}
	for i := range want {
		if refs[i] != want[i] {
			t.Errorf("%d: %+v, want %+v", i, refs[i], want[i])
		}
	}
}

func TestAttachmentRefsOfCapAndName(t *testing.T) {
	var lines []string
	for i := 0; i < AttachmentRefsMax+3; i++ {
		lines = append(lines, "파일: att:sha256:"+shaN(i))
	}
	lines = append(lines, "파일: att:sha256:"+shaN(0)) // 앞의 것과 같은 sha 는 넘침으로 안 센다
	refs, over := AttachmentRefsOf(strings.Join(lines, "\n"))
	if len(refs) != AttachmentRefsMax || len(over) != 3 || over[0] != shaN(AttachmentRefsMax) {
		t.Fatalf("refs %d개 · over %v", len(refs), over)
	}
	long := strings.Repeat("가", AttachmentNameMax+10)
	refs, _ = AttachmentRefsOf("그림: att:sha256:" + shaN(1) + " " + long)
	if len([]rune(refs[0].Name)) != AttachmentNameMax {
		t.Fatalf("이름 %d 룬, want %d", len([]rune(refs[0].Name)), AttachmentNameMax)
	}
	if refs, over := AttachmentRefsOf("att: 글자 없음"); refs != nil || over != nil {
		t.Fatalf("참조 없는 본문 = %v %v", refs, over)
	}
}
