package judge

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// goldenCaseHeadRE 는 금 표 원문에서 사례 머리("name" 키)를 센다 - 풀기가 사례를 조용히 버리면 원문 수와 푼 수가 갈린다.
var goldenCaseHeadRE = regexp.MustCompile(`"name"\s*:`)

// ReadGoldenCases(시험 전용 - 바깥 시험 꾸러미 judge_test 도 쓴다)는 testdata/<file> 의 {"about", "cases": [...]} 를 cases 에 엄격하게 풀고, 원문에서 센 사례 수가 푼 수와 같고 min 이상인지
// 단정한다. n 은 푼 사례 수를 돌려주는 함수다(cases 의 길이).
func ReadGoldenCases(t *testing.T, file string, cases any, n func() int, min int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatalf("금 표 %s 를 못 읽었다: %v", file, err)
	}
	tb := struct {
		About string `json:"about"`
		Cases any    `json:"cases"`
	}{Cases: cases}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tb); err != nil {
		t.Fatalf("금 표 %s 를 못 풀었다: %v", file, err)
	}
	if c := len(goldenCaseHeadRE.FindAll(raw, -1)); c != n() || c < min {
		t.Fatalf("금 표 %s 사례 수: 원문 %d · 푼 것 %d (%d 이상이어야 한다)", file, c, n(), min)
	}
}
