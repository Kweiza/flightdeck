package judge

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// ItemIDError 는 항목(카드) id 가 브랜치 이름 · 디렉토리 이름 · 셸 인자로 그대로 나가도 안전한지 본다. 순수 함수다. 제품의 카드 id 규칙
// 하나다 - 카드를 만들고 고르는 자리(service.ValidateItemID)와 초인종 글의 카드 id 표시(SafeItemID)가 같이 쓴다.
func ItemIDError(id string) error {
	switch {
	case strings.TrimSpace(id) == "":
		return errors.New("항목 id 가 비었다")
	case len(id) > 100:
		return fmt.Errorf("항목 id 가 %d자다 - 브랜치 이름으로도 쓰이므로 100자 이하여야 한다", len(id))
	case strings.HasPrefix(id, "-"):
		return fmt.Errorf("항목 id %q 가 '-' 로 시작한다 - git 과 셸이 옵션으로 읽는다", clipWS(id, 64))
	case strings.HasPrefix(id, "."), strings.HasSuffix(id, "."):
		return fmt.Errorf("항목 id %q 가 '.' 로 시작하거나 끝난다 - git ref 규칙 위반이다", clipWS(id, 64))
	case strings.Contains(id, ".."):
		return fmt.Errorf("항목 id %q 에 '..' 가 있다 - git ref 규칙 위반이고 경로 탈출 통로다", clipWS(id, 64))
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == '/':
		default:
			if unicode.IsControl(r) {
				return fmt.Errorf("항목 id 에 제어문자가 있다(%q)", clipWS(id, 64))
			}
			return fmt.Errorf("항목 id %q 에 쓸 수 없는 문자 %q 가 있다 - "+
				"[A-Za-z0-9._/-] 만 쓴다(브랜치 이름·디렉토리 이름·셸 인자로 그대로 나간다)", clipWS(id, 64), string(r))
		}
	}
	return nil
}
