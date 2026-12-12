package auth

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestRedactSecretsGolden 은 RedactSecrets 를 금 표 testdata/redact_secrets.json 과 맞댄다. 표의 사례 수는 원문 바이트에서 "name" 키를
// 따로 세어 decode 결과와 맞댄다 - 풀기가 사례를 조용히 버리면 빨강이다.
func TestRedactSecretsGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "redact_secrets.json"))
	if err != nil {
		t.Fatalf("금 표를 못 읽었다: %v", err)
	}
	var tb struct {
		About string `json:"about"`
		Cases []struct {
			Name string `json:"name"`
			In   string `json:"in"`
			Want string `json:"want"`
		} `json:"cases"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tb); err != nil {
		t.Fatalf("금 표를 못 풀었다: %v", err)
	}
	if n := len(regexp.MustCompile(`"name"\s*:`).FindAll(raw, -1)); n != len(tb.Cases) || n < 20 {
		t.Fatalf("금 표 사례 수: 원문 %d · 푼 것 %d (20 이상이어야 한다)", n, len(tb.Cases))
	}
	for _, c := range tb.Cases {
		if got := RedactSecrets(c.In); got != c.Want {
			t.Errorf("%s: RedactSecrets(%q) = %q, 금 표 %q", c.Name, c.In, got, c.Want)
		}
	}
}

// TestRedactSecretsCoversEveryReservedPrefix 는 fd 예약 접두 전부(tokenKinds)가 RedactSecrets 에서도 가려지는가다 - 접두 목록이 한 자리다.
func TestRedactSecretsCoversEveryReservedPrefix(t *testing.T) {
	for _, k := range tokenKinds {
		v, err := NewToken(k)
		if err != nil {
			t.Fatal(err)
		}
		got := RedactSecrets("값 " + v + " 끝")
		if strings.Contains(got, v[len(k):]) || !strings.Contains(got, string(k)+"…") {
			t.Errorf("%s: 본문이 남았다: %q", k, got)
		}
	}
}
