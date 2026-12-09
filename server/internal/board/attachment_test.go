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
		"파일: att:sha256:" + a + " 같은 sha 도 줄마다",
		"그림:",
		"att:sha256:" + shaN(3), // 빈 그림: 줄의 다음 줄은 값이 아니다
		"사진: att:sha256:" + shaN(4),
		"그림: att:sha256:" + strings.Repeat("AB", 32),
		"그림: att:sha256:" + shaN(6) + "x",
		"본문 안의 att:sha256:" + shaN(7) + " 글자",
		"파일: att:sha256:" + shaN(8) + "\r",
	}, "\n")
	refs, over := AttachmentRefsOf(body)
	want := []AttachmentRef{{"그림", a, "화면 녹화.png", "화면 녹화.png"}, {"영상", b, "", ""}, {"파일", a, "같은 sha 도 줄마다", "같은 sha 도 줄마다"},
		{"파일", shaN(8), "", ""}}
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
	lines = append(lines, "파일: att:sha256:"+shaN(0))                 // 한도 안 sha 의 뒤 줄은 넘침이 아니라 줄 하나 더다
	lines = append(lines, "파일: att:sha256:"+shaN(AttachmentRefsMax)) // 넘친 sha 의 뒤 줄은 다시 안 센다
	refs, over := AttachmentRefsOf(strings.Join(lines, "\n"))
	if len(refs) != AttachmentRefsMax+1 || refs[AttachmentRefsMax].SHA != shaN(0) || len(over) != 3 || over[0] != shaN(AttachmentRefsMax) {
		t.Fatalf("refs %d개 · over %v", len(refs), over)
	}
	long := strings.Repeat("가", AttachmentNameMax+10) + "id_rsa.png"
	refs, _ = AttachmentRefsOf("그림: att:sha256:" + shaN(1) + " " + long)
	if len([]rune(refs[0].Name)) != AttachmentNameMax || refs[0].Raw != long {
		t.Fatalf("이름 %d 룬, want %d - 원문 %q", len([]rune(refs[0].Name)), AttachmentNameMax, refs[0].Raw)
	}
	if refs, over := AttachmentRefsOf("att: 글자 없음"); refs != nil || over != nil {
		t.Fatalf("참조 없는 본문 = %v %v", refs, over)
	}
}

// TestMediaFailedSaysOwnerWordsOnce 는 첨부 실패 · 이관 전 줄의 보일 글을 잰다: 소유자 말 한 줄(「그림을 못 가져왔다 · 이름」)이고, 기기 쪽 사유
// (「등록 전 저장소」 같은 판정 글)와 이 기기 경로(홈 · 계정 이름)는 싣지 않는다 - 이름은 밑이름뿐이다.
func TestMediaFailedSaysOwnerWordsOnce(t *testing.T) {
	cases := []struct {
		kind, value, name, text, state string
	}{
		{"그림", "(못 올림: tile-human.png, 등록 전 저장소)", "tile-human.png", "그림을 못 가져왔다 · tile-human.png", MediaFailed},
		{"파일", "(못 올림: /home/someone/work/log.txt, 허용 폴더 밖)", "log.txt", "파일을 못 가져왔다 · log.txt", MediaFailed},
		{"영상", `(못 올림: C:\Users\someone\clip.mp4, 파일이 없음)`, "clip.mp4", "영상을 못 가져왔다 · clip.mp4", MediaFailed},
		{"그림", "(못 올림: , 빈 파일)", "", "그림을 못 가져왔다", MediaFailed},
		{"그림", `"/home/someone/shots/a.png"`, "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
		{"파일", "~/notes/dir/", "dir", "파일이 서버에 없다 · dir", MediaLegacy},
		{"그림", `C:\Users\someone\shots\a.png`, "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
		{"그림", "c:/Users/someone/a.png", "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
		{"그림", `\\host\someone\a.png`, "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
		{"그림", "file:///home/someone/a.png", "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
		{"영상", "FILE:///home/someone/b.mp4", "b.mp4", "영상이 서버에 없다 · b.mp4", MediaLegacy},
		{"그림", "~someone/a.png", "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
		{"그림", "캡처 예정", "", "캡처 예정", MediaText},
		{"그림", "file:///dir/a.png?token=값#x", "a.png", "그림이 서버에 없다 · a.png", MediaLegacy}, // 이름은 URI 경로에서만
		{"그림", "file:///dir/%zz?token=값", "", "그림이 서버에 없다", MediaLegacy},                  // 못 읽는 URI 는 이름을 비운다
		{"그림", "(못 올림: a.png,사유)", "", "그림을 못 가져왔다", MediaFailed},                         // 이름 경계가 불확실하면 이름을 비운다
		{"그림", "(못 올림: a.png)", "a.png", "그림을 못 가져왔다 · a.png", MediaFailed},
		{"영상", "~약 3초 / 장", "", "~약 3초 / 장", MediaText}, // `~` 뒤 아무 `/` 는 경로가 아니다
		{"그림", "~someone\\a.png", "a.png", "그림이 서버에 없다 · a.png", MediaLegacy},
	}
	for _, c := range cases {
		m := MediaValue(c.kind, c.value)
		if m.State != c.state || m.Name != c.name || m.Text != c.text {
			t.Errorf("MediaValue(%q, %q) = %+v, want state %s name %q text %q", c.kind, c.value, m, c.state, c.name, c.text)
		}
		for _, leak := range []string{"등록 전 저장소", "허용 폴더 밖", "someone", "Users", "home", "file:", "못 올림", "token", "사유"} {
			if strings.Contains(m.Name+m.Text, leak) {
				t.Errorf("MediaValue(%q) 보일 글에 %q 가 샌다: %+v", c.value, leak, m)
			}
		}
	}
	sha := shaN(9)
	if m := MediaValue("그림", "att:sha256:"+sha+" /home/someone/a.png"); m.Name != "a.png" {
		t.Errorf("att 줄 이름이 밑이름이 아니다: %+v", m)
	}
}

// TestHasLegacyMediaIsMigratable 은 backfill 대상 판정이 표시 문법(isLocalPath)과 따로인가다: `/` · `~/` 머리만 대상이고, 보드가 밑이름으로
// 보이는 Windows · UNC · file: · ~이름/ 줄만 든 카드는 대상이 아니다(backfill 목록에 매번 잡히지 않는다).
func TestHasLegacyMediaIsMigratable(t *testing.T) {
	for v, want := range map[string]bool{
		"/home/someone/a.png": true, "~/a.png": true, `"/q/a.png"`: true,
		`C:\x\a.png`: false, "c:/x/a.png": false, `\\host\a.png`: false, "file:///x/a.png": false, "~someone/a.png": false,
		"~약 3초 / 장": false, "https://e.example/a.png": false,
	} {
		if MediaValue("그림", v).State == MediaText && want {
			t.Errorf("%q 가 경로로 안 보인다", v)
		}
		if got := HasLegacyMedia("글\n그림: " + v); got != want {
			t.Errorf("HasLegacyMedia(%q) = %v, want %v", v, got, want)
		}
	}
}
