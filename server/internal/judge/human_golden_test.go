package judge

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestHumanLabelsMatchTheGoldenTable 은 사람 차례 꼬리표 이름(새 이름 셋 · 진행 중 · 옛 이름 → 새 이름 표)을 금 표
// testdata/human_labels.json 과 맞댄다. Go 판이 정본이다: 표는 옛 Python 보드가 같은 이름을 함께 쓰고 읽던 때 그 값을 찍어 둔 것이다.
// 원장에는 그 철자로 적힌 카드 · 노트가 남아 있어, 이름을 바꾸면 읽기가 갈린다 - 바꾸려면 이관을 함께 정하고 표를 고친다.
func TestHumanLabelsMatchTheGoldenTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "human_labels.json"))
	if err != nil {
		t.Fatalf("금 표를 못 읽었다: %v", err)
	}
	var tb struct {
		About   string            `json:"about"`
		Human   []string          `json:"human"`
		Running string            `json:"running"`
		Legacy  map[string]string `json:"legacy"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tb); err != nil {
		t.Fatalf("금 표를 못 풀었다: %v", err)
	}
	if len(tb.Human) == 0 || tb.Running == "" || len(tb.Legacy) == 0 {
		t.Fatalf("금 표가 비었다: %+v", tb)
	}
	if !slices.Equal(HumanStatuses, tb.Human) {
		t.Errorf("HumanStatuses %v 가 금 표 %v 와 다르다", HumanStatuses, tb.Human)
	}
	if StatusRunning != tb.Running {
		t.Errorf("StatusRunning %q 가 금 표 %q 와 다르다", StatusRunning, tb.Running)
	}
	if !maps.Equal(LegacyHumanStatus, tb.Legacy) {
		t.Errorf("LegacyHumanStatus %v 가 금 표 %v 와 다르다", LegacyHumanStatus, tb.Legacy)
	}
}
