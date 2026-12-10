package auth

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestPrincipalKindsMatchTheGoldenTable 은 주체 갈래(Kinds)와 인증 단계(ModeTransition · ModeAccounts)의 이름을 금 표
// testdata/principal_kinds.json 과 맞댄다(차례는 안 본다). Go 판이 정본이다: 표는 옛 Python 보드가 fd 를 누구로 읽는지 가르던 목록을
// 찍어 둔 것이다. 이 이름은 바깥에 보인다(/metrics 의 주체별 계수 · whoami 의 kind · /healthz 의 auth_mode) - 갈래를 더하거나 바꾸면
// 표를 함께 고친다.
func TestPrincipalKindsMatchTheGoldenTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "principal_kinds.json"))
	if err != nil {
		t.Fatalf("금 표를 못 읽었다: %v", err)
	}
	var tb struct {
		About string   `json:"about"`
		Kinds []string `json:"kinds"`
		Modes []string `json:"modes"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tb); err != nil {
		t.Fatalf("금 표를 못 풀었다: %v", err)
	}
	sorted := func(in []string) []string { out := slices.Clone(in); slices.Sort(out); return out }
	var kinds []string
	for _, k := range Kinds {
		kinds = append(kinds, string(k))
	}
	if len(tb.Kinds) == 0 || !slices.Equal(sorted(kinds), sorted(tb.Kinds)) {
		t.Errorf("주체 갈래 %v 가 금 표 %v 와 다르다", kinds, tb.Kinds)
	}
	modes := []string{string(ModeTransition), string(ModeAccounts)}
	if len(tb.Modes) == 0 || !slices.Equal(sorted(modes), sorted(tb.Modes)) {
		t.Errorf("인증 단계 %v 가 금 표 %v 와 다르다", modes, tb.Modes)
	}
}
