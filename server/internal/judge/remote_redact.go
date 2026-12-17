package judge

import (
	"errors"
	"strings"
)

// RedactRemote 는 원격 주소 raw 를 사용자 정보(`user:token@`) · 포트 · 질의 없이 다시 지은 주소로 낸다. 순수 함수다. 서버에 싣는 원격
// 주소는 늘 이것을 지난다 - 등록 서버는 git 호스트가 아니라 거기 줄 자격증명을 받을 까닭이 없다(서버가 저장 전에 지워도 이미 넘어갔다).
//
// 규칙은 NormalizeRemote 하나다: 그것이 접은 `host/경로` 로 주소를 다시 짓고, 다시 지은 주소를 NormalizeRemote 로 접어 같은 값이
// 나올 때만 낸다 - 서버가 받는 지문은 원문을 보냈을 때와 같고, 원문의 다른 조각은 하나도 안 나간다. 망 주소가 아니면(로컬 경로 ·
// file://) 빈 글이다(서버도 지문에서 뺀다). NormalizeRemote 가 거절하는 주소는 그 오류다 - 오류 글에 원문을 싣지 않는다.
func RedactRemote(raw string) (string, error) {
	norm, err := NormalizeRemote(raw)
	if err != nil || norm == "" {
		return "", err
	}
	host, path, _ := strings.Cut(norm, "/")
	out := host + ":" + path // scp 꼴 - 스킴 · 사용자 정보 · 포트가 없다
	if strings.Contains(host, ":") {
		out = "ssh://[" + host + "]/" + path // IPv6 주소는 scp 꼴로 못 적는다
	}
	if again, aerr := NormalizeRemote(out); aerr != nil || again != norm {
		return "", errors.New("원격 주소를 자격증명 없는 꼴로 다시 짓지 못했다")
	}
	return out, nil
}
