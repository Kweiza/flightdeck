//go:build darwin || linux

package attach

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// policyTable 은 testdata/policy.json 이다.
type policyTable struct {
	About        string   `json:"about"`
	RootFiles    []string `json:"root_files"`
	OutsideFiles []string `json:"outside_files"`
	Links        []struct {
		At string `json:"at"`
		To string `json:"to"`
	} `json:"links"`
	Blobs []struct {
		At     string `json:"at"`
		Base64 string `json:"base64"`
	} `json:"blobs"`
	Cases []struct {
		Path    string `json:"path"`
		Allowed bool   `json:"allowed"`
	} `json:"cases"`
}

// TestFinalVerdictMatchesTheGoldenTable 은 P16 이다: 거절 규칙 한 함수가 아니라 **최종 판정**(적힌 경로 · 실경로 둘 다 거절 규칙,
// 실경로 뿌리 판정, 내용 머리)을 금 표 testdata/policy.json 과 맞댄다. Go 판이 정본이다: 표는 옛 Python 보드의 같은 판정 답을 찍어 둔 것이다.
// 실제 파일 · 중간 마디 링크 · 겹친 뿌리 꼴을 디스크에 짓고 「허용 · 거절」이 표와 같은지 잰다. Go 가 더 닫힌 갈래(끝 마디 기호 링크 ·
// 하드 링크 · 스크래치 cc · 크기)는 표에 넣지 않는다(설계 14절).
func TestFinalVerdictMatchesTheGoldenTable(t *testing.T) {
	var tb policyTable
	loadGolden(t, "policy.json", &tb)
	r := newRig(t)
	// at 은 표의 경로(첫 마디 root · outside)를 이 자리의 경로로 바꾼다.
	at := func(spec string) string {
		t.Helper()
		head, rest, _ := strings.Cut(spec, "/")
		base := map[string]string{"root": r.root, "outside": r.outside}[head]
		if base == "" {
			t.Fatalf("금 표의 경로 %q 가 root · outside 로 시작하지 않는다", spec)
		}
		if rest == "" {
			return base
		}
		return filepath.Join(append([]string{base}, strings.Split(rest, "/")...)...)
	}
	for _, f := range tb.RootFiles {
		r.write(at("root/"+f), png(64, 1))
	}
	for _, f := range tb.OutsideFiles {
		r.write(at("outside/"+f), png(64, 2))
	}
	for _, l := range tb.Links {
		if err := os.Symlink(at(l.To), at(l.At)); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range tb.Blobs {
		raw, err := base64.StdEncoding.DecodeString(b.Base64)
		if err != nil {
			t.Fatalf("금 표 blobs %q 의 내용을 못 풀었다: %v", b.At, err)
		}
		r.write(at(b.At), raw)
	}
	allowed := 0
	for _, c := range tb.Cases {
		run := NewRun(r.env())
		run.Body(context.Background(), "파일: "+at(c.Path), "")
		run.Close()
		got := run.Entries()[0].Outcome != Failed
		if got != c.Allowed {
			t.Errorf("%s: Go 허용=%v (%s) · 금 표 허용=%v", c.Path, got, run.Entries()[0].Reason, c.Allowed)
		}
		if c.Allowed {
			allowed++
		}
	}
	if allowed == 0 || allowed == len(tb.Cases) {
		t.Fatalf("금 표가 한쪽으로만 갈렸다(허용 %d/%d) - 대조가 아무것도 안 잰다", allowed, len(tb.Cases))
	}
}
