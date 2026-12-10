package attach

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// loadGolden 은 testdata 의 금 표 하나를 읽는다. 모르는 칸이 있으면 실패다(표에 더한 칸이 조용히 안 재이지 않게).
func loadGolden(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("금 표를 못 읽었다: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("금 표 %s 를 못 풀었다: %v", name, err)
	}
}

// denyTable 은 testdata/deny.json 이다.
type denyTable struct {
	About    string   `json:"about"`
	Prefixes []string `json:"prefixes"`
	Cases    []struct {
		Path string `json:"path"`
		Want string `json:"want"`
	} `json:"cases"`
	KnownExt []string `json:"known_ext"`
}

// TestDeniedMatchesTheGoldenTable 은 거절 규칙(Denied)과 보여 줄 확장자 표를 금 표 testdata/deny.json 과 맞댄다. Go 판이 정본이다:
// 표는 옛 Python 보드가 같은 규칙을 함께 가졌을 때 그 답을 찍어 둔 것이라, 이 시험이 초록이면 그때의 판정 글이 그대로다. 말뭉치는
// 숨김 · 비밀 낱말 · 대소문자 · 확장자 없음 · 이중 확장자 · 앞 점 · 뿌리 위 낱말 · 중간 마디 링크 꼴(적힌 경로와 실경로가 다른 두
// 꼴 - 둘 다 재는 쪽은 부르는 자리다)이다. 판정을 바꾸면 표의 기대값을 함께 고친다.
func TestDeniedMatchesTheGoldenTable(t *testing.T) {
	var tb denyTable
	loadGolden(t, "deny.json", &tb)
	if len(tb.Cases) == 0 || len(tb.Prefixes) == 0 {
		t.Fatalf("금 표가 비었다: 사례 %d · 뿌리 %d", len(tb.Cases), len(tb.Prefixes))
	}
	prefixes := SortPrefixes(tb.Prefixes)
	denied := 0
	for _, c := range tb.Cases {
		got := Denied(c.Path, prefixes)
		if got != c.Want {
			t.Errorf("%s: Denied %q · 금 표 %q", c.Path, got, c.Want)
		}
		if c.Want != "" {
			denied++
		}
	}
	if denied == 0 || denied == len(tb.Cases) {
		t.Fatalf("금 표가 한쪽으로만 갈렸다(거절 %d/%d) - 대조가 아무것도 안 잰다", denied, len(tb.Cases))
	}
	var exts []string
	for e := range knownExt {
		exts = append(exts, e)
	}
	slices.Sort(exts)
	if !slices.Equal(exts, tb.KnownExt) {
		t.Fatalf("보여 줄 확장자 표가 금 표와 다르다:\n  Go   %v\n  금 표 %v", exts, tb.KnownExt)
	}
}
