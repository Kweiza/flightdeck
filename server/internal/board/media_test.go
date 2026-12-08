package board

import (
	"reflect"
	"strings"
	"testing"
)

// TestMediaOfSortsEveryLineShape 는 보드가 그리는 첨부 줄의 갈래가 꼴마다 하나로 떨어지는지 본다: 참조 · 못 올림 · 주소 · 이관 전 로컬
// 경로(따옴표 · ~/ 포함) · 그 밖 글. 머리-콜론 줄바꿈 꼴(값이 다음 줄)도 같은 매치로 읽는다.
func TestMediaOfSortsEveryLineShape(t *testing.T) {
	a := shaN(1)
	body := strings.Join([]string{
		"그림: att:sha256:" + a + " 화면.png",
		"영상: (못 올림: 녹화.mov, 허용 폴더 밖)",
		"파일: https://example.com/log.txt",
		"그림: /tmp/x/shot.png",
		`파일: "~/notes/a b.md"`,
		"영상: 상대/경로.mp4",
		"그림:",
		"/abs/next-line.png",
		"파일: https://example.com/a b", // 공백이 든 주소는 주소가 아니다
	}, "\n")
	got := MediaOf(body)
	want := []Media{
		{Kind: "그림", State: MediaAtt, SHA: a, Name: "화면.png"},
		{Kind: "영상", State: MediaFailed, Name: "녹화.mov", Text: "영상을 못 가져왔다 · 녹화.mov"},
		{Kind: "파일", State: MediaURL, Text: "https://example.com/log.txt"},
		{Kind: "그림", State: MediaLegacy, Name: "shot.png", Text: "그림이 서버에 없다 · shot.png"},
		{Kind: "파일", State: MediaLegacy, Name: "a b.md", Text: "파일이 서버에 없다 · a b.md"},
		{Kind: "영상", State: MediaText, Text: "상대/경로.mp4"},
		{Kind: "그림", State: MediaLegacy, Name: "next-line.png", Text: "그림이 서버에 없다 · next-line.png"},
		{Kind: "파일", State: MediaText, Text: "https://example.com/a b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MediaOf =\n%+v\nwant\n%+v", got, want)
	}
	if !HasLegacyMedia(body) || HasLegacyMedia("그림: att:sha256:"+a+"\n파일: (못 올림: x, 빈 파일)") {
		t.Fatal("HasLegacyMedia 가 이관 전 경로 줄 유무를 못 가른다")
	}
	if len(MediaOf("본문만")) != 0 {
		t.Fatal("규약 줄 없는 본문에 첨부가 생겼다")
	}
}
